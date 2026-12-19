package main

// Video Task 7: the view_frames tool and the client-tool loop. A bot with
// its video feature on offers the model view_frames on every request; a
// call stops the response for tool use, and the turn's loop answers each
// call in order, a text and the image on success, a fixed text on failure,
// within the call's budget of lookups and a cap on round trips. Nothing of
// the exchange reaches memory or the database. Tests that run the real
// ffmpeg skip without it (requireFFmpeg); the others stand in for the
// probe and the render (lookupTools), planning the sheet as renderSheet
// does, so the frames' times are the real ones.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"io/fs"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/param"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lookupTools stand in for the probe and the render of the test's video
// work: the probe of a 320×240 H.264 MP4 as long as its stored video (5 s
// unless durations says otherwise, by its path), or probeErr; the render
// planned as renderSheet plans it (planSheet: the frames' times, clamped),
// a small JPEG with those times, or sheetErr; each render first runs
// inRender, when set, whose error fails it.
type lookupTools struct {
	mu                 sync.Mutex
	durations          map[string]float64
	probeErr, sheetErr error
	inRender           func(ctx context.Context, path string, spec sheetSpec) error
	specs              []sheetSpec
	probes, renders    atomic.Int32
}

// standInLookupTools installs lookupTools for the test.
func standInLookupTools(t *testing.T) *lookupTools {
	t.Helper()
	tools := &lookupTools{durations: map[string]float64{}}
	prevProbe, prevSheet := videoProbe, videoSheet
	t.Cleanup(func() { videoProbe, videoSheet = prevProbe, prevSheet })
	videoProbe = func(ctx context.Context, path, kind string) (mediaProbe, error) {
		tools.probes.Add(1)
		if _, err := os.Stat(path); err != nil {
			return mediaProbe{}, err
		}
		tools.mu.Lock()
		defer tools.mu.Unlock()
		if tools.probeErr != nil {
			return mediaProbe{}, tools.probeErr
		}
		duration, ok := tools.durations[path]
		if !ok {
			duration = 5
		}
		return mediaProbe{Format: "mov,mp4,m4a,3gp,3g2,mj2", Codec: "h264", Duration: duration, Width: 320, Height: 240}, nil
	}
	videoSheet = func(ctx context.Context, path string, probe mediaProbe, spec sheetSpec) ([]byte, []float64, error) {
		tools.renders.Add(1)
		tools.mu.Lock()
		tools.specs = append(tools.specs, spec)
		hook, err := tools.inRender, tools.sheetErr
		tools.mu.Unlock()
		if hook != nil {
			if err := hook(ctx, path, spec); err != nil {
				return nil, nil, err
			}
		}
		if err != nil {
			return nil, nil, err
		}
		plan, err := planSheet(probe, spec)
		if err != nil {
			return nil, nil, err
		}
		return tinyJPEG(), plan.times, nil
	}
	return tools
}

// set sets the tools' errors and render hook.
func (l *lookupTools) set(probeErr, sheetErr error, inRender func(ctx context.Context, path string, spec sheetSpec) error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.probeErr, l.sheetErr, l.inRender = probeErr, sheetErr, inRender
}

// lastSpec is the spec of the tools' last render.
func (l *lookupTools) lastSpec(t *testing.T) sheetSpec {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	require.NotEmpty(t, l.specs, "a render ran")
	return l.specs[len(l.specs)-1]
}

// tinyJPEG is an 8×8 JPEG, a stand-in render's image.
func tinyJPEG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for i := range 8 {
		img.Set(i, i, color.RGBA{R: 200, A: 255})
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// lookupBot is a bot with video on, whose model is stub (nil for none),
// its store in a directory of the test's own (setupBotForTest).
func lookupBot(t *testing.T, stub *anthropicStub) *Bot {
	t.Helper()
	b, _ := historyTestBot(t, stub)
	cfg := VideoConfig{}.withDefaults()
	b.video = &cfg
	return b
}

// lookupVideo saves data, probed as probe, as conversation k's video of
// Telegram message tgID, linked to a user row of its own, the customer's,
// which it returns too.
func lookupVideo(t *testing.T, b *Bot, k convKey, tgID int, data []byte, probe mediaProbe) (Video, Message) {
	t.Helper()
	return lookupVideoFrom(t, b, k, tgID, customer.ID, data, probe)
}

// lookupVideoFrom is lookupVideo with the video's message's row the sender
// with id's: whose videos' share another person's lookups of it are
// charged to, beside the asker's own share (videoSender).
func lookupVideoFrom(t *testing.T, b *Bot, k convKey, tgID int, sender int64, data []byte, probe mediaProbe) (Video, Message) {
	t.Helper()
	row := b.createMessage(k, sender, "customer", "user", "", true) // the name as ever: only the id tells the sender
	row.TelegramMessageID = tgID
	require.NoError(t, b.storeMessage(&row))
	v, err := b.saveVideo(k, tgID, "video", data, probe)
	require.NoError(t, err)
	require.NoError(t, b.linkVideoToMessage(v.ID, row.ID))
	v.MessageID = row.ID
	return v, row
}

// standInVideo is lookupVideo of a 5 s stand-in video: the customer's.
func standInVideo(t *testing.T, b *Bot, k convKey, tgID int) (Video, Message) {
	t.Helper()
	return standInVideoFrom(t, b, k, tgID, customer.ID)
}

// standInVideoFrom is a 5 s stand-in video the sender with id sent
// (lookupVideoFrom).
func standInVideoFrom(t *testing.T, b *Bot, k convKey, tgID int, sender int64) (Video, Message) {
	t.Helper()
	probe := mp4Probe()
	probe.Width, probe.Height = 320, 240
	return lookupVideoFrom(t, b, k, tgID, sender, standInClip, probe)
}

// realVideo is lookupVideo of a real seconds-long clip (videoClip), probed
// for real.
func realVideo(t *testing.T, b *Bot, k convKey, tgID, seconds int) Video {
	t.Helper()
	clip := videoClip(t, seconds)
	staged := filepath.Join(t.TempDir(), "media")
	require.NoError(t, os.WriteFile(staged, clip, 0o600))
	probe, err := probeMedia(context.Background(), staged, "video")
	require.NoError(t, err)
	v, _ := lookupVideo(t, b, k, tgID, clip, probe)
	return v
}

// askAbout calls the model of b with question, as conversation k's turn,
// and returns its reply.
func askAbout(t *testing.T, b *Bot, k convKey, question string, sinks replySinks) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	return askWithin(ctx, t, b, k, question, sinks)
}

// askWithin is askAbout within ctx, ctx made the context of a turn that
// read every message row of b (inTurnReadingAll), so its lookups may name
// any video b stores.
func askWithin(ctx context.Context, t *testing.T, b *Bot, k convKey, question string, sinks replySinks) (string, error) {
	t.Helper()
	ctx = inTurnReadingAll(ctx, t, b)
	messages := []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(question))}
	return b.getAnthropicResponse(ctx, k, messages, false, "alice", "Alice", "", false, "en", 0, sinks)
}

// lookupCall is a stream whose response calls view_frames with each input
// in turn and stops for tool use: call ids toolu_1, toolu_2, ...
func lookupCall(inputs ...string) []string {
	var parts [][]string
	for i, in := range inputs {
		parts = append(parts, evToolUseBlock(i, fmt.Sprintf("toolu_%d", i+1), viewFramesToolName, in))
	}
	return evStream(append(parts, evMessageEnd("tool_use"))...)
}

// callsOf is a stream whose response calls tool name with each input in
// turn and stops for tool use: call ids <prefix>_1, <prefix>_2, ..., so
// the steps of a call never repeat an id.
func callsOf(prefix, name string, inputs ...string) []string {
	parts := make([][]string, 0, len(inputs)+1)
	for i, in := range inputs {
		parts = append(parts, evToolUseBlock(i, fmt.Sprintf("%s_%d", prefix, i+1), name, in))
	}
	return evStream(append(parts, evMessageEnd("tool_use"))...)
}

// checkToolExchange checks one request body as the API would: every client
// call of an assistant message is answered, in order, by the next user
// message's tool results and by nothing else; no call and no result is sent
// twice; no call is left unanswered; at most 4 cache breakpoints.
func checkToolExchange(t *testing.T, body []byte) {
	t.Helper()
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type      string `json:"type"`
				ID        string `json:"id"`
				ToolUseID string `json:"tool_use_id"`
			} `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(body, &req))
	uses, results := map[string]int{}, map[string]int{}
	var pending []string
	for i, m := range req.Messages {
		var calls, answers []string
		for _, c := range m.Content {
			switch c.Type {
			case "tool_use":
				calls = append(calls, c.ID)
				uses[c.ID]++
			case "tool_result":
				answers = append(answers, c.ToolUseID)
				results[c.ToolUseID]++
			}
		}
		if m.Role == "assistant" {
			pending = append(pending, calls...)
			continue
		}
		assert.Equal(t, pending, answers, "message %d answers the calls before it, in order, and nothing else", i)
		pending = nil
	}
	for id, n := range uses {
		assert.Equal(t, 1, n, "call %s sent once", id)
	}
	for id, n := range results {
		assert.Equal(t, 1, n, "result of %s sent once", id)
	}
	assert.Empty(t, pending, "no call left unanswered")
	assert.LessOrEqual(t, cacheBreakpoints(t, body), 4)
}

// answer is a stream whose response is text, ending the turn.
func answer(text string) []string {
	return evStream(evTextBlock(0, text), evMessageEnd("end_turn"))
}

// frameAt is view_frames' input for count frames of ref from start to end.
func frameAt(ref string, start, end float64, count int) string {
	return fmt.Sprintf(`{"video":%q,"start":%v,"end":%v,"count":%d}`, ref, start, end, count)
}

// toolResultView is a tool_result block as a request carried it.
type toolResultView struct {
	Type         string          `json:"type"`
	ToolUseID    string          `json:"tool_use_id"`
	IsError      bool            `json:"is_error"`
	CacheControl json.RawMessage `json:"cache_control"`
	Content      []struct {
		Type   string `json:"type"`
		Text   string `json:"text"`
		Source struct {
			Type      string `json:"type"`
			MediaType string `json:"media_type"`
			Data      string `json:"data"`
		} `json:"source"`
	} `json:"content"`
}

// text is the result's text blocks, joined.
func (r toolResultView) text() string {
	var sb strings.Builder
	for _, c := range r.Content {
		if c.Type == "text" {
			sb.WriteString(c.Text)
		}
	}
	return sb.String()
}

// jpeg is the result's image, decoded from base64; nil when it has none.
func (r toolResultView) jpeg(t *testing.T) []byte {
	t.Helper()
	for _, c := range r.Content {
		if c.Type == "image" {
			assert.Equal(t, "base64", c.Source.Type)
			assert.Equal(t, "image/jpeg", c.Source.MediaType)
			data, err := base64.StdEncoding.DecodeString(c.Source.Data)
			require.NoError(t, err)
			return data
		}
	}
	return nil
}

// requestView is the parts of a request body the tests read.
type requestView struct {
	Tools      []json.RawMessage `json:"tools"`
	ToolChoice json.RawMessage   `json:"tool_choice"`
	Messages   []struct {
		Role    string            `json:"role"`
		Content []json.RawMessage `json:"content"`
	} `json:"messages"`
}

// requestOf is request i of stub.
func requestOf(t *testing.T, stub *anthropicStub, i int) requestView {
	t.Helper()
	var req requestView
	require.NoError(t, json.Unmarshal(stub.body(t, i), &req))
	return req
}

// toolResultsOf is the tool_result blocks of request i's last message.
func toolResultsOf(t *testing.T, stub *anthropicStub, i int) []toolResultView {
	t.Helper()
	req := requestOf(t, stub, i)
	require.NotEmpty(t, req.Messages)
	last := req.Messages[len(req.Messages)-1]
	require.Equal(t, "user", last.Role)
	var results []toolResultView
	for _, raw := range last.Content {
		var r toolResultView
		require.NoError(t, json.Unmarshal(raw, &r))
		require.Equal(t, "tool_result", r.Type, "the results' message holds tool results alone")
		results = append(results, r)
	}
	return results
}

// resultViews is results as they go in a request.
func resultViews(t *testing.T, results []anthropic.BetaContentBlockParamUnion) []toolResultView {
	t.Helper()
	views := make([]toolResultView, 0, len(results))
	for _, r := range results {
		raw, err := json.Marshal(r)
		require.NoError(t, err)
		var v toolResultView
		require.NoError(t, json.Unmarshal(raw, &v))
		require.Equal(t, "tool_result", v.Type)
		views = append(views, v)
	}
	return views
}

// toolCallMessage is a response that calls tools, each call a name and an
// input, with ids toolu_1, toolu_2, ...
func toolCallMessage(t *testing.T, calls ...[2]string) anthropic.BetaMessage {
	t.Helper()
	blocks := make([]string, 0, len(calls))
	for i, c := range calls {
		blocks = append(blocks, fmt.Sprintf(`{"type":"tool_use","id":"toolu_%d","name":%s,"input":%s}`, i+1, jsonString(c[0]), c[1]))
	}
	var msg anthropic.BetaMessage
	require.NoError(t, json.Unmarshal([]byte(`{"id":"msg_test","type":"message","role":"assistant","model":"claude-haiku-4-5",`+
		`"content":[`+strings.Join(blocks, ",")+`],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`), &msg))
	return msg
}

// lookups is view_frames calls of each input, for toolCallMessage.
func lookups(inputs ...string) [][2]string {
	calls := make([][2]string, 0, len(inputs))
	for _, in := range inputs {
		calls = append(calls, [2]string{viewFramesToolName, in})
	}
	return calls
}

// rowCount is how many rows of messages the database holds, deleted or
// not.
func rowCount(t *testing.T, b *Bot) int64 {
	t.Helper()
	var n int64
	require.NoError(t, b.db.Unscoped().Model(&Message{}).Count(&n).Error)
	return n
}

// memoryOf is conversation k's memory, each message's row, side, text and images.
func memoryOf(b *Bot, k convKey) []string {
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	mem := b.chatMemories[k]
	if mem == nil {
		return nil
	}
	texts := make([]string, 0, len(mem.Messages))
	for _, m := range mem.Messages {
		texts = append(texts, fmt.Sprint(m.ID, m.IsUser, m.Text, m.ImageFileIDs, m.ImageLabels))
	}
	return texts
}

// captureInfoLocked records InfoLogger for the rest of the test, readable
// while other goroutines log.
func captureInfoLocked(t *testing.T) *lockedBuffer {
	t.Helper()
	logged := &lockedBuffer{}
	prev := InfoLogger
	InfoLogger = log.New(logged, "", 0)
	t.Cleanup(func() { InfoLogger = prev })
	return logged
}

// lookupLines is the "[video] lookup" lines of logged.
func lookupLines(logged string) []string {
	var lines []string
	for line := range strings.SplitSeq(logged, "\n") {
		if strings.Contains(line, "[video] lookup") {
			lines = append(lines, line)
		}
	}
	return lines
}

// shortLookupDeadline sets lookupDeadline to d for the test.
func shortLookupDeadline(t *testing.T, d time.Duration) {
	t.Helper()
	prev := lookupDeadline
	lookupDeadline = d
	t.Cleanup(func() { lookupDeadline = prev })
}

// R7-1 (the plan's test): with video off there is no lookup tool (Tools nil
// when no other tool is on); with it on the tool is there, strict, its four
// fields required and no other allowed, count's bound in its description
// and no numeric bound in the schema, after the MCP and web tools; built
// the same every time.
func TestBuildMessageParams_ViewFramesTool(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	messages := []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock("hi"))}
	params := b.buildMessageParams(messages, false, "", "", "", false, "", 0)
	assert.Nil(t, params.Tools, "video off and nothing else on: no tools at all")
	raw, err := json.Marshal(params)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), viewFramesToolName)

	cfg := VideoConfig{}.withDefaults()
	cfg.MaxFramesPerLookup = 9
	b.video = &cfg
	params = b.buildMessageParams(messages, false, "", "", "", false, "", 0)
	require.Len(t, params.Tools, 1)
	raw, err = json.Marshal(params.Tools[0])
	require.NoError(t, err)
	var tool struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Strict      *bool  `json:"strict"`
		Eager       *bool  `json:"eager_input_streaming"`
		InputSchema struct {
			Type                 string                    `json:"type"`
			Properties           map[string]map[string]any `json:"properties"`
			Required             []string                  `json:"required"`
			AdditionalProperties *bool                     `json:"additionalProperties"`
		} `json:"input_schema"`
	}
	require.NoError(t, json.Unmarshal(raw, &tool))
	assert.Equal(t, "view_frames", tool.Name)
	require.NotNil(t, tool.Strict)
	assert.True(t, *tool.Strict, "strict tool use")
	assert.Nil(t, tool.Eager, "no eager input streaming: the input is tiny")
	assert.Equal(t, "object", tool.InputSchema.Type)
	assert.ElementsMatch(t, []string{"video", "start", "end", "count"}, tool.InputSchema.Required)
	require.NotNil(t, tool.InputSchema.AdditionalProperties)
	assert.False(t, *tool.InputSchema.AdditionalProperties)
	assert.Equal(t, map[string]string{"video": "string", "start": "number", "end": "number", "count": "integer"}, func() map[string]string {
		types := map[string]string{}
		for name, p := range tool.InputSchema.Properties {
			types[name] = fmt.Sprint(p["type"])
			for _, bound := range []string{"minimum", "maximum", "enum", "exclusiveMinimum", "exclusiveMaximum"} {
				assert.NotContains(t, p, bound, "strict mode takes no numeric bound: %s", name)
			}
		}
		return types
	}())
	for _, want := range []string{"from 1 to 9", "count 1", "end is ignored", "seconds", "v3", "left", "narrow", "at most 60 s apart"} {
		assert.Contains(t, tool.Description, want)
	}
	assert.Contains(t, tool.InputSchema.Properties["end"]["description"], "at most 60 s from start when count is above 1")
	for range 20 {
		again, err := json.Marshal(b.buildMessageParams(messages, false, "", "", "", false, "", 0).Tools[0])
		require.NoError(t, err)
		require.Equal(t, string(raw), string(again), "the same on every request")
	}

	b.config.MCPServers = []MCPServer{{Name: "docs", URL: "https://example.com/mcp"}}
	b.config.WebSearch = &WebSearchConfig{AllowedDomains: []string{"example.com"}, Fetch: true}
	params = b.buildMessageParams(messages, false, "", "", "", false, "", 0)
	require.Len(t, params.Tools, 4)
	assert.NotNil(t, params.Tools[0].OfMCPToolset, "MCP first")
	assert.NotNil(t, params.Tools[1].OfWebSearchTool20260318, "then web search")
	assert.NotNil(t, params.Tools[2].OfWebFetchTool20260318, "and fetch")
	require.NotNil(t, params.Tools[3].OfTool, "then view_frames")
	assert.Equal(t, viewFramesToolName, params.Tools[3].OfTool.Name)
}

// The plan's test, with a real clip: the model asks for one frame at 1 s;
// request 2 carries the call's tool_result, "frame at 0:01.0, lookups left:
// 5" and the frame as base64 JPEG, within both sizing limits and never
// upscaled; the reply is the final text; memory and the stored rows are
// unchanged: nothing of the exchange is kept.
func TestGetAnthropicResponse_ViewFramesLoop(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	stub := newAnthropicStub(t, lookupCall(frameAt("v1", 1, 1, 1)), answer("It's a cat."))
	b := lookupBot(t, stub)
	k := chatKey(42)
	v := realVideo(t, b, k, 10, 5)
	require.Equal(t, "v1", v.Ref)
	storeUserText(t, b, 42, "what happens at 0:01?")
	memBefore, rowsBefore := memoryOf(b, k), rowCount(t, b)

	reply, err := askAbout(t, b, k, "what happens at 0:01?", replySinks{})

	require.NoError(t, err)
	assert.Equal(t, "It's a cat.", reply)
	require.Len(t, stub.requestBetas(), 2)
	req := requestOf(t, stub, 1)
	require.Len(t, req.Messages, 3, "the question, the response that called the tool, its result")
	assert.Equal(t, "assistant", req.Messages[1].Role)
	assert.Contains(t, string(req.Messages[1].Content[0]), `"id":"toolu_1"`, "the response goes back as it was")
	results := toolResultsOf(t, stub, 1)
	require.Len(t, results, 1)
	r := results[0]
	assert.Equal(t, "toolu_1", r.ToolUseID)
	assert.False(t, r.IsError)
	assert.Equal(t, "frame at 0:01.0, lookups left: 5", r.text())
	require.Len(t, r.Content, 2, "[text, image]")
	assert.Equal(t, "text", r.Content[0].Type)
	frame := r.jpeg(t)
	cfg, format, err := image.DecodeConfig(bytes.NewReader(frame))
	require.NoError(t, err)
	assert.Equal(t, "jpeg", format)
	assert.LessOrEqual(t, max(cfg.Width, cfg.Height), maxImageEdge)
	assert.LessOrEqual(t, ((cfg.Width+27)/28)*((cfg.Height+27)/28), maxImageTokens)
	assert.Equal(t, []int{320, 240}, []int{cfg.Width, cfg.Height}, "one frame at full detail, never upscaled")
	assert.Equal(t, memBefore, memoryOf(b, k), "memory is unchanged")
	assert.Equal(t, rowsBefore, rowCount(t, b), "no row is stored")
	requireJobsFree(t, b)
	assert.Zero(t, len(toolSlots), "no tool slot is held")
}

// The plan's test, and R7-2: every view_frames call counts against
// max_lookups, several in one response too, and a failed one as one that
// succeeds; past the budget each is answered so, nothing run. The video is
// probed once for the call, however many lookups of it (R7-11).
func TestViewFrames_BudgetCountsEveryCall(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const budgetUsed = "lookup budget used up (2 per turn); answer from what you have"
	for name, c := range map[string]struct {
		inputs  []string
		want    []string
		errs    []bool
		renders int32
	}{
		"three in one response": {[]string{frameAt("v1", 0, 0, 1), frameAt("v1", 2, 2, 1), frameAt("v1", 4, 4, 1)},
			[]string{"frame at 0:00.0, lookups left: 1", "frame at 0:02.0, lookups left: 0", budgetUsed}, []bool{false, false, true}, 2},
		"a failed call counts": {[]string{frameAt("v1", 0, 1, 0), frameAt("v1", 2, 2, 1), frameAt("v1", 4, 4, 1)},
			[]string{"invalid input: count must be a whole number from 1 to 12", "frame at 0:02.0, lookups left: 0", budgetUsed},
			[]bool{true, false, true}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			stub := newAnthropicStub(t, lookupCall(c.inputs...), answer("Done."))
			b := lookupBot(t, stub)
			b.video.MaxLookups = 2
			tools := standInLookupTools(t)
			standInVideo(t, b, chatKey(42), 10)

			reply, err := askAbout(t, b, chatKey(42), "look", replySinks{})

			require.NoError(t, err)
			assert.Equal(t, "Done.", reply)
			results := toolResultsOf(t, stub, 1)
			require.Len(t, results, 3, "one result for each call, in order")
			for i, r := range results {
				assert.Equal(t, fmt.Sprintf("toolu_%d", i+1), r.ToolUseID)
				assert.Equal(t, c.want[i], r.text(), "call %d", i+1)
				assert.Equal(t, c.errs[i], r.IsError, "call %d", i+1)
				assert.Equal(t, !c.errs[i], r.jpeg(t) != nil, "an image on success alone: call %d", i+1)
			}
			assert.Equal(t, c.renders, tools.renders.Load(), "nothing runs past the budget")
			assert.Equal(t, int32(1), tools.probes.Load(), "the video is probed once a call (R7-11)")
		})
	}
}

// The plan's test: another conversation's ref is not found; a video past
// its expiry is no longer available; both is_error, nothing run.
func TestViewFrames_ScopingAndExpiry(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := lookupBot(t, nil)
	tools := standInLookupTools(t)
	standInVideo(t, b, otherChat, 10)
	standInVideo(t, b, otherChat, 11)
	standInVideo(t, b, privateChat, 12)

	views := resultViews(t, b.runClientTools(inTurnReadingAll(t.Context(), t, b), privateChat, toolCallMessage(t, lookups(frameAt("v2", 1, 1, 1))...), b.newLookupBudget()))
	require.Len(t, views, 1)
	assert.True(t, views[0].IsError)
	assert.Equal(t, "video v2 not found in this chat", views[0].text(), "otherChat's v2: no video of privateChat's")

	b.clock.(*MockClock).Advance(time.Duration(b.video.RetentionHours) * time.Hour)
	views = resultViews(t, b.runClientTools(inTurnReadingAll(t.Context(), t, b), privateChat, toolCallMessage(t, lookups(frameAt("v1", 1, 1, 1))...), b.newLookupBudget()))
	require.Len(t, views, 1)
	assert.True(t, views[0].IsError)
	assert.Equal(t, "video v1 is no longer available", views[0].text())
	assert.Zero(t, tools.renders.Load())
}

// The plan's test: a call of a tool the bot has none of is is_error
// "unknown tool <name>", using one of the budget, as a failed lookup does
// (I-27), and the calls around it go on.
func TestRunClientTools_UnknownTool(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := lookupBot(t, nil)
	logged := captureInfoLocked(t)
	standInLookupTools(t)
	standInVideo(t, b, privateChat, 10)
	budget := b.newLookupBudget()

	views := resultViews(t, b.runClientTools(inTurnReadingAll(t.Context(), t, b), privateChat,
		toolCallMessage(t, [2]string{"other", `{}`}, [2]string{viewFramesToolName, frameAt("v1", 1, 1, 1)}), budget))

	require.Len(t, views, 2)
	assert.Equal(t, "toolu_1", views[0].ToolUseID)
	assert.True(t, views[0].IsError)
	assert.Equal(t, "unknown tool other", views[0].text())
	assert.Equal(t, "toolu_2", views[1].ToolUseID)
	assert.False(t, views[1].IsError)
	assert.Equal(t, "frame at 0:01.0, lookups left: 4", views[1].text(), "the unknown tool took a lookup")
	assert.Equal(t, 2, budget.used)

	name := strings.Repeat("x", 300)
	views = resultViews(t, b.runClientTools(inTurnReadingAll(t.Context(), t, b), privateChat, toolCallMessage(t, [2]string{name, `{}`}), budget))
	require.Len(t, views, 1)
	assert.Equal(t, "unknown tool "+name, views[0].text(), "the model's own name, whole")
	assert.Contains(t, logged.String(), "unknown tool \""+strings.Repeat("x", 64)+"…\"")
	assert.NotContains(t, logged.String(), strings.Repeat("x", 65), "the log clips it")
}

// The plan's test, with R7-7: a model that never stops calling makes
// exactly maxToolSteps+2 requests: maxToolSteps round trips, then the calls
// of the next response answered "no more lookups this turn" with none run,
// and one last request with tool_choice none, no cache breakpoint on its
// messages (HC2-8); that one still calling ends the call with what it has
// (here nothing, the usual empty reply). The budget (max_lookups 20) is
// large enough that the cap, not the budget, turns the tools off.
func TestGetAnthropicResponse_ToolStepCap(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, lookupCall(frameAt("v1", 1, 1, 1)))
	b := lookupBot(t, stub)
	b.video.MaxLookups = maxVideoMaxLookups
	tools := standInLookupTools(t)
	standInVideo(t, b, chatKey(42), 10)

	reply, err := askAbout(t, b, chatKey(42), "look again and again", replySinks{})

	assert.Empty(t, reply)
	assert.EqualError(t, err, emptyStreamError("tool_use", "", 0, defaultMaxTokens).Error())
	require.Len(t, stub.requestBetas(), maxToolSteps+2)
	for i := range maxToolSteps + 1 {
		assert.Empty(t, requestOf(t, stub, i).ToolChoice, "request %d leaves tool_choice to the default", i)
	}
	last := requestOf(t, stub, maxToolSteps+1)
	assert.JSONEq(t, `{"type":"none"}`, string(last.ToolChoice), "the last request asks for an answer without tools")
	assert.Len(t, last.Tools, 1, "the tools stay as they were: only tool_choice changes")
	assert.Equal(t, 1, cacheBreakpointsIn(t, stub.body(t, maxToolSteps), "messages"), "the request before it: the newest result's")
	assert.Zero(t, cacheBreakpointsIn(t, stub.body(t, maxToolSteps+1), "messages"), "none on its messages (HC2-8)")
	capped := toolResultsOf(t, stub, maxToolSteps+1)
	require.Len(t, capped, 1)
	assert.True(t, capped[0].IsError)
	assert.Equal(t, "no more lookups this turn; answer from what you have", capped[0].text())
	assert.Equal(t, int32(maxToolSteps), tools.renders.Load(), "each step's lookup ran, none at the cap")
	for i := 1; i <= maxToolSteps; i++ {
		results := toolResultsOf(t, stub, i)
		require.Len(t, results, 1)
		assert.False(t, results[0].IsError, "step %d", i)
		assert.Equal(t, fmt.Sprintf("frame at 0:01.0, lookups left: %d", maxVideoMaxLookups-i), results[0].text(), "step %d", i)
	}
}

// R7-7: the last request, with tool_choice none, is answered, and its
// answer is the reply (max_lookups 20: the cap comes first).
func TestGetAnthropicResponse_ToolStepCapAnswersWithoutTools(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	streams := make([][]string, 0, maxToolSteps+2)
	for range maxToolSteps + 1 {
		streams = append(streams, lookupCall(frameAt("v1", 1, 1, 1)))
	}
	streams = append(streams, answer("From what I saw: a cat."))
	stub := newAnthropicStub(t, streams...)
	b := lookupBot(t, stub)
	b.video.MaxLookups = maxVideoMaxLookups
	standInLookupTools(t)
	standInVideo(t, b, chatKey(42), 10)

	reply, err := askAbout(t, b, chatKey(42), "look", replySinks{})

	require.NoError(t, err)
	assert.Equal(t, "From what I saw: a cat.", reply)
	require.Len(t, stub.requestBetas(), maxToolSteps+2)
	assert.JSONEq(t, `{"type":"none"}`, string(requestOf(t, stub, maxToolSteps+1).ToolChoice))
}

// Ruling 11 end to end (C4): a ref that is a video only of another
// conversation (another chat; another bot in the same chat; another forum
// topic; another Business connection of the same chat) is "not found in
// this chat", nothing run, and the next request carries no image, frame
// time or label of that video's.
func TestViewFrames_AnotherConversationsVideoIsNotFound(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const forum = int64(-100777)
	for name, c := range map[string]struct {
		here, there convKey
		otherBot    bool
	}{
		"another chat":                   {here: privateChat, there: otherChat},
		"another bot in the same chat":   {here: privateChat, there: privateChat, otherBot: true},
		"another forum topic":            {here: convKey{chatID: forum, threadID: 5}, there: convKey{chatID: forum, threadID: 6}},
		"another Business connection":    {here: convKey{businessConnectionID: "bc1", chatID: customer.ID}, there: convKey{businessConnectionID: "bc2", chatID: customer.ID}},
		"the Business chat, not the bot": {here: convKey{chatID: customer.ID}, there: convKey{businessConnectionID: "bc1", chatID: customer.ID}},
	} {
		t.Run(name, func(t *testing.T) {
			stub := newAnthropicStub(t, lookupCall(frameAt("v1", 1, 1, 1)), answer("I can't see it."))
			b := lookupBot(t, stub)
			tools := standInLookupTools(t)
			owner := b
			if c.otherBot {
				other := b.config
				other.ID = "other_bot"
				var err error
				owner, err = NewBot(context.Background(), b.db, other, b.clock, b.tgBot)
				require.NoError(t, err)
				owner.noteServerTime(b.clock.Now())
				owner.videoRoot, owner.video = b.videoRoot, b.video
				t.Cleanup(func() { stopPendingTimers(owner) })
			}
			v, row := standInVideo(t, owner, c.there, 10)
			label := "Video v1 (0:05, 320×240, 12 frames every 0.4 s; lookups until 2099-01-01 00:00 UTC)"
			require.NoError(t, owner.db.Model(&Message{}).Where("id = ?", row.ID).Updates(map[string]any{"image_labels": `["` + label + `"]`}).Error)

			reply, err := askAbout(t, b, c.here, "what is in v1?", replySinks{})

			require.NoError(t, err)
			assert.Equal(t, "I can't see it.", reply)
			results := toolResultsOf(t, stub, 1)
			require.Len(t, results, 1)
			assert.True(t, results[0].IsError)
			assert.Equal(t, "video v1 not found in this chat", results[0].text())
			assert.Zero(t, tools.renders.Load()+tools.probes.Load(), "nothing of it read")
			body := string(stub.body(t, 1))
			for _, leak := range []string{`"base64"`, `"type":"image"`, "frame at 0:", "frames at 0:", label, "lookups until", v.Path,
				filepath.Base(filepath.Dir(filepath.Dir(v.Path)))} {
				assert.NotContains(t, body, leak)
			}
		})
	}
}

// R7-2: the input is checked in order, before anything is read, and every
// failure is "invalid input: <detail>" and counts against the budget:
// negative, NaN and infinite times (refused, never clamped; JSON carries
// no NaN or infinity, so viewFrames is called directly), a count out of
// range, a ref that is none (never echoed back). Then a reversed range is
// swapped and both times clamped to the video; count 1 is one frame at
// start, end ignored; count above 1 over an empty range is invalid; a
// video of no known duration gives one frame at 0. Each text reports the
// times the frames really are (renderSheet's), not those asked for: a
// sheet's last tile, and a frame asked past its file's end. A sheet spans
// 60 s at most (maxLookupSpan), once swapped and clamped, and asks 1000
// frames a second of it at most (maxSheetRate), the rate measured on the
// range swapped and clamped too (sr1B3, scoped r1 F1): each refused before
// the slot, nothing run (B2, B3).
func TestViewFrames_ValidatesItsInput(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const (
		badTimes    = "invalid input: start and end must be seconds, 0 or more"
		badCount    = "invalid input: count must be a whole number from 1 to 12"
		badRef      = "invalid input: video must be a ref like v3"
		badSpan     = "invalid input: end must be after start when count is above 1"
		tooWide     = "invalid input: start and end at most 60 s apart when count is above 1"
		tooManyASec = "invalid input: count must be at most 1000 frames a second of the range"
	)
	b := lookupBot(t, nil)
	tools := standInLookupTools(t)
	standInVideo(t, b, privateChat, 10)
	still, _ := standInVideo(t, b, privateChat, 11)
	require.NoError(t, b.db.Model(&Video{}).Where("id = ?", still.ID).Update("duration", 0).Error)
	tools.durations[still.Path] = 0
	longer, _ := standInVideo(t, b, privateChat, 12) // its record says 6 s, its file 5 s
	require.NoError(t, b.db.Model(&Video{}).Where("id = ?", longer.ID).Update("duration", 6).Error)
	tools.durations[longer.Path] = 5
	long, _ := standInVideo(t, b, privateChat, 13) // two minutes
	require.NoError(t, b.db.Model(&Video{}).Where("id = ?", long.ID).Update("duration", 120).Error)
	tools.durations[long.Path] = 120
	nan, inf := math.NaN(), math.Inf(1)

	for name, c := range map[string]struct {
		in    viewFramesInput
		want  string
		frame bool
	}{
		"a negative start":             {viewFramesInput{Video: "v1", Start: -1, End: 2, Count: 1}, badTimes, false},
		"a negative end":               {viewFramesInput{Video: "v1", Start: 1, End: -0.5, Count: 2}, badTimes, false},
		"a start of -0.1":              {viewFramesInput{Video: "v1", Start: -0.1, End: 0, Count: 1}, badTimes, false},
		"a NaN start":                  {viewFramesInput{Video: "v1", Start: nan, End: 2, Count: 2}, badTimes, false},
		"a NaN end":                    {viewFramesInput{Video: "v1", Start: 1, End: nan, Count: 2}, badTimes, false},
		"an infinite start":            {viewFramesInput{Video: "v1", Start: inf, End: 2, Count: 1}, badTimes, false},
		"an infinite end":              {viewFramesInput{Video: "v1", Start: 1, End: inf, Count: 2}, badTimes, false},
		"a negatively infinite end":    {viewFramesInput{Video: "v1", Start: 1, End: -inf, Count: 2}, badTimes, false},
		"count 0":                      {viewFramesInput{Video: "v1", Start: 1, End: 2, Count: 0}, badCount, false},
		"count over the max":           {viewFramesInput{Video: "v1", Start: 1, End: 2, Count: 13}, badCount, false},
		"a negative count":             {viewFramesInput{Video: "v1", Start: 1, End: 2, Count: -3}, badCount, false},
		"a malformed input":            {viewFramesInput{malformed: true}, "invalid input: video, start, end and count are all required", false},
		"start equals end":             {viewFramesInput{Video: "v1", Start: 2, End: 2, Count: 3}, badSpan, false},
		"equal once clamped":           {viewFramesInput{Video: "v1", Start: 6, End: 9, Count: 3}, badSpan, false},
		"a reversed range, swapped":    {viewFramesInput{Video: "v1", Start: 4, End: 1, Count: 4}, "frames at 0:01.0–0:03.3, lookups left: 5", true},
		"end clamped to the video":     {viewFramesInput{Video: "v1", Start: 3, End: 99, Count: 2}, "frames at 0:03.0–0:04.0, lookups left: 5", true},
		"one frame past the end":       {viewFramesInput{Video: "v1", Start: 99, End: 0, Count: 1}, "frame at 0:05.0, lookups left: 5", true},
		"one frame, end ignored":       {viewFramesInput{Video: "v1", Start: 2, End: 1000, Count: 1}, "frame at 0:02.0, lookups left: 5", true},
		"no known duration: one at 0":  {viewFramesInput{Video: "v2", Start: 1, End: 3, Count: 12}, "frame at 0:00.0, lookups left: 5", true},
		"the frame where it really is": {viewFramesInput{Video: "v3", Start: 5.5, End: 0, Count: 1}, "frame at 0:05.0, lookups left: 5", true},
		"a sheet of 60 s":              {viewFramesInput{Video: "v4", Start: 10, End: 70, Count: 12}, "frames at 0:10.0–1:05.0, lookups left: 5", true},
		"a sheet of 60.1 s":            {viewFramesInput{Video: "v4", Start: 10, End: 70.1, Count: 12}, tooWide, false},
		"over 60 s once swapped":       {viewFramesInput{Video: "v4", Start: 100, End: 0, Count: 2}, tooWide, false},
		"over 60 s once clamped":       {viewFramesInput{Video: "v4", Start: 0, End: 1000, Count: 4}, tooWide, false},
		"60 s or less once clamped":    {viewFramesInput{Video: "v4", Start: 100, End: 1000, Count: 4}, "frames at 1:40.0–1:55.0, lookups left: 5", true},
		"one frame, any range":         {viewFramesInput{Video: "v4", Start: 0, End: 1000, Count: 1}, "frame at 0:00.0, lookups left: 5", true},
		"12 frames over 0.01 s":        {viewFramesInput{Video: "v1", Start: 1, End: 1.01, Count: 12}, tooManyASec, false},
		"12 over 0.01 s, reversed":     {viewFramesInput{Video: "v1", Start: 1.01, End: 1, Count: 12}, tooManyASec, false},
		"12 over 0.005 s once clamped": {viewFramesInput{Video: "v1", Start: 4.995, End: 99, Count: 12}, tooManyASec, false},
		"1000 frames a second":         {viewFramesInput{Video: "v1", Start: 1, End: 1.01, Count: 10}, "frames at 0:01.0–0:01.0, lookups left: 5", true},
	} {
		t.Run(name, func(t *testing.T) {
			budget := b.newLookupBudget()
			before := tools.renders.Load()
			text, frame, isErr := b.viewFrames(inTurnReadingAll(t.Context(), t, b), privateChat, c.in, budget)
			assert.Equal(t, c.want, text)
			assert.Equal(t, !c.frame, isErr)
			assert.Equal(t, c.frame, frame != nil)
			assert.Equal(t, 1, budget.used, "it counts against the budget")
			if !c.frame {
				assert.Equal(t, before, tools.renders.Load(), "nothing rendered")
			}
		})
	}
	_, _, _ = b.viewFrames(inTurnReadingAll(t.Context(), t, b), privateChat, viewFramesInput{Video: "v2", Start: 1, End: 3, Count: 12}, b.newLookupBudget())
	assert.Equal(t, sheetSpec{Frames: 1, MaxEdge: maxImageEdge, Threads: lookupThreads}, tools.lastSpec(t), "a still: one frame at 0, whatever the count")

	for _, ref := range []string{"../v1", "v1/../../x", "V1", " v1", "v01", "v1' OR 1=1 --", "", "v" + strings.Repeat("1", 10<<10)} {
		text, _, isErr := b.viewFrames(inTurnReadingAll(t.Context(), t, b), privateChat, viewFramesInput{Video: ref, Start: 1, End: 1, Count: 1}, b.newLookupBudget())
		assert.True(t, isErr)
		assert.Equal(t, badRef, text, "%.20q", ref)
	}
}

// The input as the model sends it (decodeViewFrames): its four fields, a
// count that is no whole number, a field missing or of the wrong type; each
// invalid one counts too.
func TestDecodeViewFrames(t *testing.T) {
	assert.Equal(t, viewFramesInput{Video: "v3", Start: 1.5, End: 2, Count: 4}, decodeViewFrames(json.RawMessage(`{"video":"v3","start":1.5,"end":2,"count":4}`)))
	assert.Equal(t, viewFramesInput{Video: "v3", Start: 1, End: 2, Count: 4}, decodeViewFrames(json.RawMessage(`{"video":"v3","start":1,"end":2,"count":4.0}`)))
	assert.Equal(t, 0, decodeViewFrames(json.RawMessage(`{"video":"v3","start":1,"end":2,"count":2.5}`)).Count, "no whole number: refused as count")
	assert.Equal(t, 0, decodeViewFrames(json.RawMessage(`{"video":"v3","start":1,"end":2,"count":1e300}`)).Count)
	for _, raw := range []string{`{}`, `{"video":"v3","start":1,"end":2}`, `{"video":"v3","start":"1","end":2,"count":1}`,
		`{"video":3,"start":1,"end":2,"count":1}`, `{"video":"v3","start":null,"end":2,"count":1}`, `[1]`, `not json`, ``} {
		assert.True(t, decodeViewFrames(json.RawMessage(raw)).malformed, raw)
	}

	b := lookupBot(t, nil)
	standInLookupTools(t)
	budget := b.newLookupBudget()
	views := resultViews(t, b.runClientTools(inTurnReadingAll(t.Context(), t, b), privateChat, toolCallMessage(t, lookups(`{"video":"v3"}`, frameAt("v3", 1, 2, 0))...), budget))
	require.Len(t, views, 2)
	assert.Equal(t, "invalid input: video, start, end and count are all required", views[0].text())
	assert.Equal(t, "invalid input: count must be a whole number from 1 to 12", views[1].text())
	assert.Equal(t, 2, budget.used)
}

// R7-6: each case's text, through runClientTools, in a Business chat. Each
// is one of the fixed texts, with the ref and a time alone: none carries
// the error behind it, the stored path, the conversation or its
// connection's ID. A DB error and a missing file among them.
func TestRunClientTools_FixedTexts(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	toolFailed := fmt.Errorf("%w: %w", errToolFailed, &toolError{tool: "ffmpeg", err: errors.New("exit status 1"), stderr: "SECRET stderr"})
	for name, c := range map[string]struct {
		input              string
		probeErr, sheetErr error
		setUp              func(t *testing.T, b *Bot, v Video)
		want               string
	}{
		"success, one frame":     {input: frameAt("v1", 2, 2, 1), want: "frame at 0:02.0, lookups left: 5"},
		"success, a sheet":       {input: frameAt("v1", 0, 4, 4), want: "frames at 0:00.0–0:03.0, lookups left: 5"},
		"not found":              {input: frameAt("v9", 1, 1, 1), want: "video v9 not found in this chat"},
		"expired":                {input: frameAt("v1", 1, 1, 1), want: "video v1 is no longer available", setUp: expire},
		"the file missing":       {input: frameAt("v1", 1, 1, 1), want: "video v1 is no longer available", setUp: removeFile},
		"unreadable":             {input: frameAt("v1", 1, 1, 1), probeErr: fmt.Errorf("%w: EIO", errMediaUnreadable), want: "video v1 is no longer available"},
		"the directory refused":  {input: frameAt("v1", 1, 1, 1), probeErr: fmt.Errorf("ffprobe: %w /x holds 2 entries", errInputDirRefused), want: "video v1 is no longer available"},
		"an unclassified error":  {input: frameAt("v1", 1, 1, 1), probeErr: errors.New("ffprobe: the input directory /x holds 2 entries"), want: "video v1 could not be looked at just now"},
		"no tool":                {input: frameAt("v1", 1, 1, 1), sheetErr: errors.New("no tool"), want: "video v1 could not be looked at just now"},
		"no frame":               {input: frameAt("v1", 2, 2, 1), sheetErr: fmt.Errorf("%w (%w)", errNoFrame, errUnsupportedMedia), want: "no frame near 0:02.0 in video v1"},
		"a tool failure":         {input: frameAt("v1", 1, 1, 1), sheetErr: toolFailed, want: "video v1 could not be looked at just now"},
		"a probe failure":        {input: frameAt("v1", 1, 1, 1), probeErr: toolFailed, want: "video v1 could not be looked at just now"},
		"a timeout":              {input: frameAt("v1", 1, 1, 1), sheetErr: fmt.Errorf("ffmpeg: %w", context.DeadlineExceeded), want: "video v1 could not be looked at just now"},
		"an invalid sheet":       {input: frameAt("v1", 1, 1, 1), sheetErr: fmt.Errorf("%w: 20 frames", errInvalidSheet), want: "video v1 could not be looked at just now"},
		"no sandbox":             {input: frameAt("v1", 1, 1, 1), probeErr: fmt.Errorf("%w: no Landlock", errNoSandbox), want: "video v1 could not be looked at just now"},
		"the sandbox refused":    {input: frameAt("v1", 1, 1, 1), sheetErr: fmt.Errorf("%w: exit 125", errSandboxRefused), want: "video v1 could not be looked at just now"},
		"the output over bounds": {input: frameAt("v1", 1, 1, 1), sheetErr: fmt.Errorf("ffmpeg: %w", errToolOutputTooLarge), want: "video v1 could not be looked at just now"},
		"invalid input":          {input: frameAt("v1", -1, 1, 1), want: "invalid input: start and end must be seconds, 0 or more"},
		"a DB error":             {input: frameAt("v1", 1, 1, 1), want: "video v1 is no longer available", setUp: closeTheDB},
		"the person's share used": {input: frameAt("v1", 1, 1, 1), setUp: useUpShare,
			want: "frame lookups are not available just now; answer from what you have already seen"},
		"the video's sender's share used": {input: frameAt("v1", 1, 1, 1), setUp: useUpSendersShare, want: "video v1 could not be looked at just now"},
		"its keyframes too far apart": {input: frameAt("v1", 1, 1, 1), setUp: func(t *testing.T, b *Bot, v Video) { withKeyframeGap(t, b, v, 21.0) },
			want: "video v1 cannot be looked at frame by frame; answer from its sheet"},
	} {
		t.Run(name, func(t *testing.T) {
			freshLookupShares(t)
			_ = captureInfo(t)
			logged := captureErrors(t)
			b := lookupBot(t, nil)
			tools := standInLookupTools(t)
			tools.set(c.probeErr, c.sheetErr, nil)
			v, _ := standInVideo(t, b, shopChat, 10)
			inTurn := inTurnReadingAll(t.Context(), t, b) // before a set-up that closes the database
			if c.setUp != nil {
				c.setUp(t, b, v)
			}

			views := resultViews(t, b.runClientTools(inTurn, shopChat, toolCallMessage(t, lookups(c.input)...), b.newLookupBudget()))

			require.Len(t, views, 1)
			assert.Equal(t, c.want, views[0].text())
			assert.Equal(t, !gaveFrames(c.want), views[0].IsError)
			for _, leak := range []string{"bc1", shopChat.String(), fmt.Sprint(customer.ID), v.Path, filepath.Dir(v.Path), "SECRET", "exit", "EIO",
				"entries", "Landlock", "database", "sql", "deadline", "/"} {
				assert.NotContains(t, views[0].text(), leak)
			}
			if c.setUp != nil && name == "a DB error" {
				assert.Contains(t, logged.String(), "the lookup of video v1", "the error is logged, for the operator")
			}
		})
	}
}

// gaveFrames reports whether text is a successful lookup's (lookupFrame,
// lookupFrames): the share's refusal begins with "frame" too.
func gaveFrames(text string) bool {
	return strings.HasPrefix(text, "frame at ") || strings.HasPrefix(text, "frames at ")
}

// expire moves b's clock past v's expiry.
func expire(t *testing.T, b *Bot, v Video) {
	t.Helper()
	b.clock.(*MockClock).Advance(v.ExpiresAt.Sub(b.clock.Now()) + time.Minute)
}

// removeFile removes v's stored file.
func removeFile(t *testing.T, _ *Bot, v Video) {
	t.Helper()
	require.NoError(t, os.Remove(v.Path))
}

// closeTheDB closes b's database.
func closeTheDB(t *testing.T, b *Bot, _ Video) {
	t.Helper()
	sqlDB, err := b.db.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())
}

// R7-10 (C7, C10, C11, C16, C17): a video findVideo still finds is looked at
// only while it is live: its message not deleted (a tombstone), its row not
// cleared (a /clear in memory not yet written; one that covers it as its
// sibling), no deletion of it owed, its row not set aside, its Business
// connection not stopped (Task 7's deviation 5). Each is "no longer
// available", nothing run, and the check deletes nothing: its row and its
// video stay as they were.
func TestViewFrames_TheLiveCheck(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, gone := range map[string]func(t *testing.T, b *Bot, v Video, row Message){
		"its message deleted": func(t *testing.T, b *Bot, v Video, row Message) {
			b.buryMessages(shopChat, []int{v.TelegramMessageID})
		},
		"its row cleared, in memory": func(t *testing.T, b *Bot, v Video, row Message) {
			b.chatMemoriesMu.Lock()
			defer b.chatMemoriesMu.Unlock()
			b.chatMemories[shopChat].clearedThrough = row.ID
		},
		"a clear covers it as its sibling": func(t *testing.T, b *Bot, v Video, row Message) {
			b.chatMemoriesMu.Lock()
			defer b.chatMemoriesMu.Unlock()
			mem := b.chatMemories[shopChat]
			mem.clearedBefore = mem.clearedBefore.with(clearMark{msgID: v.TelegramMessageID + 1})
		},
		"its deletion owed": func(t *testing.T, b *Bot, v Video, row Message) {
			b.owe(shopChat, owedDelete, []uint{row.ID}, owedWrite{})
		},
		"its row set aside": func(t *testing.T, b *Bot, v Video, row Message) {
			require.NoError(t, b.db.Model(&Message{}).Where("id = ?", row.ID).Update("aside", true).Error)
		},
		"its Business connection stopped": func(t *testing.T, b *Bot, v Video, row Message) {
			b.businessConnsMu.Lock()
			defer b.businessConnsMu.Unlock()
			b.businessConns[shopChat.businessConnectionID] = businessConn{userID: customer.ID, enabled: false}
		},
	} {
		t.Run(name, func(t *testing.T) {
			_ = captureInfo(t)
			_ = captureErrors(t)
			b := lookupBot(t, nil)
			tools := standInLookupTools(t)
			b.getOrCreateChatMemory(shopChat)
			v, row := standInVideo(t, b, shopChat, 10)
			text, _, isErr := b.viewFrames(inTurnReadingAll(t.Context(), t, b), shopChat, viewFramesInput{Video: "v1", Start: 1, End: 1, Count: 1}, b.newLookupBudget())
			require.False(t, isErr, "live at first: %s", text)

			gone(t, b, v, row)
			text, _, isErr = b.viewFrames(inTurnReadingAll(t.Context(), t, b), shopChat, viewFramesInput{Video: "v1", Start: 1, End: 1, Count: 1}, b.newLookupBudget())

			assert.True(t, isErr)
			assert.Equal(t, "video v1 is no longer available", text)
			assert.Equal(t, int32(1), tools.renders.Load(), "nothing run")
			var kept []Message
			require.NoError(t, b.db.Unscoped().Where("id = ?", row.ID).Find(&kept).Error)
			require.Len(t, kept, 1)
			assert.False(t, kept[0].DeletedAt.Valid, "the check deletes no row")
			live := liveVideos(t, b, shopChat)
			require.Len(t, live, 1, "nor its video")
			assert.Equal(t, v.ID, live[0].ID)
			assert.Equal(t, v.Path, live[0].Path)
			assert.Equal(t, row.ID, live[0].MessageID)
			_, err := os.Stat(v.Path)
			assert.NoError(t, err, "nor its file")
		})
	}
}

// R7-4, on a 2-CPU sizing: while a video's render and a sticker's render
// each hold their job's slot and a tool slot, a lookup (real tools) runs at
// once, beside them: it takes neither job's slot, and the tool slots hold
// one for it.
func TestViewFrames_OnTwoCPUsALookupRunsBesideTheRenders(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	hostSizedFor(t, 2)
	require.Equal(t, 3, cap(toolSlots))
	b := lookupBot(t, nil)
	realVideo(t, b, privateChat, 10, 5)
	videoJobSlots <- struct{}{} // a video's job
	stickerJobSlots <- struct{}{}
	toolSlots <- struct{}{} // its render's run
	toolSlots <- struct{}{} // the sticker's render's run
	t.Cleanup(func() {
		<-videoJobSlots
		<-stickerJobSlots
		for len(toolSlots) > 0 {
			<-toolSlots
		}
	})

	start := time.Now()
	text, frame, isErr := b.viewFrames(inTurnReadingAll(t.Context(), t, b), privateChat, viewFramesInput{Video: "v1", Start: 0, End: 4, Count: 4}, b.newLookupBudget())

	assert.False(t, isErr, text)
	assert.Equal(t, "frames at 0:00.0–0:03.0, lookups left: 5", text)
	assert.NotNil(t, frame)
	assert.Less(t, time.Since(start), probeTimeout, "it never waited behind the renders")
	assert.Len(t, toolSlots, 2, "the renders still hold their slots")
	assert.Zero(t, len(lookupSlots), "its slot is free")
}

// R7-4, on a 2-CPU sizing: while a lookup renders (holding its slot and a
// tool slot) and a sticker's render holds another, a video sent meanwhile
// is probed and rendered for real at once, and watched: no video's run
// waits for a lookup.
func TestViewFrames_AVideoNeverWaitsBehindALookup(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	hostSizedFor(t, 2)
	b, stub, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	realVideo(t, b, otherChat, 10, 5)
	store := storeRootOf(t, b)
	realSheet := videoSheet
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	t.Cleanup(letGo)
	t.Cleanup(func() { videoSheet = realSheet })
	videoSheet = func(ctx context.Context, path string, p mediaProbe, spec sheetSpec) ([]byte, []float64, error) {
		if strings.HasPrefix(path, store) { // the lookup's render, holding its tool slot as its run would
			toolSlots <- struct{}{}
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
			<-toolSlots
		}
		return realSheet(ctx, path, p, spec)
	}
	done := make(chan string, 1)
	inTurn := inTurnReadingAll(context.Background(), t, b)
	go func() {
		text, _, _ := b.viewFrames(inTurn, otherChat, viewFramesInput{Video: "v1", Start: 1, End: 1, Count: 1}, b.newLookupBudget())
		done <- text
	}()
	await(t, entered, "the lookup's render")
	toolSlots <- struct{}{} // a sticker's render
	t.Cleanup(func() { <-toolSlots })
	files.put("v70", videoClip(t, 5))

	start := time.Now()
	b.handleUpdate(context.Background(), nil, privateVideo(70, "what is it?", models.Video{Duration: 5}))
	waitAllIdle(t, b)

	row := rowOf(t, b, chatKey(ownerChat), 70)
	assert.Len(t, row.ImageLabels, 1, "watched")
	assert.Nil(t, row.MediaNotes, "its probe and render did not fail")
	assert.Less(t, time.Since(start), probeTimeout, "its runs never waited for the lookup")
	assert.Len(t, stub.requestBetas(), 1)
	letGo()
	assert.Equal(t, "frame at 0:01.0, lookups left: 5", await(t, done, "the lookup"))
	requireJobsFree(t, b)
}

// R7-4: one lookup at a time in the process. A second waits for the slot,
// first come, first served, a third behind it; each runs once the one
// before it ended. One whose deadline passes while it waits could not be
// looked at, and nothing of it ran. The pools are free afterwards.
func TestViewFrames_ALookupWaitsItsTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := lookupBot(t, nil)
	_ = captureInfoLocked(t)
	tools := standInLookupTools(t)
	convs := []convKey{chatKey(1), chatKey(2), chatKey(3)}
	for i, k := range convs {
		standInVideo(t, b, k, 10+i)
	}
	var mu sync.Mutex
	var order []float64
	gate := make(chan struct{})
	entered := make(chan struct{}, 3)
	tools.set(nil, nil, func(ctx context.Context, path string, spec sheetSpec) error {
		mu.Lock()
		order = append(order, spec.Start)
		mu.Unlock()
		entered <- struct{}{}
		<-gate
		return nil
	})
	look := func(i int) <-chan string {
		done := make(chan string, 1)
		inTurn := inTurnReadingAll(context.Background(), t, b)
		go func() {
			text, _, _ := b.viewFrames(inTurn, convs[i], viewFramesInput{Video: "v1", Start: float64(i + 1), End: 0, Count: 1},
				b.newLookupBudget())
			done <- text
		}()
		return done
	}

	first := look(0)
	await(t, entered, "the first lookup's render")
	second := look(1)
	time.Sleep(200 * time.Millisecond)
	third := look(2)
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, int32(1), tools.renders.Load(), "the others wait for the slot")
	close(gate)
	assert.Equal(t, "frame at 0:01.0, lookups left: 5", await(t, first, "the first"))
	assert.Equal(t, "frame at 0:02.0, lookups left: 5", await(t, second, "the second"))
	assert.Equal(t, "frame at 0:03.0, lookups left: 5", await(t, third, "the third"))
	assert.Equal(t, []float64{1, 2, 3}, order, "first come, first served")
	requireJobsFree(t, b)

	shortLookupDeadline(t, 300*time.Millisecond)
	hold, holding := make(chan struct{}), make(chan struct{}, 1)
	tools.set(nil, nil, func(ctx context.Context, path string, spec sheetSpec) error {
		holding <- struct{}{}
		<-hold
		return nil
	})
	held := look(0)
	await(t, holding, "the held lookup's render")
	renders := tools.renders.Load()
	assert.Equal(t, "video v1 could not be looked at just now", await(t, look(1), "the lookup whose deadline passed"))
	assert.Equal(t, renders, tools.renders.Load(), "nothing of it ran")
	close(hold)
	await(t, held, "the held lookup")
	requireJobsFree(t, b)
	assert.Zero(t, len(toolSlots))
}

// R7-3, R7-4: a turn cancelled mid-lookup (a Business stand-down, a
// restart: each cancels the turn's context) kills the lookup's ffmpeg (a
// real run, here) and frees its slots; the response's later call never
// runs, and no request follows.
func TestViewFrames_ACancelledTurnKillsItsLookup(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	stub := newAnthropicStub(t, lookupCall(frameAt("v1", 1, 1, 1), frameAt("v1", 2, 2, 1)), answer("never asked"))
	b := lookupBot(t, stub)
	logged := captureInfoLocked(t)
	_ = captureErrors(t)
	tools := standInLookupTools(t)
	standInVideo(t, b, chatKey(42), 10)
	entered := make(chan struct{}, 2)
	ended := make(chan error, 2)
	tools.set(nil, nil, func(ctx context.Context, path string, spec sheetSpec) error {
		entered <- struct{}{}
		err := longToolRun(ctx, nil) // a real ffmpeg holding its tool slot until it is killed
		ended <- err
		return fmt.Errorf("killed: %w", err)
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := askWithin(ctx, t, b, chatKey(42), "look", replySinks{})
		result <- err
	}()
	await(t, entered, "the lookup's render")
	require.Eventually(t, func() bool { return len(toolSlots) == 1 && len(lookupSlots) == 1 }, 10*time.Second, time.Millisecond)

	cancel()

	assert.ErrorIs(t, await(t, ended, "its ffmpeg's end"), context.Canceled, "its ffmpeg was killed")
	assert.ErrorIs(t, await(t, result, "the turn's end"), context.Canceled)
	assert.Equal(t, int32(1), tools.renders.Load(), "the later call never ran")
	assert.Len(t, stub.requestBetas(), 1, "no request follows")
	assert.Eventually(t, func() bool { return len(toolSlots) == 0 && len(lookupSlots) == 0 }, 10*time.Second, time.Millisecond, "its slots are free")
	assert.Len(t, lookupLines(logged.String()), 1, "one lookup ran; the other was never begun")
	requireJobsFree(t, b)
}

// R7-12: the newest tool_result carries the call's moving cache breakpoint,
// the earlier ones none, so a request holds three in all (the system
// prompt's, the history's, the newest result's), never more than the
// API's 4.
func TestGetAnthropicResponse_ToolResultsCarryTheMovingBreakpoint(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, lookupCall(frameAt("v1", 1, 1, 1)), lookupCall(frameAt("v1", 2, 2, 1), frameAt("v1", 3, 3, 1)),
		lookupCall(frameAt("v1", 4, 4, 1)), answer("Seen."))
	b := lookupBot(t, stub)
	b.config.SystemPrompts = map[string]string{"custom_instructions": "be helpful"}
	standInLookupTools(t)
	standInVideo(t, b, chatKey(42), 10)
	messages := []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock("look"))}
	markTrailingCacheBreakpoint(messages)

	reply, err := b.getAnthropicResponse(inTurnReadingAll(t.Context(), t, b), chatKey(42), messages, false, "alice", "Alice", "", false, "en", 0, replySinks{})

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Len(t, stub.requestBetas(), 4)
	assert.Equal(t, 2, cacheBreakpoints(t, stub.body(t, 0)), "the system prompt's and the history's")
	for i := 1; i < 4; i++ {
		assert.Equal(t, 3, cacheBreakpoints(t, stub.body(t, i)), "request %d: one more, the newest result's", i)
		results := toolResultsOf(t, stub, i)
		assert.NotEmpty(t, results[len(results)-1].CacheControl, "request %d: on the newest tool_result", i)
		for _, r := range results[:len(results)-1] {
			assert.Empty(t, r.CacheControl, "request %d: on no earlier one of its message", i)
		}
		req := requestOf(t, stub, i)
		for _, m := range req.Messages[:len(req.Messages)-1] {
			for _, raw := range m.Content {
				if strings.Contains(string(raw), `"tool_result"`) {
					assert.NotContains(t, string(raw), "cache_control", "request %d: on no earlier step's", i)
				}
			}
		}
	}
}

// cacheBreakpoints is how many cache_control breakpoints a request body
// holds, wherever they are.
func cacheBreakpoints(t *testing.T, body []byte) int {
	t.Helper()
	var doc any
	require.NoError(t, json.Unmarshal(body, &doc))
	var count func(v any) int
	count = func(v any) int {
		n := 0
		switch v := v.(type) {
		case map[string]any:
			for k, e := range v {
				if k == "cache_control" {
					n++
				}
				n += count(e)
			}
		case []any:
			for _, e := range v {
				n += count(e)
			}
		}
		return n
	}
	n := count(doc)
	assert.LessOrEqual(t, n, 4, "the API takes 4 at most")
	return n
}

// cacheBreakpointsIn is how many cache_control breakpoints field
// (messages, system or tools) of a request body holds.
func cacheBreakpointsIn(t *testing.T, body []byte, field string) int {
	t.Helper()
	var doc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &doc))
	if doc[field] == nil {
		return 0
	}
	return cacheBreakpoints(t, doc[field])
}

// Preserved thinking: the round trip sends the response that called the
// tool back as it was, its thinking block (a progress note here) and its
// signature unchanged, before its tool call; the note is shown once.
func TestGetAnthropicResponse_ToolRoundTripEchoesThinking(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t,
		evStream(evThinkingBlock(0, "Looking at 0:01."), evToolUseBlock(1, "toolu_1", viewFramesToolName, frameAt("v1", 1, 1, 1)), evMessageEnd("tool_use")),
		answer("A cat."))
	b := streamTestBot(t, stub, true)
	cfg := VideoConfig{}.withDefaults()
	b.video = &cfg
	standInLookupTools(t)
	standInVideo(t, b, chatKey(42), 10)
	rec := &sinkRecorder{}

	reply, err := askAbout(t, b, chatKey(42), "look", rec.sinks(true))

	require.NoError(t, err)
	assert.Equal(t, "A cat.", reply)
	assert.Equal(t, []string{"Looking at 0:01."}, rec.notes)
	req := requestOf(t, stub, 1)
	require.Len(t, req.Messages, 3)
	echoed := req.Messages[1]
	assert.Equal(t, "assistant", echoed.Role)
	require.Len(t, echoed.Content, 2)
	assert.JSONEq(t, `{"type":"thinking","thinking":"Looking at 0:01.","signature":"c2lnbmF0dXJl"}`, string(echoed.Content[0]))
	var call map[string]any
	require.NoError(t, json.Unmarshal(echoed.Content[1], &call))
	assert.Equal(t, "tool_use", call["type"])
	assert.Equal(t, "toolu_1", call["id"])
	assert.Equal(t, map[string]any{"video": "v1", "start": float64(1), "end": float64(1), "count": float64(1)}, call["input"])
}

// R7-8: a sticker turn offers the lookup tool too, so it may look at the
// conversation's videos, and its sheet's label says it has no lookups of
// its own (R7-9).
func TestHandleUpdate_AStickerTurnOffersLookups(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := stickerBot(t)
	standInVideoTools(t)
	files.put("s58", standInClip)

	b.handleUpdate(context.Background(), nil, stickerUpdate(58, len(standInClip)))
	waitAllIdle(t, b)

	assert.Equal(t, []string{"Video sticker (0:05, 6 frames; no lookups)"}, rowOf(t, b, shopChat, 58).ImageLabels)
	require.Len(t, stub.requestBetas(), 1)
	req := requestOf(t, stub, 0)
	require.Len(t, req.Tools, 1)
	assert.Contains(t, string(req.Tools[0]), `"name":"view_frames"`)
}

// R7-14: each lookup logs one "[video] lookup" line, with its ref, times,
// count, outcome and time taken; never the image, its base64, nor an
// error's text, which goes to the error log alone.
func TestViewFrames_LogsNoImageNorErrorText(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	logged, errs := captureInfo(t), captureErrors(t)
	b := lookupBot(t, nil)
	standInLookupTools(t)
	standInVideo(t, b, shopChat, 10)
	budget := b.newLookupBudget()
	inTurn := inTurnReadingAll(t.Context(), t, b)
	text, frame, _ := b.viewFrames(inTurn, shopChat, viewFramesInput{Video: "v1", Start: 1, End: 3, Count: 3}, budget)
	require.NotNil(t, frame, text)
	_, _, _ = b.viewFrames(inTurn, shopChat, viewFramesInput{Video: "../etc", Start: 1, End: 1, Count: 1}, budget)
	closeTheDB(t, b, Video{})
	_, _, _ = b.viewFrames(inTurn, shopChat, viewFramesInput{Video: "v1", Start: 1, End: 1, Count: 1}, budget)

	lines := lookupLines(logged.String())
	require.Len(t, lines, 3)
	assert.Contains(t, lines[0], "ref=v1 start=1 end=3 count=3: ok (")
	assert.Contains(t, lines[1], "ref=(not a ref) start=1 end=1 count=1: invalid (")
	assert.Contains(t, lines[2], "ref=v1 start=1 end=1 count=1: no longer available (")
	encoded := base64.StdEncoding.EncodeToString(frame)
	for _, line := range lines {
		assert.NotContains(t, line, encoded[:16], "no base64")
		assert.NotContains(t, line, "/9j/", "no JPEG in base64")
		assert.NotContains(t, line, "../etc", "no input that is not a ref")
		assert.NotContains(t, line, "database", "no error text")
		assert.NotContains(t, line, "looking up")
	}
	assert.Contains(t, errs.String(), "the lookup of video v1", "the error goes to the error log")
	assert.NotContains(t, errs.String(), "/9j/")
}

// Q23: a lookup's times are to the tenth, m:ss.s, or h:mm:ss.s from an
// hour.
func TestLookupTime(t *testing.T) {
	for s, want := range map[float64]string{0: "0:00.0", 1: "0:01.0", 3.25: "0:03.3", 59.96: "1:00.0", 61.04: "1:01.0", 599.9: "9:59.9",
		3599.94: "59:59.9", 3599.96: "1:00:00.0", 3725.5: "1:02:05.5", -1: "0:00.0"} {
		assert.Equal(t, want, lookupTime(s), "%v s", s)
	}
}

// R7-13, Q21 (the scoped review's F1): a response that ran in a container
// and stopped for a client call goes back through resumePaused, so the
// next request names that container, as a pause_turn's continuation does.
func TestGetAnthropicResponse_AToolStepCarriesItsContainer(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	start := strings.Replace(evMessageStart(), `"content":[]`,
		`"container":{"id":"container_t7","expires_at":"2026-11-17T12:00:00Z","skills":[]},"content":[]`, 1)
	events := append([]string{start}, evToolUseBlock(0, "toolu_c_1", viewFramesToolName, frameAt("v1", 1, 1, 1))...)
	events = append(events, evMessageEnd("tool_use")...)
	stub := newAnthropicStub(t, events, answer("Seen."))
	b := lookupBot(t, stub)
	standInLookupTools(t)
	standInVideo(t, b, chatKey(42), 10)

	reply, err := askAbout(t, b, chatKey(42), "look", replySinks{})

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Len(t, stub.requestBetas(), 2)
	assert.Empty(t, requestContainer(t, stub, 0))
	assert.Equal(t, "container_t7", requestContainer(t, stub, 1), "the tool step's container carries on")
}

// R7-7 (the scoped review's F1): at the step cap every call of the
// response is answered "no more lookups this turn", none run, and the last
// request has tool_choice none. Two calls a step under max_lookups 20, so
// the budget never runs out first: the 8 steps render 16, the 9th
// response's two are both answered, and every request is well formed.
func TestGetAnthropicResponse_TheStepCapAnswersEveryCall(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	streams := make([][]string, 0, maxToolSteps+2)
	for s := range maxToolSteps + 2 {
		streams = append(streams, callsOf(fmt.Sprintf("toolu_s%d", s), viewFramesToolName, frameAt("v1", 1, 1, 1), frameAt("v1", 2, 2, 1)))
	}
	stub := newAnthropicStub(t, streams...)
	b := lookupBot(t, stub)
	b.video.MaxLookups = maxVideoMaxLookups
	_ = captureErrors(t)
	tools := standInLookupTools(t)
	standInVideo(t, b, chatKey(42), 10)

	_, err := askAbout(t, b, chatKey(42), "look", replySinks{})

	require.Error(t, err, "it never answered")
	require.Len(t, stub.requestBetas(), maxToolSteps+2)
	assert.Equal(t, int32(2*maxToolSteps), tools.renders.Load())
	capped := toolResultsOf(t, stub, maxToolSteps+1)
	require.Len(t, capped, 2, "each call of the capped response answered")
	for i, r := range capped {
		assert.Equal(t, fmt.Sprintf("toolu_s%d_%d", maxToolSteps, i+1), r.ToolUseID)
		assert.True(t, r.IsError)
		assert.Equal(t, lookupNoMore, r.text())
	}
	assert.JSONEq(t, `{"type":"none"}`, string(requestOf(t, stub, maxToolSteps+1).ToolChoice))
	for i := range maxToolSteps + 2 {
		checkToolExchange(t, stub.body(t, i))
	}
}

// Task 7's deviation 6 (the scoped review's F1): a response that stops for
// tool use with no client call in it (a server tool's block alone) ends the
// call with what it has: one request, no panic, its text the reply.
func TestGetAnthropicResponse_AToolUseStopWithNoClientCallEndsTheCall(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, evStream(evTextBlock(0, "Searching."), evServerToolBlock(1), evMessageEnd("tool_use")), answer("never asked"))
	b := lookupBot(t, stub)
	_ = captureErrors(t)
	standInLookupTools(t)
	standInVideo(t, b, chatKey(42), 10)

	reply, err := askAbout(t, b, chatKey(42), "look", replySinks{})

	require.NoError(t, err)
	assert.Equal(t, "Searching.", reply)
	assert.Len(t, stub.requestBetas(), 1)
}

// R7-14 (the scoped review's F1): a client tool call is logged by its
// lookup alone, its one "[video] lookup" line, never as an unhandled
// stream block.
func TestGetAnthropicResponse_AClientCallIsLoggedByItsLookupAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, callsOf("toolu_e", viewFramesToolName, frameAt("v1", 1, 1, 1)), answer("Seen."))
	b := lookupBot(t, stub)
	logged := captureInfoLocked(t)
	standInLookupTools(t)
	standInVideo(t, b, chatKey(42), 10)

	reply, err := askAbout(t, b, chatKey(42), "look", replySinks{})

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	assert.NotContains(t, logged.String(), "(unhandled)")
	assert.Len(t, lookupLines(logged.String()), 1)
}

// The scoped review's F1: a self-heal (a file's 404) right after a tool
// step retries with the healed history and the tool exchange once,
// exactly as it went; the lookup does not run again.
func TestGetAnthropicResponse_ASelfHealAfterALookupKeepsTheExchangeOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var mu sync.Mutex
	var bodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.HasSuffix(r.URL.Path, "/v1/messages") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"file_dead","type":"file_deleted"}`)
			return
		}
		mu.Lock()
		n := len(bodies)
		bodies = append(bodies, body)
		mu.Unlock()
		switch n {
		case 0:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sseFrames(callsOf("toolu_d", viewFramesToolName, frameAt("v1", 1, 1, 1))))
		case 1:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"not_found_error","message":"File not found: file_dead"},"request_id":"req_t7"}`)
		default:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sseFrames(answer("Seen.")))
		}
	}))
	t.Cleanup(srv.Close)
	b := lookupBot(t, nil)
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
	_ = captureErrors(t)
	tools := standInLookupTools(t)
	standInVideo(t, b, chatKey(42), 10)
	image := anthropic.BetaContentBlockParamUnion{OfImage: &anthropic.BetaImageBlockParam{
		Source: anthropic.BetaImageBlockParamSourceUnion{OfFile: &anthropic.BetaFileImageSourceParam{FileID: "file_dead"}}}}
	messages := []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(image, anthropic.NewBetaTextBlock("what is at 0:01?"))}
	markTrailingCacheBreakpoint(messages)

	reply, err := b.getAnthropicResponse(inTurnReadingAll(t.Context(), t, b), chatKey(42), messages, false, "alice", "Alice", "", false, "en", 0, replySinks{})

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, bodies, 3)
	assert.Equal(t, int32(1), tools.renders.Load(), "the lookup is not run again")
	retry := string(bodies[2])
	assert.NotContains(t, retry, "file_dead")
	assert.Contains(t, retry, imageGoneText)
	assert.Equal(t, 1, strings.Count(retry, `"tool_use_id":"toolu_d_1"`))
	assert.Equal(t, 1, strings.Count(retry, `"id":"toolu_d_1"`))
	failed := string(bodies[1])
	require.Contains(t, failed, `"id":"toolu_d_1"`)
	require.Contains(t, retry, `"id":"toolu_d_1"`)
	exchange := func(s string) string { return s[strings.Index(s, `"id":"toolu_d_1"`):] }
	assert.Equal(t, exchange(failed), exchange(retry), "the exchange goes again exactly as it went")
	checkToolExchange(t, bodies[1])
	checkToolExchange(t, bodies[2])
}

// sheetRun is a render a job asked for: the probe and the spec it handed
// the render (videoSheet).
type sheetRun struct {
	probe mediaProbe
	spec  sheetSpec
}

// recordSheets records every render asked of the stand-in render
// installed before it, which it then runs.
func recordSheets(t *testing.T) func() []sheetRun {
	t.Helper()
	var mu sync.Mutex
	var runs []sheetRun
	inner := videoSheet
	t.Cleanup(func() { videoSheet = inner })
	videoSheet = func(ctx context.Context, path string, probe mediaProbe, spec sheetSpec) ([]byte, []float64, error) {
		mu.Lock()
		runs = append(runs, sheetRun{probe, spec})
		mu.Unlock()
		return inner(ctx, path, probe, spec)
	}
	return func() []sheetRun {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(runs)
	}
}

// B1 (the user's decision of 2026-12-01): a lookup's render decodes with
// one thread (lookupThreads: -threads 1, the input option), so on 2 CPUs a
// video's render beside it keeps a core; a video job's render and a video
// sticker's keep toolThreads (2). Each argv is the one renderSheet runs for
// the spec the job handed it (planSheet, renderArgs).
func TestViewFrames_ALookupDecodesWithOneThread(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	inputThreads := func(t *testing.T, r sheetRun) string {
		t.Helper()
		plan, err := planSheet(r.probe, r.spec)
		require.NoError(t, err)
		args := renderArgs(filepath.Join(t.TempDir(), "media"), plan, "", 40)
		input := args[:slices.Index(args, "-i")]
		i := slices.Index(input, "-threads")
		require.GreaterOrEqual(t, i, 0, "an input -threads")
		assert.NotContains(t, input[i+1:], "-threads", "one input -threads")
		assert.Equal(t, []string{"-threads", "1"}, args[slices.Index(args, "-frames:v")+2:slices.Index(args, "-frames:v")+4], "the encoder's, as ever")
		return input[i+1]
	}
	t.Run("a lookup", func(t *testing.T) {
		b := lookupBot(t, nil)
		_ = captureInfo(t)
		standInLookupTools(t)
		runs := recordSheets(t)
		standInVideo(t, b, privateChat, 10)
		for _, in := range []viewFramesInput{{Video: "v1", Start: 1, End: 1, Count: 1}, {Video: "v1", Start: 0, End: 4, Count: 4}} {
			text, _, isErr := b.viewFrames(inTurnReadingAll(t.Context(), t, b), privateChat, in, b.newLookupBudget())
			require.False(t, isErr, text)
		}
		got := runs()
		require.Len(t, got, 2)
		for _, r := range got {
			assert.Equal(t, lookupThreads, r.spec.Threads)
			assert.Equal(t, "1", inputThreads(t, r))
		}
	})
	t.Run("a video job", func(t *testing.T) {
		b, _, _, files := videoTurnBot(t)
		_ = captureInfo(t)
		standInVideoTools(t)
		runs := recordSheets(t)
		files.put("v70", standInClip)
		b.handleUpdate(context.Background(), nil, privateVideo(70, "what is it?", models.Video{Duration: 5}))
		waitAllIdle(t, b)
		got := runs()
		require.Len(t, got, 1)
		assert.Zero(t, got[0].spec.Threads)
		assert.Equal(t, "2", inputThreads(t, got[0]))
	})
	t.Run("a video sticker", func(t *testing.T) {
		b, _, _, files := stickerBot(t)
		_ = captureInfo(t)
		standInVideoTools(t)
		runs := recordSheets(t)
		files.put("s58", standInClip)
		b.handleUpdate(context.Background(), nil, stickerUpdate(58, len(standInClip)))
		waitAllIdle(t, b)
		got := runs()
		require.Len(t, got, 1)
		assert.Zero(t, got[0].spec.Threads)
		assert.Equal(t, "2", inputThreads(t, got[0]))
	})
	// sr1B1 (scoped r1 F1): an input with alpha, whose decoder the plan
	// names (-c:v libvpx-vp9, alphaDecoders), decodes with the spec's one
	// thread too, -threads 1 right before it. This pins the plan alone
	// (planSheetFor with a memory cap, as on Linux, where alone libvpx runs:
	// HC2-18a; renderArgs), not a lookup: no lookup's probe has alpha in
	// production, as only a sticker's sets HasAlpha (probeMedia).
	t.Run("an alpha input, the plan alone", func(t *testing.T) {
		alpha := mediaProbe{Format: "matroska,webm", Codec: "vp9", Duration: 3, Width: 512, Height: 512, HasAlpha: true}
		for _, spec := range []sheetSpec{{Start: 1, End: 1, Frames: 1}, {Start: 0, End: 2, Frames: 4}} {
			spec.MaxEdge, spec.Threads = maxImageEdge, lookupThreads
			plan, err := planSheetFor(alpha, spec, true)
			require.NoError(t, err)
			args := renderArgs(filepath.Join(t.TempDir(), "media"), plan, "", 40)
			i := slices.Index(args, "-threads")
			require.GreaterOrEqual(t, i, 0, "an input -threads")
			require.Less(t, i+3, len(args))
			assert.Equal(t, []string{"-threads", "1", "-c:v", "libvpx-vp9"}, args[i:i+4], "frames: %d", spec.Frames)
			assert.Equal(t, "1", inputThreads(t, sheetRun{probe: alpha, spec: spec}))
		}
	})
}

// B2, B3: a sheet too wide or too dense is refused before the lookup takes
// its slot. With another lookup holding the slot, each is "invalid input"
// at once, never waiting for the slot, and nothing is probed or rendered.
func TestViewFrames_ARefusedSheetNeverWaitsForTheSlot(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := lookupBot(t, nil)
	_ = captureInfo(t)
	tools := standInLookupTools(t)
	long, _ := standInVideo(t, b, privateChat, 10)
	require.NoError(t, b.db.Model(&Video{}).Where("id = ?", long.ID).Update("duration", 120).Error)
	tools.durations[long.Path] = 120
	shortLookupDeadline(t, 3*time.Second)
	lookupSlots <- struct{}{} // another lookup holds it
	t.Cleanup(func() { <-lookupSlots })

	for _, c := range []struct {
		in   viewFramesInput
		want string
	}{
		{viewFramesInput{Video: "v1", Start: 0, End: 61, Count: 2}, "invalid input: start and end at most 60 s apart when count is above 1"},
		{viewFramesInput{Video: "v1", Start: 1, End: 1.01, Count: 12}, "invalid input: count must be at most 1000 frames a second of the range"},
	} {
		began := time.Now()
		text, frame, isErr := b.viewFrames(inTurnReadingAll(t.Context(), t, b), privateChat, c.in, b.newLookupBudget())
		assert.True(t, isErr)
		assert.Nil(t, frame)
		assert.Equal(t, c.want, text)
		assert.Less(t, time.Since(began), time.Second, "it never waited for the slot")
	}
	assert.Zero(t, tools.probes.Load()+tools.renders.Load(), "nothing probed or rendered")
}

// HC2-8 (the user's "Both", which replaced K, the decision of 2026-12-01):
// a step that uses the budget up leaves the tools on. With max_lookups 2
// and one call a step, request 3 keeps tool_choice as it was and the
// newest result's breakpoint, so it reads the cache: a model that answers
// then makes no tools-off request at all. One that asks for a lookup more
// is refused ("lookup budget used up"), and the request after that step,
// the 4th, has tool_choice none, its tools kept, and no cache breakpoint
// on its messages, the system prompt's kept; its answer is the reply, and
// a response that asks for tools all the same ends the call with what it
// has: no 5th request.
func TestGetAnthropicResponse_ToolsStayOnTillALookupPastTheBudget(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	refused := fmt.Sprintf(lookupBudgetUsed, 2)
	for name, c := range map[string]struct {
		more     [][]string
		reply    string
		requests int
	}{
		"it answers":                   {[][]string{answer("From what I saw: a cat.")}, "From what I saw: a cat.", 3},
		"it calls again, then answers": {[][]string{callsOf("toolu_c", viewFramesToolName, frameAt("v1", 3, 3, 1)), answer("From what I saw: a cat.")}, "From what I saw: a cat.", 4},
		"it calls again twice":         {[][]string{callsOf("toolu_c", viewFramesToolName, frameAt("v1", 3, 3, 1)), callsOf("toolu_d", viewFramesToolName, frameAt("v1", 4, 4, 1))}, "", 4},
	} {
		t.Run(name, func(t *testing.T) {
			streams := append([][]string{callsOf("toolu_a", viewFramesToolName, frameAt("v1", 1, 1, 1)),
				callsOf("toolu_b", viewFramesToolName, frameAt("v1", 2, 2, 1))}, c.more...)
			stub := newAnthropicStub(t, append(streams, answer("never asked"))...)
			b := lookupBot(t, stub)
			b.config.SystemPrompts = map[string]string{"custom_instructions": "be helpful"}
			b.video.MaxLookups = 2
			_ = captureErrors(t)
			tools := standInLookupTools(t)
			standInVideo(t, b, chatKey(42), 10)

			reply, err := askAbout(t, b, chatKey(42), "look", replySinks{})

			if c.reply == "" {
				assert.EqualError(t, err, emptyStreamError("tool_use", "", 0, defaultMaxTokens).Error(), "nothing written: the usual empty reply")
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, c.reply, reply)
			require.Len(t, stub.requestBetas(), c.requests, "no request more")
			for i := range 3 {
				assert.Empty(t, requestOf(t, stub, i).ToolChoice, "request %d: the tools on", i)
			}
			usedUp := toolResultsOf(t, stub, 2)
			require.Len(t, usedUp, 1)
			assert.Equal(t, "frame at 0:02.0, lookups left: 0", usedUp[0].text(), "the budget used up, the tools on all the same")
			assert.Equal(t, 1, cacheBreakpointsIn(t, stub.body(t, 2), "messages"), "it reads the cache: the newest result's breakpoint")
			assert.Equal(t, int32(2), tools.renders.Load(), "no lookup past the budget run")
			if c.requests == 3 {
				return
			}
			last := requestOf(t, stub, 3)
			assert.JSONEq(t, `{"type":"none"}`, string(last.ToolChoice), "a lookup refused: tools off")
			assert.Equal(t, requestOf(t, stub, 0).Tools, last.Tools, "the tools kept")
			results := toolResultsOf(t, stub, 3)
			require.Len(t, results, 1)
			assert.True(t, results[0].IsError)
			assert.Equal(t, refused, results[0].text())
			assert.Zero(t, cacheBreakpointsIn(t, stub.body(t, 3), "messages"), "no breakpoint on its messages")
			assert.Equal(t, 1, cacheBreakpointsIn(t, stub.body(t, 3), "system"), "the system prompt's kept")
			checkToolExchange(t, stub.body(t, 3))
		})
	}
}

// R2-1 (blind hc2b2a #1; its probe P4, adopted): the requests a call makes
// with the tools on once its budget is used up (max_lookups 1, used by the
// first step). Paused responses keep them on, five continuations of them,
// and so does the request after those, whose lookup more is refused and
// turns them off: the next request, the call's last, answers. A call of a
// tool the bot does not have, once the budget is used up, is a client call
// past it, refused for good as that lookup is: the request after it has
// tool_choice none and no cache breakpoint on its messages, and is the
// call's last, a response that asks for tools then ending the call with
// what it has. Before R2-1, every round up to the step cap had the tools
// on.
func TestGetAnthropicResponse_ToolsOnRequestsAfterTheBudgetIsUsedUp(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("paused responses, then a lookup more", func(t *testing.T) {
		streams := [][]string{callsOf("toolu_a", viewFramesToolName, frameAt("v1", 1, 1, 1))}
		for range maxPauseTurnContinuations {
			streams = append(streams, pausedStep(""))
		}
		stub := newAnthropicStub(t, append(streams, callsOf("toolu_z", viewFramesToolName, frameAt("v1", 2, 2, 1)), answer("Seen."), answer("never asked"))...)
		b := lookupBot(t, stub)
		b.video.MaxLookups = 1
		_ = captureErrors(t)
		tools := standInLookupTools(t)
		standInVideo(t, b, chatKey(42), 10)

		reply, _, err := askWithHistory(t, b, chatKey(42), "look")

		require.NoError(t, err)
		assert.Equal(t, "Seen.", reply)
		last := 2 + maxPauseTurnContinuations
		require.Len(t, stub.requestBetas(), last+1)
		for i := 1; i < last; i++ {
			assert.Empty(t, requestOf(t, stub, i).ToolChoice, "request %d: the tools on", i)
		}
		results := toolResultsOf(t, stub, last)
		require.Len(t, results, 1)
		assert.Equal(t, fmt.Sprintf(lookupBudgetUsed, 1), results[0].text())
		assert.JSONEq(t, `{"type":"none"}`, string(requestOf(t, stub, last).ToolChoice), "the lookup more refused: the tools off")
		assert.Equal(t, int32(1), tools.renders.Load(), "no lookup past the budget ran")
	})
	t.Run("a tool the bot does not have", func(t *testing.T) {
		streams := [][]string{callsOf("toolu_a", viewFramesToolName, frameAt("v1", 1, 1, 1))}
		for i := range maxToolSteps + 2 {
			streams = append(streams, callsOf(fmt.Sprintf("toolu_u%d", i), "other_tool", `{}`))
		}
		stub := newAnthropicStub(t, streams...)
		b := lookupBot(t, stub)
		b.video.MaxLookups = 1
		_ = captureErrors(t)
		tools := standInLookupTools(t)
		standInVideo(t, b, chatKey(42), 10)

		reply, _, err := askWithHistory(t, b, chatKey(42), "look")

		assert.EqualError(t, err, emptyStreamError("tool_use", "", 0, defaultMaxTokens).Error(), "nothing written: the usual empty reply")
		assert.Empty(t, reply)
		require.Len(t, stub.requestBetas(), 3, "the request after the unknown tool's step is the last")
		assert.Empty(t, requestOf(t, stub, 1).ToolChoice, "the budget used up: the tools on")
		assert.Equal(t, 2, cacheBreakpointsIn(t, stub.body(t, 1), "messages"), "it reads the cache: the history's breakpoint and the newest result's")
		results := toolResultsOf(t, stub, 2)
		require.Len(t, results, 1)
		assert.True(t, results[0].IsError)
		assert.Equal(t, "unknown tool other_tool", results[0].text(), "the text as it was")
		last := requestOf(t, stub, 2)
		assert.JSONEq(t, `{"type":"none"}`, string(last.ToolChoice), "a client call past the budget: the tools off")
		assert.Equal(t, requestOf(t, stub, 0).Tools, last.Tools, "the tools kept")
		assert.Zero(t, cacheBreakpointsIn(t, stub.body(t, 2), "messages"), "no breakpoint on its messages")
		checkToolExchange(t, stub.body(t, 2))
		assert.Equal(t, int32(1), tools.renders.Load())
	})
}

// R2-1: a call of a tool the bot does not have turns the tools off only
// once the budget is used up, as a lookup past it does; one made before
// leaves them on, as before batch B2a, and uses one of the budget, as a
// lookup does (I-27). Within one response, the calls run in order: an
// unknown tool's call ahead of the lookup that uses the budget up finds a
// lookup left, and takes it (with max_lookups 1, the lookup after it is
// refused), one after it finds none. A budget of none (max 0; a bot's
// config allows 1 at least, and a bot with video off, whose budget is 0,
// offers no client tool) finds none from the first call: the tools go off
// after it, as they did before batch B2a.
func TestGetAnthropicResponse_AnUnknownToolTurnsToolsOffOnlyPastTheBudget(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	unknown := [2]string{"other_tool", `{}`}
	look := func(at float64) [2]string { return [2]string{viewFramesToolName, frameAt("v1", at, at, 1)} }
	step := func(prefix string, calls ...[2]string) []string {
		parts := make([][]string, 0, len(calls)+1)
		for i, c := range calls {
			parts = append(parts, evToolUseBlock(i, fmt.Sprintf("%s_%d", prefix, i+1), c[0], c[1]))
		}
		return evStream(append(parts, evMessageEnd("tool_use"))...)
	}
	for name, c := range map[string]struct {
		max     int
		steps   [][]string
		off     []bool // per request after the first: tool_choice none
		renders int32
	}{
		"before any lookup":                  {2, [][]string{step("toolu_a", unknown), step("toolu_b", look(1))}, []bool{false, false}, 1},
		"between two lookups":                {3, [][]string{step("toolu_a", look(1)), step("toolu_b", unknown), step("toolu_c", look(2))}, []bool{false, false, false}, 2},
		"ahead of the last lookup, one step": {2, [][]string{step("toolu_a", unknown, look(1))}, []bool{false}, 1},
		"ahead of the only lookup, one step": {1, [][]string{step("toolu_a", unknown, look(1))}, []bool{true}, 0},
		"after the last lookup, one step":    {1, [][]string{step("toolu_a", look(1), unknown)}, []bool{true}, 1},
		"with a budget of none":              {0, [][]string{step("toolu_a", unknown)}, []bool{true}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			stub := newAnthropicStub(t, append(c.steps, answer("Seen."), answer("never asked"))...)
			b := lookupBot(t, stub)
			b.video.MaxLookups = c.max
			_ = captureErrors(t)
			tools := standInLookupTools(t)
			standInVideo(t, b, chatKey(42), 10)

			reply, _, err := askWithHistory(t, b, chatKey(42), "look")

			require.NoError(t, err)
			assert.Equal(t, "Seen.", reply)
			require.Len(t, stub.requestBetas(), len(c.steps)+1)
			for i, off := range c.off {
				if off {
					assert.JSONEq(t, `{"type":"none"}`, string(requestOf(t, stub, i+1).ToolChoice), "request %d: the tools off", i+1)
				} else {
					assert.Empty(t, requestOf(t, stub, i+1).ToolChoice, "request %d: the tools on", i+1)
				}
			}
			for i := range c.steps {
				for _, r := range toolResultsOf(t, stub, i+1) {
					if strings.Contains(r.text(), "other_tool") {
						assert.True(t, r.IsError)
						assert.Equal(t, "unknown tool other_tool", r.text())
					}
				}
			}
			assert.Equal(t, c.renders, tools.renders.Load(), "the lookups the budget left ran")
		})
	}
}

// R2-3 (scoped hc2b2a, finding 1: its probe ARefusalForAnotherReason
// LeavesTheToolsOn, adopted and widened; HC2-7 gave it its name): every
// outcome of a lookup but the budget's leaves the tools on, a refusal for
// another reason among them.
// One lookup, one step: the request after it keeps tool_choice as it was,
// whatever the lookup came to: a bad argument (check's, or sheet's for the
// video's length), a ref of no video, a video expired, a database error,
// a video out of the turn's scope, its message deleted before the render
// (the first live check) or during it (the second), no frame at that
// time, a render that failed, its file gone at the render, an image over
// its byte cap at both qualities, a video whose keyframes lie too far
// apart (HC2-9), a lookup refused for its asker's share of the lookup
// slot or for its video's sender's (HC2-7; batch B2b round 2, R2-2 and
// R2-1), and a success with lookups left, of one frame or of a sheet. Only the budget's refusal, a lookup past
// it, turns them off. The changes the rows make come as the call's first
// request does (hooks[0]).
func TestGetAnthropicResponse_WhichLookupOutcomesTurnTheToolsOff(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	toolFailed := fmt.Errorf("%w: %w", errToolFailed, &toolError{tool: "ffmpeg", err: errors.New("exit status 1")})
	bury := func(b *Bot, v Video) { b.buryMessages(shopChat, []int{v.TelegramMessageID}) }
	for name, c := range map[string]struct {
		input              string
		probeErr, sheetErr error
		atFirst            func(t *testing.T, b *Bot, v Video) // as request 0 comes
		inRender           func(b *Bot, v Video)
		readsNothing       bool // the turn read none of the video's rows
		noLookups          bool // max_lookups 0
		want               string
		outcome            string // when set: the outcome the lookup's log line names
		off                bool
	}{
		"a bad argument":                  {input: frameAt("v1", -1, 1, 1), want: fmt.Sprintf(lookupInvalid, invalidTimes)},
		"a bad span for the video":        {input: frameAt("v1", 1, 1, 3), want: fmt.Sprintf(lookupInvalid, invalidSpan)},
		"a ref of no video":               {input: frameAt("v9", 1, 1, 1), want: fmt.Sprintf(lookupNotFound, "v9")},
		"a video expired":                 {input: frameAt("v1", 1, 1, 1), atFirst: expire, want: fmt.Sprintf(lookupGone, "v1")},
		"a database error":                {input: frameAt("v1", 1, 1, 1), atFirst: closeTheDB, want: fmt.Sprintf(lookupGone, "v1")},
		"a video out of the turn's scope": {input: frameAt("v1", 1, 1, 1), readsNothing: true, want: fmt.Sprintf(lookupNotRecent, "v1")},
		"its message deleted before":      {input: frameAt("v1", 1, 1, 1), atFirst: func(_ *testing.T, b *Bot, v Video) { bury(b, v) }, want: fmt.Sprintf(lookupGone, "v1")},
		"its message deleted during":      {input: frameAt("v1", 1, 1, 1), inRender: bury, want: fmt.Sprintf(lookupGone, "v1")},
		"no frame at that time":           {input: frameAt("v1", 1, 1, 1), sheetErr: fmt.Errorf("%w (%w)", errNoFrame, errUnsupportedMedia), want: fmt.Sprintf(lookupNoFrame, "0:01.0", "v1")},
		"a render that failed":            {input: frameAt("v1", 1, 1, 1), sheetErr: toolFailed, want: fmt.Sprintf(lookupCouldNot, "v1"), outcome: outcomeCouldNot},
		"its file gone at the render":     {input: frameAt("v1", 1, 1, 1), probeErr: fmt.Errorf("ffprobe: %w", fs.ErrNotExist), want: fmt.Sprintf(lookupGone, "v1")},
		"its image over the cap twice":    {input: frameAt("v1", 1, 1, 1), sheetErr: fmt.Errorf("ffmpeg: %w", errToolOutputTooLarge), want: fmt.Sprintf(lookupCouldNot, "v1")},
		"its keyframes too far apart":     {input: frameAt("v1", 1, 1, 1), atFirst: func(t *testing.T, b *Bot, v Video) { withKeyframeGap(t, b, v, 20.5) }, want: fmt.Sprintf(lookupNoSeeking, "v1")},
		"a success, lookups left":         {input: frameAt("v1", 1, 1, 1), want: "frame at 0:01.0, lookups left: 5"},
		"a sheet's success, lookups left": {input: frameAt("v1", 0, 4, 3), want: "frames at 0:00.0–0:02.7, lookups left: 5"},
		"past the budget":                 {input: frameAt("v1", 1, 1, 1), noLookups: true, want: fmt.Sprintf(lookupBudgetUsed, 0), off: true},
		"its person's share used up":      {input: frameAt("v1", 1, 1, 1), atFirst: useUpShare, want: lookupShareUsed, outcome: outcomeShare},
		"its video's sender's share used": {input: frameAt("v1", 1, 1, 1), atFirst: useUpSendersShare, want: fmt.Sprintf(lookupCouldNot, "v1"), outcome: outcomeSenderShare},
	} {
		t.Run(name, func(t *testing.T) {
			freshLookupShares(t)
			var b *Bot
			var v Video
			api := &thinkingAPI{streams: [][]string{callsOf("toolu_a", viewFramesToolName, c.input), answer("Seen."), answer("never asked")}}
			if c.atFirst != nil {
				api.hooks = map[int]func(){0: func() { c.atFirst(t, b, v) }}
			}
			b = lookupBot(t, nil)
			b.anthropicClient = api.client(t)
			if c.noLookups {
				b.video.MaxLookups = 0
			}
			logged := captureInfoLocked(t)
			_ = captureErrors(t)
			tools := standInLookupTools(t)
			b.getOrCreateChatMemory(shopChat)
			v, _ = standInVideo(t, b, shopChat, 10)
			var inRender func(context.Context, string, sheetSpec) error
			if c.inRender != nil {
				inRender = func(context.Context, string, sheetSpec) error { c.inRender(b, v); return nil }
			}
			tools.set(c.probeErr, c.sheetErr, inRender)
			ctx := inTurnReadingAll(t.Context(), t, b)
			if c.readsNothing {
				ctx = context.WithValue(t.Context(), turnKey{}, &chatTurn{lookupScope: lookupScopeOf(nil)})
			}
			messages := []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock("look"))}
			markTrailingCacheBreakpoint(messages)

			reply, err := b.getAnthropicResponse(ctx, shopChat, messages, false, "alice", "Alice", "", false, "en", 0, replySinks{})

			require.NoError(t, err)
			assert.Equal(t, "Seen.", reply)
			require.Equal(t, 2, api.count(), "the step, and the request after it")
			result, _ := api.result(t, 1, "toolu_a_1")
			assert.Equal(t, c.want, result.text())
			assert.Equal(t, !gaveFrames(c.want), result.IsError)
			if c.outcome != "" {
				assert.Contains(t, logged.String(), ": "+c.outcome+" (", "the log names the outcome")
			}
			var req requestView
			require.NoError(t, json.Unmarshal(api.body(t, 1), &req))
			if c.off {
				assert.JSONEq(t, `{"type":"none"}`, string(req.ToolChoice), "a lookup that came to %q: the tools off", c.want)
			} else {
				assert.Empty(t, req.ToolChoice, "a lookup that came to %q: the tools on", c.want)
			}
		})
	}
}

// HC2-8: a tools-off request in a call whose responses thought replays
// their thinking blocks as they were. With max_lookups 1, step 2's lookup
// is refused and request 3 has the tools off: its messages, cache_control
// aside, are request 2's and step 2's exchange after them; none holds a
// breakpoint, and the thinking check (the stand-in's) takes it, both
// thinking blocks in it. The caller's history keeps its breakpoint.
func TestGetAnthropicResponse_AToolsOffRequestDropsItsMessagesBreakpointsAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	api := &thinkingAPI{streams: [][]string{
		thinkingStep("look at v1", "toolu_a_1", frameAt("v1", 1, 1, 1)),
		thinkingStep("again, at 2 s", "toolu_b_1", frameAt("v1", 2, 2, 1)),
		answer("Seen."),
	}}
	b := lookupBot(t, nil)
	b.anthropicClient = api.client(t)
	b.config.SystemPrompts = map[string]string{"custom_instructions": "be helpful"}
	b.video.MaxLookups = 1
	_ = captureErrors(t)
	tools := standInLookupTools(t)
	standInVideo(t, b, chatKey(42), 10)
	history := []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock("look"))}
	markTrailingCacheBreakpoint(history)
	ctx, cancel := context.WithTimeout(inTurnReadingAll(t.Context(), t, b), 60*time.Second)
	defer cancel()

	reply, err := b.getAnthropicResponse(ctx, chatKey(42), history, false, "alice", "Alice", "", false, "en", 0, replySinks{})

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 3, api.count())
	assert.Empty(t, api.refusals(), "the thinking check takes every request")
	var off requestView
	require.NoError(t, json.Unmarshal(api.body(t, 2), &off))
	assert.JSONEq(t, `{"type":"none"}`, string(off.ToolChoice), "step 2's lookup refused: tools off")
	result, _ := api.result(t, 2, "toolu_b_1")
	assert.Equal(t, fmt.Sprintf(lookupBudgetUsed, 1), result.text())
	before, ok := carriedMessages(t, api.body(t, 1))
	require.True(t, ok)
	after, ok := carriedMessages(t, api.body(t, 2))
	require.True(t, ok)
	require.Len(t, after, len(before)+2, "step 2's response and its results")
	assert.Equal(t, canonical(t, before), canonical(t, after[:len(before)]), "the messages before, as they were")
	assert.Equal(t, 2, strings.Count(string(api.body(t, 2)), `"type":"thinking"`), "both thinking blocks replayed")
	assert.Equal(t, 2, cacheBreakpointsIn(t, api.body(t, 1), "messages"), "request 2: the history's and the newest result's")
	assert.Zero(t, cacheBreakpointsIn(t, api.body(t, 2), "messages"), "request 3: none on its messages")
	assert.Equal(t, 1, cacheBreakpointsIn(t, api.body(t, 2), "system"), "the system prompt's kept")
	assert.False(t, param.IsOmitted(history[0].OfUser.Content[0].OfText.CacheControl), "the caller's history keeps its breakpoint")
	assert.Equal(t, int32(1), tools.renders.Load())
}

// HC2-8: withoutBreakpoints takes the breakpoint off each kind of block
// the bot puts one on (a text, an image, a tool_result), in a user or an
// assistant message, on a copy: the messages it was given keep theirs,
// and every other field of a block is kept.
func TestWithoutBreakpoints_TakesEveryBreakpointOffACopy(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	cached := anthropic.NewBetaCacheControlEphemeralParam()
	text := anthropic.NewBetaTextBlock("look")
	text.OfText.CacheControl = cached
	image := anthropic.NewBetaImageBlock(anthropic.BetaFileImageSourceParam{FileID: "file_1"})
	image.OfImage.CacheControl = cached
	result := anthropic.BetaContentBlockParamUnion{OfToolResult: &anthropic.BetaToolResultBlockParam{ToolUseID: "toolu_1",
		IsError: anthropic.Bool(true), CacheControl: cached}}
	said := anthropic.NewBetaTextBlock("I looked.")
	said.OfText.CacheControl = cached
	plain := anthropic.NewBetaTextBlock("and?")
	messages := []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(text, image),
		{OfAssistant: &anthropic.BetaAssistantMessageParam{Content: []anthropic.BetaContentBlockParamUnion{said}}},
		anthropic.NewBetaUserMessage(result, plain)}
	before, err := json.Marshal(messages)
	require.NoError(t, err)

	out := withoutBreakpoints(messages)

	raw, err := json.Marshal(out)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "cache_control")
	after, err := json.Marshal(messages)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "the messages it was given keep their breakpoints")
	assert.Equal(t, 4, strings.Count(string(after), "cache_control"))
	assert.Equal(t, canonical(t, uncached(t, before)), canonical(t, uncached(t, raw)), "every other field kept")
	assert.Same(t, plain.OfText, out[2].OfUser.Content[1].OfText, "a block with no breakpoint is not copied")
}

// sr1K (scoped r1 F1): a pause_turn after the tools went off keeps them
// off. With max_lookups 1 and two calls in step 1, the second refused
// for good, past the budget (HC2-8: of the refusals, only those for good
// turn them off: this one, and an unknown tool's once the budget is used
// up), request 2 has
// tool_choice none; its response pauses (a server tool's turn), and the
// continuation, request 3, has tool_choice none too, and no cache
// breakpoint on its messages either: its answer is the reply, and a
// response that asks for tools all the same ends the call: no 4th
// request.
func TestGetAnthropicResponse_APauseAfterToolsOffKeepsThemOff(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, c := range map[string]struct {
		third []string
		reply string
	}{
		"it answers":     {answer("From what I saw: a cat."), "From what I saw: a cat."},
		"it calls again": {callsOf("toolu_c", viewFramesToolName, frameAt("v1", 3, 3, 1)), ""},
	} {
		t.Run(name, func(t *testing.T) {
			paused := evStream(evServerToolBlock(0), evMessageEnd("pause_turn"))
			stub := newAnthropicStub(t, callsOf("toolu_a", viewFramesToolName, frameAt("v1", 1, 1, 1), frameAt("v1", 2, 2, 1)), paused, c.third, answer("never asked"))
			b := lookupBot(t, stub)
			b.video.MaxLookups = 1
			_ = captureErrors(t)
			tools := standInLookupTools(t)
			standInVideo(t, b, chatKey(42), 10)

			reply, err := askAbout(t, b, chatKey(42), "look", replySinks{})

			if c.reply == "" {
				assert.Error(t, err, "nothing written")
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, c.reply, reply)
			require.Len(t, stub.requestBetas(), 3, "no 4th request")
			assert.Empty(t, requestOf(t, stub, 0).ToolChoice)
			assert.JSONEq(t, `{"type":"none"}`, string(requestOf(t, stub, 1).ToolChoice), "a lookup refused: tools off")
			last := requestOf(t, stub, 2)
			assert.JSONEq(t, `{"type":"none"}`, string(last.ToolChoice), "the pause's continuation: tools still off")
			assert.Equal(t, requestOf(t, stub, 0).Tools, last.Tools, "the tools kept")
			for i := 1; i <= 2; i++ {
				assert.Zero(t, cacheBreakpointsIn(t, stub.body(t, i), "messages"), "request %d: none on its messages", i+1)
			}
			assert.Equal(t, int32(1), tools.renders.Load())
		})
	}
}

// K: a budget used up within one response (its call past the budget
// answered "lookup budget used up") turns the tools off for the next
// request just the same; a response that asks for tools then ends the call.
func TestGetAnthropicResponse_ABudgetUsedUpInOneResponseTurnsToolsOff(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, callsOf("toolu_a", viewFramesToolName, frameAt("v1", 0, 0, 1), frameAt("v1", 2, 2, 1), frameAt("v1", 4, 4, 1)),
		callsOf("toolu_b", viewFramesToolName, frameAt("v1", 1, 1, 1)), answer("never asked"))
	b := lookupBot(t, stub)
	b.video.MaxLookups = 2
	_ = captureErrors(t)
	tools := standInLookupTools(t)
	standInVideo(t, b, chatKey(42), 10)

	reply, err := askAbout(t, b, chatKey(42), "look", replySinks{})

	assert.Empty(t, reply)
	assert.EqualError(t, err, emptyStreamError("tool_use", "", 0, defaultMaxTokens).Error())
	require.Len(t, stub.requestBetas(), 2, "the response that asked for tools with tools off ends the call")
	assert.JSONEq(t, `{"type":"none"}`, string(requestOf(t, stub, 1).ToolChoice))
	results := toolResultsOf(t, stub, 1)
	require.Len(t, results, 3)
	assert.Equal(t, "lookup budget used up (2 per turn); answer from what you have", results[2].text())
	assert.Equal(t, int32(2), tools.renders.Load())
	checkToolExchange(t, stub.body(t, 1))
}

// slotWaitCtx is a context that reports, once, the first time anything
// asks for its Done channel: in a lookup, its wait for the lookups' slot
// (renderLookup's context.WithTimeout), past its first live check.
type slotWaitCtx struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
	never   chan struct{}
}

func newSlotWaitCtx() *slotWaitCtx {
	return &slotWaitCtx{Context: context.Background(), waiting: make(chan struct{}), never: make(chan struct{})}
}

func (c *slotWaitCtx) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.never
}

// L (blind #2, the scoped review's F2): the live check runs again once the
// render is done, so a video whose message was deleted, cleared or set
// aside while its lookup waited for the slot or rendered is no longer
// available: its frames are dropped, though the render ran, and nothing is
// deleted. The next lookup is refused before its render. A sheet (count 4)
// is checked again as one frame is (sr1L, scoped r1 F1).
func TestViewFrames_AVideoGoneDuringItsLookupIsNoLongerAvailable(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	bury := func(_ *testing.T, b *Bot, v Video, _ Message) { b.buryMessages(shopChat, []int{v.TelegramMessageID}) }
	for name, c := range map[string]struct {
		whileWaiting bool
		gone         func(t *testing.T, b *Bot, v Video, row Message)
		count        int // the frames asked: 1 when 0
	}{
		"deleted while it waits for the slot": {whileWaiting: true, gone: bury},
		"deleted while it renders":            {gone: bury},
		"deleted while a sheet renders":       {gone: bury, count: 4},
		"cleared while it renders": {gone: func(_ *testing.T, b *Bot, _ Video, row Message) {
			b.chatMemoriesMu.Lock()
			defer b.chatMemoriesMu.Unlock()
			b.chatMemories[shopChat].clearedThrough = row.ID
		}},
		"set aside while it renders": {gone: func(t *testing.T, b *Bot, _ Video, row Message) {
			assert.NoError(t, b.db.Model(&Message{}).Where("id = ?", row.ID).Update("aside", true).Error)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			logged := captureInfoLocked(t)
			_ = captureErrors(t)
			b := lookupBot(t, nil)
			tools := standInLookupTools(t)
			b.getOrCreateChatMemory(shopChat)
			v, row := standInVideo(t, b, shopChat, 10)
			in := viewFramesInput{Video: "v1", Start: 1, End: 1, Count: 1}
			if c.count > 1 {
				in = viewFramesInput{Video: "v1", Start: 0, End: 4, Count: c.count}
			}
			type result struct {
				text  string
				frame []byte
				isErr bool
			}
			done := make(chan result, 1)
			look := func(ctx context.Context) {
				text, frame, isErr := b.viewFrames(ctx, shopChat, in, b.newLookupBudget())
				done <- result{text, frame, isErr}
			}
			if c.whileWaiting {
				lookupSlots <- struct{}{} // another lookup holds it
				held := true
				t.Cleanup(func() {
					if held {
						<-lookupSlots
					}
				})
				ctx := newSlotWaitCtx()
				go look(inTurnReadingAll(ctx, t, b))
				await(t, ctx.waiting, "the lookup's wait for the slot")
				c.gone(t, b, v, row)
				<-lookupSlots
				held = false
			} else {
				tools.set(nil, nil, func(context.Context, string, sheetSpec) error {
					c.gone(t, b, v, row)
					return nil
				})
				go look(inTurnReadingAll(context.Background(), t, b))
			}
			r := await(t, done, "the lookup")

			assert.True(t, r.isErr)
			assert.Equal(t, "video v1 is no longer available", r.text)
			assert.Nil(t, r.frame, "its frames dropped")
			assert.Equal(t, int32(1), tools.renders.Load(), "it rendered")
			lines := lookupLines(logged.String())
			require.Len(t, lines, 1)
			assert.Contains(t, lines[0], ": no longer available (")
			var kept []Message
			require.NoError(t, b.db.Unscoped().Where("id = ?", row.ID).Find(&kept).Error)
			require.Len(t, kept, 1)
			assert.False(t, kept[0].DeletedAt.Valid, "the check deletes no row")
			require.Len(t, liveVideos(t, b, shopChat), 1, "nor its video")
			_, err := os.Stat(v.Path)
			assert.NoError(t, err, "nor its file")

			tools.set(nil, nil, nil)
			again, _, _ := b.viewFrames(inTurnReadingAll(t.Context(), t, b), shopChat, in, b.newLookupBudget())
			assert.Equal(t, "video v1 is no longer available", again)
			assert.Equal(t, int32(1), tools.renders.Load(), "refused before its render")
			requireJobsFree(t, b)
		})
	}
}
