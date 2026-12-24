package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const notesBetaHeader = "thinking-display-updates-2026-08-18"

// The stream events a fixture is built from. Each is the JSON of one SSE data
// line; sseFrames adds the matching "event:" line.

func jsonString(s string) string {
	raw, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func evMessageStart() string {
	return `{"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant",` +
		`"model":"claude-haiku-4-5","content":[],"stop_reason":null,"stop_sequence":null,` +
		`"usage":{"input_tokens":10,"output_tokens":1}}}`
}

func evBlockStart(index int, block string) string {
	return fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":%s}`, index, block)
}

func evDelta(index int, deltaType, field, value string) string {
	return fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":%q,%q:%s}}`,
		index, deltaType, field, jsonString(value))
}

func evBlockStop(index int) string {
	return fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, index)
}

func evMessageEnd(stopReason string) []string {
	return []string{
		fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%q,"stop_sequence":null},"usage":{"output_tokens":20}}`, stopReason),
		`{"type":"message_stop"}`,
	}
}

// evTextBlock is a whole text block: start, one delta, stop.
func evTextBlock(index int, text string) []string {
	return []string{
		evBlockStart(index, `{"type":"text","text":""}`),
		evDelta(index, "text_delta", "text", text),
		evBlockStop(index),
	}
}

// evThinkingBlock is a progress-update block as display "updates" streams it:
// a thinking_delta with text, then the signature.
func evThinkingBlock(index int, text string) []string {
	return []string{
		evBlockStart(index, `{"type":"thinking","thinking":"","signature":""}`),
		evDelta(index, "thinking_delta", "thinking", text),
		evDelta(index, "signature_delta", "signature", "c2lnbmF0dXJl"),
		evBlockStop(index),
	}
}

func evServerToolBlock(index int) []string {
	return []string{
		evBlockStart(index, `{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{}}`),
		evDelta(index, "input_json_delta", "partial_json", `{"query":"candle farm"}`),
		evBlockStop(index),
	}
}

// evToolUseBlock is a whole client tool call (video Task 7): start, its
// input in one input_json_delta, stop. The SDK's accumulator takes the
// input from the delta (betamessageutil.go). The response it ends goes
// with evMessageEnd("tool_use").
func evToolUseBlock(index int, id, name, inputJSON string) []string {
	return []string{
		evBlockStart(index, `{"type":"tool_use","id":`+jsonString(id)+`,"name":`+jsonString(name)+`,"input":{}}`),
		evDelta(index, "input_json_delta", "partial_json", inputJSON),
		evBlockStop(index),
	}
}

// evPartBreak is a block that parts a reply's text in two: an empty redacted
// thinking block, which shows nothing and is no note. Text blocks that follow
// one another are one run, one segment (replyAssembler); a reply in several
// parts has a block of another kind between them.
func evPartBreak(index int) []string {
	return []string{
		evBlockStart(index, `{"type":"redacted_thinking","data":"cmVkYWN0ZWQ="}`),
		evBlockStop(index),
	}
}

// firstPartOut is a gated stream's split (newGatedAnthropicStub) at which
// the first part of a reply in parts has gone out: message_start, the
// first text block's three events and the break's start, which ends its run.
const firstPartOut = 5

// connDropped, as a stream's last event, is not sent: the stub drops the
// connection there, the response's body unfinished.
const connDropped = "the connection drops"

func evStream(parts ...[]string) []string {
	events := []string{evMessageStart()}
	for _, p := range parts {
		events = append(events, p...)
	}
	return events
}

// candleFarmStream is the stream the brief describes: a progress note, an MCP
// call and its result, then the answer.
func candleFarmStream() []string {
	return evStream(
		evThinkingBlock(0, "Searching the docs for the candle farm."),
		[]string{
			evBlockStart(1, `{"type":"mcp_tool_use","id":"mcptoolu_1","name":"list_documents","server_name":"tibik-docs","input":{}}`),
			evDelta(1, "input_json_delta", "partial_json", `{"query":"candle farm"}`),
			evBlockStop(1),
			evBlockStart(2, `{"type":"mcp_tool_result","tool_use_id":"mcptoolu_1","is_error":false,"content":[{"type":"text","text":"Farm tab"}]}`),
			evBlockStop(2),
		},
		evTextBlock(3, "Open the Farm tab."),
		evMessageEnd("end_turn"),
	)
}

// sseFrames renders events as the body of a text/event-stream response.
func sseFrames(events []string) string {
	var sb strings.Builder
	for _, data := range events {
		var head struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(data), &head); err != nil {
			panic(err)
		}
		fmt.Fprintf(&sb, "event: %s\ndata: %s\n\n", head.Type, data)
	}
	return sb.String()
}

// anthropicStub answers every POST to /v1/messages with the next of its
// streams, repeating the last one once they run out. A stub made with no
// stream has none to answer with: a messages request to it fails the test
// that made the stub, with the request's number and the test's name, and is
// answered 500.
type anthropicStub struct {
	url     string
	streams [][]string

	// With gate set, each stream stops after its first split events (all of
	// a shorter one's) until gate is closed; held, when set, is told each
	// time a stream has sent those events and stops (awaitHeld).
	gate  chan struct{}
	split int
	held  chan struct{}

	mu      sync.Mutex
	betas   []string // the anthropic-beta header of each request, in order
	bodies  [][]byte // each request's body, in order
	deletes []string // the path of each Files API delete, in order
	uploads int      // Files API uploads
	// uploaded is each Files API upload's request body, in order.
	uploaded [][]byte

	// numberFiles makes each upload a file of its own, file_stub_1, _2, ...;
	// otherwise every upload is file_stub.
	numberFiles bool

	// failDeletes makes every Files API delete fail with a server error.
	failDeletes bool

	// goneFiles makes every Files API delete answer 404: the file is gone.
	goneFiles bool

	// limitDeletes makes every Files API delete answer 429: rate limited.
	limitDeletes bool

	// failFiles makes the Files API deletes of these files fail with a
	// server error.
	failFiles map[string]bool

	// failUploads makes every Files API upload fail with a 400 (no retry):
	// it is not counted as an upload. failNextUploads makes the next so
	// many fail so, then none.
	failUploads     bool
	failNextUploads int

	// uploadGate, once set (holdUploads), holds each Files API upload until
	// it is closed; uploadStarted is told of each as it reaches the stub.
	uploadGate, uploadStarted chan struct{}
}

// holdUploads holds each Files API upload, once it reached the stub, until
// release; started is told of each.
func (s *anthropicStub) holdUploads(t *testing.T) (started chan struct{}, release func()) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uploadGate, s.uploadStarted = make(chan struct{}), make(chan struct{}, 8)
	gate := s.uploadGate
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	return s.uploadStarted, release
}

// failDeletesOf makes, from now on, the stub's Files API deletes of ids, and
// only those, fail with a server error.
func (s *anthropicStub) failDeletesOf(ids ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failFiles = make(map[string]bool)
	for _, id := range ids {
		s.failFiles[id] = true
	}
}

// answerDeletes sets, from now on, whether the stub's Files API deletes fail
// with a server error, and whether they answer 404.
func (s *anthropicStub) answerDeletes(fail, gone bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failDeletes, s.goneFiles = fail, gone
}

// uploadCount is how many Files API uploads the stub saw.
func (s *anthropicStub) uploadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.uploads
}

// uploadedBodies is each Files API upload's request body so far, in order.
func (s *anthropicStub) uploadedBodies() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]byte(nil), s.uploaded...)
}

// deletedFiles is the path of every Files API delete the stub saw.
func (s *anthropicStub) deletedFiles() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.deletes...)
}

func newAnthropicStub(t *testing.T, streams ...[]string) *anthropicStub {
	t.Helper()
	return serveAnthropicStub(t, &anthropicStub{streams: streams})
}

// newGatedAnthropicStub answers with one stream that stops after its first
// split events until open is called, the way a slow tool call holds up the
// real stream. The gate also opens when the test ends. The streams then, if
// any, answer the requests after the first, as newAnthropicStub's do, once
// the gate is open.
func newGatedAnthropicStub(t *testing.T, events []string, split int, then ...[]string) (stub *anthropicStub, open func()) {
	t.Helper()
	gate := make(chan struct{})
	var once sync.Once
	open = func() { once.Do(func() { close(gate) }) }
	streams := append([][]string{events}, then...)
	stub = serveAnthropicStub(t, &anthropicStub{streams: streams, gate: gate, split: split, held: make(chan struct{}, 1)})
	t.Cleanup(open) // runs before the server's Close, which waits for the handler
	return stub, open
}

// awaitHeld waits, 10 s at most, until the gated stub has sent a stream's
// first split events and holds it. The bot may still be reading them.
func (s *anthropicStub) awaitHeld(t *testing.T) {
	t.Helper()
	await(t, s.held, "the stream held at its split")
}

// serveAnthropicStub serves stub for t: a *testing.T, or, in the stub's own
// test, a testing.TB that records what the stub reports.
func serveAnthropicStub(t testing.TB, stub *anthropicStub) *anthropicStub {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/v1/files") {
			stub.mu.Lock()
			if gate, started := stub.uploadGate, stub.uploadStarted; gate != nil && r.Method == http.MethodPost {
				stub.mu.Unlock()
				started <- struct{}{}
				<-gate
				stub.mu.Lock()
			}
			fileID := "file_stub"
			switch r.Method {
			case http.MethodDelete:
				stub.deletes = append(stub.deletes, r.URL.Path)
				if stub.failDeletes || stub.failFiles[strings.TrimPrefix(r.URL.Path, "/v1/files/")] {
					stub.mu.Unlock()
					http.Error(w, `{"type":"error","error":{"type":"api_error","message":"down"}}`, http.StatusInternalServerError)
					return
				}
				if stub.limitDeletes {
					stub.mu.Unlock()
					http.Error(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`, http.StatusTooManyRequests)
					return
				}
				if stub.goneFiles {
					stub.mu.Unlock()
					http.Error(w, `{"type":"error","error":{"type":"not_found_error","message":"File not found"}}`, http.StatusNotFound)
					return
				}
			case http.MethodPost:
				if stub.failUploads || stub.failNextUploads > 0 {
					stub.failNextUploads = max(stub.failNextUploads-1, 0)
					stub.mu.Unlock()
					http.Error(w, `{"type":"error","error":{"type":"invalid_request_error","message":"refused"}}`, http.StatusBadRequest)
					return
				}
				stub.uploads++
				body, _ := io.ReadAll(r.Body)
				stub.uploaded = append(stub.uploaded, body)
				if stub.numberFiles {
					fileID = fmt.Sprintf("file_stub_%d", stub.uploads)
				}
			}
			stub.mu.Unlock()
			serveFilesStub(w, r, fileID)
			return
		}
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/v1/messages") {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		stub.mu.Lock()
		n := len(stub.betas)
		stub.betas = append(stub.betas, r.Header.Get("anthropic-beta"))
		stub.bodies = append(stub.bodies, body)
		stub.mu.Unlock()
		// Every request any test sends: its role:"system" messages each in
		// their place (video Task 7 round 3, lookup_record_test.go); and, to
		// a model that takes them, no record in a reply's own voice (round
		// 4): this stub refuses no request, so no bot it serves ever
		// switches to showing records in their replies, nor retries so.
		for _, wrong := range systemPlacement(body) {
			t.Errorf("request %d: a system message out of its place: %s", n, wrong)
		}
		for _, wrong := range recordsInVoice(body) {
			t.Errorf("request %d: %s", n, wrong)
		}

		if len(stub.streams) == 0 {
			t.Errorf("request %d to the Anthropic stub of %s, which scripted no stream", n, t.Name())
			http.Error(w, `{"type":"error","error":{"type":"api_error","message":"no stream scripted"}}`, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		events := stub.streams[min(n, len(stub.streams)-1)]
		if stub.gate != nil {
			split := min(stub.split, len(events))
			_, _ = io.WriteString(w, sseFrames(events[:split]))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if stub.held != nil {
				select {
				case stub.held <- struct{}{}:
				default:
				}
			}
			select {
			case <-stub.gate:
			case <-r.Context().Done():
				return
			}
			events = events[split:]
		}
		if n := len(events); n > 0 && events[n-1] == connDropped {
			_, _ = io.WriteString(w, sseFrames(events[:n-1]))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			panic(http.ErrAbortHandler) // net/http drops the connection, the body unfinished
		}
		_, _ = io.WriteString(w, sseFrames(events))
	}))
	t.Cleanup(srv.Close)
	stub.url = srv.URL
	return stub
}

// serveFilesStub answers the Files API calls a photo turn makes: an upload
// becomes fileID, and every delete succeeds.
func serveFilesStub(w http.ResponseWriter, r *http.Request, fileID string) {
	_, _ = io.Copy(io.Discard, r.Body)
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodPost:
		_, _ = io.WriteString(w, `{"id":`+jsonString(fileID)+`,"type":"file","filename":"photo.jpg","mime_type":"image/jpeg",`+
			`"size_bytes":4,"created_at":"2026-11-16T00:00:00Z","downloadable":false}`)
	case http.MethodDelete:
		_, _ = io.WriteString(w, `{"id":"file_stub","type":"file_deleted"}`)
	default:
		http.NotFound(w, r)
	}
}

// body is request i's body. It fails the test when the stub never saw
// request i.
func (s *anthropicStub) body(t *testing.T, i int) []byte {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if i < 0 || i >= len(s.bodies) {
		t.Fatalf("request %d was never made: the stub saw %d", i, len(s.bodies))
	}
	return s.bodies[i]
}

// lastMessage is the role and text of the final entry in request i's
// messages, the turn the model is asked to answer.
func (s *anthropicStub) lastMessage(t *testing.T, i int) (role, text string) {
	t.Helper()
	return lastRoleText(t, s.body(t, i))
}

// lastRoleText is the role and text of the final entry in a request body's
// messages.
func lastRoleText(t *testing.T, body []byte) (role, text string) {
	t.Helper()
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.Messages) == 0 {
		t.Fatalf("the request has no messages: %v", err)
	}
	last := req.Messages[len(req.Messages)-1]
	var sb strings.Builder
	for _, c := range last.Content {
		if !strings.HasPrefix(c.Text, profileHeader) { // the bot's profile block (withProfile), not the message's text
			sb.WriteString(c.Text)
		}
	}
	return last.Role, sb.String()
}

func (s *anthropicStub) requestBetas() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.betas...)
}

// streamTestBot is a bot whose Anthropic client talks to stub, with progress
// notes switched on or off the way the config does it.
func streamTestBot(t *testing.T, stub *anthropicStub, notesOn bool) *Bot {
	t.Helper()
	b, _ := setupBotForTest(t, 123)
	if notesOn {
		b.config.Thinking = ThinkingModeAdaptive
		b.config.ThinkingDisplay = ThinkingDisplayUpdates
	}
	useAnthropicStub(b, stub)
	return b
}

// useAnthropicStub points b's Anthropic client at stub, never the real API.
func useAnthropicStub(b *Bot, stub *anthropicStub) {
	b.anthropicClient = anthropic.NewClient(
		option.WithBaseURL(stub.url),
		option.WithAPIKey("test"),
		option.WithMaxRetries(0),
	)
}

func askStubbedModel(t *testing.T, b *Bot, sinks replySinks) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	messages := []anthropic.BetaMessageParam{
		anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock("Where is the candle farm?")),
	}
	return b.getAnthropicResponse(ctx, chatKey(42), messages, false, "alice", "Alice", "", false, "en", 0, sinks)
}

func TestGetAnthropicResponse_StreamNotesAndAnswer(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b := streamTestBot(t, stub, true)
	rec := &sinkRecorder{}

	reply, err := askStubbedModel(t, b, rec.sinks(true))

	require.NoError(t, err)
	assert.Equal(t, []string{"Searching the docs for the candle farm."}, rec.notes)
	assert.Equal(t, []string{"Open the Farm tab."}, rec.segments)
	assert.Equal(t, "Open the Farm tab.", reply)
	assert.Equal(t, "Open the Farm tab.", rec.lastProgress())

	betas := stub.requestBetas()
	require.Len(t, betas, 1, "the request must reach the stub, never the real API")
	assert.Contains(t, betas[0], notesBetaHeader)
}

func TestGetAnthropicResponse_StreamNotesOff(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b := streamTestBot(t, stub, false)
	rec := &sinkRecorder{}

	reply, err := askStubbedModel(t, b, rec.sinks(false))

	require.NoError(t, err)
	assert.Empty(t, rec.notes)
	assert.Equal(t, []string{"Open the Farm tab."}, rec.segments)
	assert.Equal(t, "Open the Farm tab.", reply)
	assert.Equal(t, "Open the Farm tab.", rec.lastProgress())

	betas := stub.requestBetas()
	require.Len(t, betas, 1)
	assert.NotContains(t, betas[0], notesBetaHeader)
}

func TestGetAnthropicResponse_StreamShortTextBeforeToolIsNote(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, evStream(
		evTextBlock(0, "Let me search the web."),
		evServerToolBlock(1),
		evTextBlock(2, "The candle farm is on the Farm tab."),
		evMessageEnd("end_turn"),
	))
	b := streamTestBot(t, stub, true)
	rec := &sinkRecorder{}

	reply, err := askStubbedModel(t, b, rec.sinks(true))

	require.NoError(t, err)
	assert.Equal(t, []string{"Let me search the web."}, rec.notes)
	assert.Equal(t, []string{"The candle farm is on the Farm tab."}, rec.segments)
	assert.Equal(t, "The candle farm is on the Farm tab.", reply)
	assert.Contains(t, rec.progress, "", "the draft dropped the text that became a note")
}

func TestGetAnthropicResponse_StreamPauseTurnKeepsHeldText(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t,
		evStream(evTextBlock(0, "Let me look."), evMessageEnd("pause_turn")),
		evStream(evServerToolBlock(0), evTextBlock(1, "Found it."), evMessageEnd("end_turn")),
	)
	b := streamTestBot(t, stub, true)
	rec := &sinkRecorder{}

	reply, err := askStubbedModel(t, b, rec.sinks(true))

	require.NoError(t, err)
	assert.Len(t, stub.requestBetas(), 2, "pause_turn continues the turn with a second request")
	assert.Equal(t, []string{"Let me look."}, rec.notes, "the held text carried over the pause and the tool call made it a note")
	assert.Equal(t, []string{"Found it."}, rec.segments)
	assert.Equal(t, "Found it.", reply)
}

// A short run before a pause_turn that can be no note, two text blocks or
// one citing a source, is answer at the pause: sent as a segment and filed
// with the reply, though the continuation opens with a tool call.
func TestGetAnthropicResponse_StreamPauseTurnCommitsARunThatIsNoNote(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name, text string
		run        [][]string
	}{
		{"two blocks", "Let me look.", [][]string{evTextBlock(0, "Let me "), evTextBlock(1, "look.")}},
		{"one cited block", "The farm reopened.", [][]string{evCitedTextBlock(0, newsLocation, "The farm reopened.")}},
	} {
		t.Run(c.name, func(t *testing.T) {
			stub := newAnthropicStub(t,
				evStream(append(c.run, evMessageEnd("pause_turn"))...),
				evStream(evServerToolBlock(0), evTextBlock(1, "Found it."), evMessageEnd("end_turn")),
			)
			b := streamTestBot(t, stub, true)
			rec := &sinkRecorder{}

			reply, err := askStubbedModel(t, b, rec.sinks(true))

			require.NoError(t, err)
			assert.Len(t, stub.requestBetas(), 2, "pause_turn continues the turn with a second request")
			assert.Empty(t, rec.notes)
			assert.Equal(t, []string{c.text, "Found it."}, rec.segments, "the run is sent at the pause")
			assert.Equal(t, c.text+"\n\nFound it.", reply, "and filed with the reply")
		})
	}
}

// evPausedInContainer is a paused response whose code execution ran in
// container id, which the API names in message_start (inStart) or in the
// final message_delta.
func evPausedInContainer(id string, inStart bool) []string {
	container := `"container":{"id":` + jsonString(id) + `,"expires_at":"2026-11-17T12:00:00Z","skills":[]}`
	start, end := evMessageStart(), evMessageEnd("pause_turn")
	if inStart {
		start = strings.Replace(start, `"content":[]`, container+`,"content":[]`, 1)
	} else {
		end[0] = strings.Replace(end[0], `"stop_sequence":null}`, `"stop_sequence":null,`+container+`}`, 1)
	}
	events := append([]string{start}, evServerToolBlock(0)...)
	return append(events, end...)
}

// requestContainer is the top-level container request i names, "" for none.
func requestContainer(t *testing.T, stub *anthropicStub, i int) string {
	t.Helper()
	var req struct {
		Container json.RawMessage `json:"container"`
	}
	require.NoError(t, json.Unmarshal(stub.body(t, i), &req))
	if len(req.Container) == 0 {
		return ""
	}
	var id string
	require.NoError(t, json.Unmarshal(req.Container, &id), "the container goes back as its id: %s", req.Container)
	return id
}

// H7 (EXT-17): a paused response that ran in a container is continued in
// that container: the continuation names its id, as the server-tools docs
// require, or files from earlier in the turn are lost. A turn that never ran
// in one names none.
func TestGetAnthropicResponse_PauseTurnContinuesInItsContainer(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, inStart := range []bool{true, false} {
		t.Run(fmt.Sprintf("named in message_start %v", inStart), func(t *testing.T) {
			stub := newAnthropicStub(t,
				evPausedInContainer("container_011_paused", inStart),
				evPausedInContainer("container_011_paused", inStart),
				evStream(evTextBlock(0, "Found it."), evMessageEnd("end_turn")),
			)
			b := streamTestBot(t, stub, false)

			reply, err := askStubbedModel(t, b, replySinks{})

			require.NoError(t, err)
			assert.Equal(t, "Found it.", reply)
			require.Len(t, stub.requestBetas(), 3)
			assert.Empty(t, requestContainer(t, stub, 0), "the first request names no container")
			assert.Equal(t, "container_011_paused", requestContainer(t, stub, 1), "the continuation runs in the paused response's container")
			assert.Equal(t, "container_011_paused", requestContainer(t, stub, 2), "and so does the next")
		})
	}

	stub := newAnthropicStub(t,
		evStream(evTextBlock(0, "Let me look."), evMessageEnd("pause_turn")),
		evStream(evTextBlock(0, "Found it."), evMessageEnd("end_turn")),
	)
	b := streamTestBot(t, stub, false)
	_, err := askStubbedModel(t, b, replySinks{})
	require.NoError(t, err)
	assert.Empty(t, requestContainer(t, stub, 1), "a paused response without a container is continued without one")
}

func TestGetAnthropicResponse_StreamPauseTurnLimitCommitsHeldText(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, evStream(evTextBlock(0, "Let me look."), evMessageEnd("pause_turn")))
	b := streamTestBot(t, stub, true)
	rec := &sinkRecorder{}

	reply, err := askStubbedModel(t, b, rec.sinks(true))

	require.NoError(t, err)
	assert.Len(t, stub.requestBetas(), maxPauseTurnContinuations+1)
	assert.Empty(t, rec.notes)
	want := strings.TrimSuffix(strings.Repeat("Let me look.\n\n", maxPauseTurnContinuations+1), "\n\n")
	assert.Equal(t, want, reply, "giving up on the turn returns the partial answer, held text included")
}

func TestGetAnthropicResponse_StreamOnlyNotesIsEmptyReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, evStream(
		evThinkingBlock(0, "Looking into it."),
		evMessageEnd("end_turn"),
	))
	b := streamTestBot(t, stub, true)
	rec := &sinkRecorder{}

	reply, err := askStubbedModel(t, b, rec.sinks(true))

	assert.Equal(t, []string{"Looking into it."}, rec.notes)
	assert.Equal(t, "", reply)
	assert.EqualError(t, err, emptyStreamError("end_turn", "", 0, defaultMaxTokens).Error())
}

func TestGetAnthropicResponse_StreamPlaceholderNeverShown(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, evStream(
		evTextBlock(0, "Here is the answer, long enough to stand alone."+strings.Repeat(" ok", 100)),
		evThinkingBlock(1, interruptedNotePlaceholder),
		evMessageEnd("max_tokens"),
	))
	b := streamTestBot(t, stub, true)
	rec := &sinkRecorder{}

	reply, err := askStubbedModel(t, b, rec.sinks(true))

	require.Equal(t, answerLimitError{maxTokens: defaultMaxTokens}, err)
	assert.Empty(t, rec.notes)
	assert.NotContains(t, reply, interruptedNotePlaceholder)
	assert.Len(t, rec.segments, 1)
}
