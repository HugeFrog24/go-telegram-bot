package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// thinkingCheckRefusal is the 400 the preserved-thinking check gives a
// request whose messages before a replayed thinking block changed (the
// scoped r4 stand-in's sc4ThinkingCheck, probes/task7-r4-scoped/probes/
// zz_scoped_t7r4_probe_test.go:64-73; the claude-api skill's
// shared/preserved-thinking-migration.md, "The 400 text in error mode").
const thinkingCheckRefusal = `{"type":"error","error":{"type":"invalid_request_error","message":"messages.3.content.0: Invalid ` +
	"`signature`" + ` in ` + "`thinking`" + ` block. The block is bound to a different conversation. Remove the block, or set ` +
	"`thinking.block_binding.prefix_mismatch_behavior`" + ` to \"drop_block\"."}}`

// thinkingAPI is the Messages API as its preserved-thinking check makes it:
// the scoped r4 stand-in, its 400 given by a check rather than by hand. A
// thinking or redacted_thinking block is bound to the request whose
// response produced it (produce): a request that replays the block (the
// same block, by its JSON) whose messages before the one that holds it are
// not, cache_control aside, that request's messages is refused with that
// 400, from the block's first carry on, as is one that replays a block no
// response of the API's produced. Request i (from 0) gets streams[i],
// unless it is refused so, or dead names a file for it: then the Files
// API's 404 for that file. hooks[i] runs as request i comes, before its
// answer. A file's delete is answered as done.
type thinkingAPI struct {
	streams [][]string
	dead    map[int]string
	hooks   map[int]func()

	mu       sync.Mutex
	bodies   [][]byte
	bindings map[string][]string // a block's JSON: the messages of each request whose response produced it
	refused  []int
}

// client is an Anthropic client of api, with no retries of its own.
func (api *thinkingAPI) client(t *testing.T) anthropic.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/v1/files/") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"`+r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]+`","type":"file_deleted"}`)
			return
		}
		api.mu.Lock()
		n := len(api.bodies)
		api.bodies = append(api.bodies, body)
		bound := api.bound(t, body)
		if !bound {
			api.refused = append(api.refused, n)
		}
		hook, dead, stream := api.hooks[n], api.dead[n], api.streams[min(n, len(api.streams)-1)]
		if bound && dead == "" {
			api.produce(t, body, stream)
		}
		api.mu.Unlock()
		if hook != nil {
			hook()
		}
		switch {
		case !bound:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, thinkingCheckRefusal)
		case dead != "":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"not_found_error","message":"File not found: `+dead+`"},"request_id":"req_b1"}`)
		default:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sseFrames(stream))
		}
	}))
	t.Cleanup(srv.Close)
	return anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
}

// carriedMessages is the messages of request body, each its role and its
// blocks, cache_control taken out (uncached); ok is false for a body that
// is not JSON.
func carriedMessages(t *testing.T, body []byte) (messages []map[string]any, ok bool) {
	var req struct {
		Messages []struct {
			Role    string            `json:"role"`
			Content []json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Errorf("a request body that is not JSON: %v", err)
		return nil, false
	}
	for _, m := range req.Messages {
		content := []any{}
		for _, raw := range m.Content {
			content = append(content, uncached(t, raw))
		}
		messages = append(messages, map[string]any{"role": m.Role, "content": content})
	}
	return messages, true
}

// isThinkingBlock reports whether block, decoded, is a thinking or
// redacted_thinking block.
func isThinkingBlock(block any) bool {
	m, _ := block.(map[string]any)
	kind, _ := m["type"].(string)
	return kind == "thinking" || kind == "redacted_thinking"
}

// bound reports whether every thinking block body replays has before the
// message that holds it the messages of a request whose response produced
// it, cache_control aside. The caller holds api.mu.
func (api *thinkingAPI) bound(t *testing.T, body []byte) bool {
	messages, ok := carriedMessages(t, body)
	if !ok {
		return false
	}
	for i, m := range messages {
		for _, block := range m["content"].([]any) {
			if isThinkingBlock(block) && !slices.Contains(api.bindings[canonical(t, block)], canonical(t, messages[:i])) {
				return false
			}
		}
	}
	return true
}

// produce binds each thinking or redacted_thinking block of stream, the
// response to request body, to body's messages, cache_control aside: the
// block as a later request replays it (its type, its thinking and
// signature, or its data, as the stream gave them). The caller holds
// api.mu.
func (api *thinkingAPI) produce(t *testing.T, body []byte, stream []string) {
	messages, ok := carriedMessages(t, body)
	if !ok {
		return
	}
	if api.bindings == nil {
		api.bindings = map[string][]string{}
	}
	blocks := map[int]map[string]any{}
	var order []int
	for _, data := range stream {
		var ev struct {
			Type         string         `json:"type"`
			Index        int            `json:"index"`
			ContentBlock map[string]any `json:"content_block"`
			Delta        map[string]any `json:"delta"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			t.Errorf("a stream event that is not JSON: %v", err)
			return
		}
		block := blocks[ev.Index]
		switch {
		case ev.Type == "content_block_start" && isThinkingBlock(ev.ContentBlock):
			blocks[ev.Index] = ev.ContentBlock
			order = append(order, ev.Index)
		case ev.Type == "content_block_delta" && block != nil:
			for _, field := range []string{"thinking", "signature"} {
				if ev.Delta["type"] == field+"_delta" {
					sofar, _ := block[field].(string)
					more, _ := ev.Delta[field].(string)
					block[field] = sofar + more
				}
			}
		}
	}
	for _, i := range order {
		key := canonical(t, blocks[i])
		api.bindings[key] = append(api.bindings[key], canonical(t, messages))
	}
}

// uncached is raw decoded, every cache_control in it taken out.
func uncached(t *testing.T, raw json.RawMessage) any {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Errorf("a block that is not JSON: %v", err)
	}
	var strip func(v any) any
	strip = func(v any) any {
		switch v := v.(type) {
		case map[string]any:
			delete(v, "cache_control")
			for k, e := range v {
				v[k] = strip(e)
			}
		case []any:
			for i, e := range v {
				v[i] = strip(e)
			}
		}
		return v
	}
	return strip(v)
}

// canonical is v's JSON, its keys sorted.
func canonical(t *testing.T, v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		t.Errorf("marshal: %v", err)
	}
	return string(raw)
}

func (api *thinkingAPI) count() int {
	api.mu.Lock()
	defer api.mu.Unlock()
	return len(api.bodies)
}

func (api *thinkingAPI) body(t *testing.T, i int) []byte {
	t.Helper()
	api.mu.Lock()
	defer api.mu.Unlock()
	require.Less(t, i, len(api.bodies), "request %d was never made", i)
	return api.bodies[i]
}

func (api *thinkingAPI) refusals() []int {
	api.mu.Lock()
	defer api.mu.Unlock()
	return append([]int(nil), api.refused...)
}

// result is the tool_result of call id in request i, and its JSON.
func (api *thinkingAPI) result(t *testing.T, i int, id string) (toolResultView, string) {
	t.Helper()
	var req requestView
	require.NoError(t, json.Unmarshal(api.body(t, i), &req))
	for _, m := range req.Messages {
		for _, raw := range m.Content {
			var r toolResultView
			if json.Unmarshal(raw, &r) == nil && r.Type == "tool_result" && r.ToolUseID == id {
				return r, string(raw)
			}
		}
	}
	require.Failf(t, "no result", "request %d holds no result of %s", i, id)
	return toolResultView{}, ""
}

// thinkingStep is a stream whose response calls view_frames once (call id,
// input), after a thinking block (text think) when think is not "", and
// stops for tool use.
func thinkingStep(think, id, input string) []string {
	var parts [][]string
	if think != "" {
		parts = append(parts, evThinkingBlock(0, think))
	}
	return evStream(append(parts, evToolUseBlock(len(parts), id, viewFramesToolName, input), evMessageEnd("tool_use"))...)
}

// evRedactedThinkingBlock is a redacted_thinking block holding data, as the
// API streams one: whole in its start event.
func evRedactedThinkingBlock(index int, data string) []string {
	return []string{evBlockStart(index, `{"type":"redacted_thinking","data":`+jsonString(data)+`}`), evBlockStop(index)}
}

// redactedStep is a stream whose response holds a redacted_thinking block,
// then calls view_frames once (call id, input), and stops for tool use.
func redactedStep(id, input string) []string {
	return evStream(evRedactedThinkingBlock(0, "ZW5jcnlwdGVk-"+id), evToolUseBlock(1, id, viewFramesToolName, input), evMessageEnd("tool_use"))
}

// R2-4 (scoped hc2b1 finding 2): the stand-in binds a thinking block to
// the request whose response produced it, as the API does, not to the
// first request that carries it back. Request 0's response thinks, then
// calls view_frames; the requests after it carry that response back. An
// edit ahead of the block is refused whether it is made before the block's
// first carry or after; nothing changed, an edit after the block (the tool
// result) or a cache breakpoint put on are not; a block no response
// produced is refused.
func TestThinkingAPI_ABlockIsBoundToTheRequestWhoseResponseProducedIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	user := func(text string) anthropic.BetaMessageParam {
		return anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(text))
	}
	result := func(text string) anthropic.BetaMessageParam {
		return anthropic.NewBetaUserMessage(toolResult("toolu_a_1", text, nil, false))
	}
	cached := func() anthropic.BetaMessageParam {
		m := []anthropic.BetaMessageParam{user("look")}
		markTrailingCacheBreakpoint(m)
		return m[0]
	}
	forged := anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{Content: []anthropic.BetaContentBlockParamUnion{
		anthropic.NewBetaThinkingBlock("c2lnbmF0dXJl", "look at v2"),
		anthropic.NewBetaToolUseBlock("toolu_a_1", map[string]any{"video": "v1"}, viewFramesToolName),
	}}}
	for name, c := range map[string]struct {
		later   func(step anthropic.BetaMessageParam) [][]anthropic.BetaMessageParam
		refused []int
	}{
		"nothing changed ahead of it": {func(step anthropic.BetaMessageParam) [][]anthropic.BetaMessageParam {
			return [][]anthropic.BetaMessageParam{{user("look"), step, result("frame")}}
		}, nil},
		"an edit ahead of it, before its first carry": {func(step anthropic.BetaMessageParam) [][]anthropic.BetaMessageParam {
			return [][]anthropic.BetaMessageParam{{user("look again"), step, result("frame")}}
		}, []int{1}},
		"an edit ahead of it, after its first carry": {func(step anthropic.BetaMessageParam) [][]anthropic.BetaMessageParam {
			return [][]anthropic.BetaMessageParam{{user("look"), step, result("frame")}, {user("look again"), step, result("frame")}}
		}, []int{2}},
		"an edit after it": {func(step anthropic.BetaMessageParam) [][]anthropic.BetaMessageParam {
			return [][]anthropic.BetaMessageParam{{user("look"), step, result("frame")}, {user("look"), step, result("gone")}}
		}, nil},
		"a cache breakpoint put on ahead of it": {func(step anthropic.BetaMessageParam) [][]anthropic.BetaMessageParam {
			return [][]anthropic.BetaMessageParam{{cached(), step, result("frame")}}
		}, nil},
		"a block no response produced": {func(anthropic.BetaMessageParam) [][]anthropic.BetaMessageParam {
			return [][]anthropic.BetaMessageParam{{user("look"), forged, result("frame")}}
		}, []int{1}},
	} {
		t.Run(name, func(t *testing.T) {
			api := &thinkingAPI{streams: [][]string{thinkingStep("look at v1", "toolu_a_1", frameAt("v1", 1, 1, 1)), answer("Seen.")}}
			client := api.client(t)
			send := func(messages []anthropic.BetaMessageParam) (anthropic.BetaMessage, error) {
				stream := client.Beta.Messages.NewStreaming(t.Context(), anthropic.BetaMessageNewParams{Model: "claude-test", MaxTokens: 100, Messages: messages})
				var msg anthropic.BetaMessage
				for stream.Next() {
					if err := msg.Accumulate(stream.Current()); err != nil {
						return msg, err
					}
				}
				return msg, stream.Err()
			}

			step, err := send([]anthropic.BetaMessageParam{user("look")})
			require.NoError(t, err)
			require.Equal(t, anthropic.BetaStopReasonToolUse, step.StopReason)
			for i, messages := range c.later(step.ToParam()) {
				_, err := send(messages)
				if slices.Contains(c.refused, i+1) {
					require.Error(t, err, "request %d", i+1)
					assert.Contains(t, err.Error(), "bound to a different conversation")
					continue
				}
				require.NoError(t, err, "request %d", i+1)
			}

			assert.Equal(t, c.refused, api.refusals())
		})
	}
}

// askWithHistory calls the model of b as conversation k's turn, one that
// read every message row of b (inTurnReadingAll), its history one user
// message holding question, its cache breakpoint marked, and returns its
// reply and the call's lookup record.
func askWithHistory(t *testing.T, b *Bot, k convKey, question string) (reply, record string, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(inTurnReadingAll(t.Context(), t, b), 60*time.Second)
	defer cancel()
	messages := []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(question))}
	markTrailingCacheBreakpoint(messages)
	reply, err = b.getAnthropicResponse(ctx, k, messages, false, "alice", "Alice", "", false, "en", 0,
		replySinks{onLookups: func(r string) { record = r }})
	return reply, record, err
}

// HC2-5 (blind r1 #5, scoped r1 F2): the live check after a render reads
// the video's record again, not its message row alone. A record that
// expired by the clock, lost its file to an eviction (its path cleared),
// was deleted (deleted_at) or unlinked from its row (message_id 0) alone,
// was made a tombstone, or was deleted for good with its tombstone (a newer
// ref in the conversation), while the lookup rendered, makes the video no
// longer available: its frames are dropped, and the call's record names
// nothing.
func TestViewFrames_AVideoRecordGoneDuringItsRenderIsNoLongerAvailable(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	column := func(name string, value any) func(t *testing.T, b *Bot, v Video) {
		return func(t *testing.T, b *Bot, v Video) {
			require.NoError(t, b.db.Model(&Video{}).Where("id = ?", v.ID).UpdateColumn(name, value).Error)
		}
	}
	for name, gone := range map[string]func(t *testing.T, b *Bot, v Video){
		"expired by the clock":        expire,
		"evicted: its path cleared":   column("path", ""),
		"deleted: deleted_at alone":   column("deleted_at", time.Now()),
		"unlinked: message_id 0 only": column("message_id", 0),
		"made a tombstone": func(t *testing.T, b *Bot, v Video) {
			require.NoError(t, b.deleteVideos([]Video{v}))
		},
		"deleted for good, a newer ref kept": func(t *testing.T, b *Bot, v Video) {
			standInVideo(t, b, chatKey(42), 11)
			require.NoError(t, b.deleteVideos([]Video{v}))
			var left int64
			require.NoError(t, b.db.Unscoped().Model(&Video{}).Where("id = ?", v.ID).Count(&left).Error)
			require.Zero(t, left, "its tombstone deleted too, below v2")
		},
	} {
		t.Run(name, func(t *testing.T) {
			_ = captureInfoLocked(t)
			_ = captureErrors(t)
			b := lookupBot(t, nil)
			tools := standInLookupTools(t)
			k := chatKey(42)
			v, _ := standInVideo(t, b, k, 10)
			tools.set(nil, nil, func(_ context.Context, path string, _ sheetSpec) error {
				if path == v.Path {
					gone(t, b, v)
				}
				return nil
			})
			budget := b.newLookupBudget()

			text, frame, isErr := b.viewFrames(inTurnReadingAll(t.Context(), t, b), k, viewFramesInput{Video: "v1", Start: 1, End: 1, Count: 1}, budget)

			assert.True(t, isErr)
			assert.Equal(t, "video v1 is no longer available", text)
			assert.Nil(t, frame, "its frames dropped")
			assert.Equal(t, int32(1), tools.renders.Load(), "it rendered")
			assert.Empty(t, budget.record(len(budget.seen)), "nothing looked at")
		})
	}
}

// HC2-5 (blind r1 #3 (a), scoped r1 F2 (1)): two calls in one response,
// v1's then v2's. v1 dies while v2's renders (its message deleted, its
// record expired by the clock, or evicted): once the response's last call
// has run, v1's result loses its image to the fixed "no longer available"
// text, before any request carries it, and the call's record leaves it
// out. v2's stays.
func TestRunClientTools_AVideoGoneInALaterCallsRenderLosesItsFrames(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, gone := range map[string]func(t *testing.T, b *Bot, v Video){
		"its message deleted":  func(_ *testing.T, b *Bot, v Video) { b.buryMessages(shopChat, []int{v.TelegramMessageID}) },
		"expired by the clock": expire,
		"evicted: its path cleared": func(t *testing.T, b *Bot, v Video) {
			require.NoError(t, b.db.Model(&Video{}).Where("id = ?", v.ID).UpdateColumn("path", "").Error)
		},
	} {
		t.Run(name, func(t *testing.T) {
			logged := captureInfoLocked(t)
			_ = captureErrors(t)
			b := lookupBot(t, nil)
			tools := standInLookupTools(t)
			b.getOrCreateChatMemory(shopChat)
			v1, _ := standInVideo(t, b, shopChat, 10)
			v2, _ := standInVideo(t, b, shopChat, 11)
			require.NoError(t, b.db.Model(&Video{}).Where("id = ?", v2.ID).UpdateColumn("expires_at", v1.ExpiresAt.Add(time.Hour)).Error)
			tools.set(nil, nil, func(_ context.Context, path string, _ sheetSpec) error {
				if path == v2.Path {
					gone(t, b, v1)
				}
				return nil
			})
			budget := b.newLookupBudget()

			views := resultViews(t, b.runClientTools(inTurnReadingAll(t.Context(), t, b), shopChat, toolCallMessage(t, lookups(frameAt("v1", 1, 1, 1), frameAt("v2", 1, 1, 1))...), budget))

			require.Len(t, views, 2)
			assert.False(t, views[0].IsError, "it succeeded, then lost its frames")
			assert.Nil(t, views[0].jpeg(t), "call 1 ends with no image")
			require.Len(t, views[0].Content, 2)
			assert.Equal(t, "frame at 0:01.0, lookups left: 5", views[0].Content[0].Text)
			assert.Equal(t, "text", views[0].Content[1].Type)
			assert.Equal(t, "video v1 is no longer available", views[0].Content[1].Text)
			assert.NotNil(t, views[1].jpeg(t), "call 2 keeps its frame")
			assert.Equal(t, "frame at 0:01.0, lookups left: 4", views[1].text())
			assert.Equal(t, "v2 0:01.0 (1 frame)", budget.record(len(budget.seen)), "the record names v2 alone")
			assert.Contains(t, logged.String(), "the frames of a lookup of video v1 in chat")
			assert.NotContains(t, logged.String(), "lookup of video v2 in chat")
		})
	}
}

// HC2-5 (blind T7 #2, blind r1 #3 (b)) and the rule for thinking blocks:
// v1, looked at in step 1, dies while step 2's lookup (of v2) renders,
// after request 1 carried its frame. With no thinking block held, request
// 2 carries v1's result without its image, the fixed "no longer available"
// text in its place, and the messages' cache breakpoints stay where they
// were: the history's last block's and the newest result's, none on the
// text. With a thinking block held (each response thinks first), nothing
// before the newest user message changes: v1's result goes again as it
// went, the request goes out, and the API (thinkingAPI, its check) takes
// it. Either way the record names both: request 1 carried v1's frame.
func TestGetAnthropicResponse_AFrameWhoseVideoDiedSinceComesOutOfTheNextRequest(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, thinking := range map[string]bool{"no thinking block": false, "a thinking block held": true} {
		t.Run(name, func(t *testing.T) {
			think := func(text string) string {
				if thinking {
					return text
				}
				return ""
			}
			api := &thinkingAPI{streams: [][]string{
				thinkingStep(think("look at v1 first"), "toolu_a_1", frameAt("v1", 1, 1, 1)),
				thinkingStep(think("now v2"), "toolu_b_1", frameAt("v2", 1, 1, 1)),
				answer("Seen."),
			}}
			b := lookupBot(t, nil)
			b.anthropicClient = api.client(t)
			logged := captureInfoLocked(t)
			_ = captureErrors(t)
			tools := standInLookupTools(t)
			k := shopChat
			b.getOrCreateChatMemory(k)
			v1, _ := standInVideo(t, b, k, 10)
			v2, _ := standInVideo(t, b, k, 11)
			tools.set(nil, nil, func(_ context.Context, path string, _ sheetSpec) error {
				if path == v2.Path {
					b.buryMessages(k, []int{v1.TelegramMessageID})
				}
				return nil
			})

			reply, record, err := askWithHistory(t, b, k, "look")

			require.NoError(t, err)
			assert.Equal(t, "Seen.", reply)
			require.Equal(t, 3, api.count())
			assert.Empty(t, api.refusals(), "the API took every request")
			first, firstRaw := api.result(t, 1, "toolu_a_1")
			require.NotNil(t, first.jpeg(t), "request 1 carried v1's frame")
			again, againRaw := api.result(t, 2, "toolu_a_1")
			newest, _ := api.result(t, 2, "toolu_b_1")
			assert.NotNil(t, newest.jpeg(t), "v2's frame, live")
			assert.NotEmpty(t, newest.CacheControl, "the moving breakpoint on the newest result")
			assert.Empty(t, again.CacheControl)
			assert.NotContains(t, againRaw, "cache_control", "none on v1's result, nor in it")
			assert.Equal(t, cacheBreakpoints(t, api.body(t, 1)), cacheBreakpoints(t, api.body(t, 2)), "as many breakpoints as before")
			checkToolExchange(t, api.body(t, 2))
			assert.Equal(t, "v1 0:01.0 (1 frame); v2 0:01.0 (1 frame)", record)
			if thinking {
				assert.Equal(t, canonical(t, uncached(t, json.RawMessage(firstRaw))), canonical(t, uncached(t, json.RawMessage(againRaw))),
					"v1's result goes again as it went, its frame in it")
				assert.NotContains(t, logged.String(), "taken out of the call")
				return
			}
			assert.Nil(t, again.jpeg(t), "v1's frame taken out")
			require.Len(t, again.Content, 2)
			assert.Equal(t, "frame at 0:01.0, lookups left: 5", again.Content[0].Text)
			assert.Equal(t, "video v1 is no longer available", again.Content[1].Text)
			assert.Contains(t, logged.String(), "the frames of a lookup of video v1 in chat")
		})
	}
}

// The rule for thinking blocks holds a redacted_thinking block as it holds
// a thinking block (holdsThinking; scoped hc2b1 P1b, adopted in R2-3): v1,
// looked at in step 1, dies while step 2's lookup (of v2) renders, each
// response holding a redacted_thinking block alone. Nothing before the
// newest user message changes: v1's result goes again as it went, and the
// API (thinkingAPI) takes the request.
func TestGetAnthropicResponse_ARedactedThinkingBlockKeepsAnEarlierFrame(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	api := &thinkingAPI{streams: [][]string{
		redactedStep("toolu_a_1", frameAt("v1", 1, 1, 1)),
		redactedStep("toolu_b_1", frameAt("v2", 1, 1, 1)),
		answer("Seen."),
	}}
	b := lookupBot(t, nil)
	b.anthropicClient = api.client(t)
	logged := captureInfoLocked(t)
	_ = captureErrors(t)
	tools := standInLookupTools(t)
	k := shopChat
	b.getOrCreateChatMemory(k)
	v1, _ := standInVideo(t, b, k, 10)
	v2, _ := standInVideo(t, b, k, 11)
	tools.set(nil, nil, func(_ context.Context, path string, _ sheetSpec) error {
		if path == v2.Path {
			b.buryMessages(k, []int{v1.TelegramMessageID})
		}
		return nil
	})

	reply, _, err := askWithHistory(t, b, k, "look")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 3, api.count())
	assert.Empty(t, api.refusals())
	_, firstRaw := api.result(t, 1, "toolu_a_1")
	_, againRaw := api.result(t, 2, "toolu_a_1")
	assert.Equal(t, canonical(t, uncached(t, json.RawMessage(firstRaw))), canonical(t, uncached(t, json.RawMessage(againRaw))))
	assert.NotContains(t, logged.String(), "taken out of the call")
}

// The loop's scrub passes sent (scoped hc2b1 P5, adopted in R2-3): a lookup
// whose video dies before any accepted request carried its frame leaves the
// record. No thinking block: v1 is deleted while request 1, which carries
// its frame, is refused with a 404 of a history file; the heal retries in
// place, the scrub takes the frame out first, and the record names
// nothing.
func TestGetAnthropicResponse_AFrameTakenOutBeforeItsFirstCarryLeavesTheRecord(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	api := &thinkingAPI{dead: map[int]string{1: "file_dead"}, streams: [][]string{
		thinkingStep("", "toolu_a_1", frameAt("v1", 1, 1, 1)),
		nil,
		answer("Seen."),
	}}
	b := lookupBot(t, nil)
	b.anthropicClient = api.client(t)
	_ = captureInfoLocked(t)
	_ = captureErrors(t)
	standInLookupTools(t)
	k := shopChat
	b.getOrCreateChatMemory(k)
	v1, _ := standInVideo(t, b, k, 10)
	api.hooks = map[int]func(){1: func() { b.buryMessages(k, []int{v1.TelegramMessageID}) }}

	reply, record, err := askAboutPhoto(t, b, k, "look")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 3, api.count())
	assert.Empty(t, api.refusals())
	again, _ := api.result(t, 2, "toolu_a_1")
	assert.Nil(t, again.jpeg(t), "the frame taken out before the retry")
	assert.Empty(t, record, "its frame never reached the model")
}
