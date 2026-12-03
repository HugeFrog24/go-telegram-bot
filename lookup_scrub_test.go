package main

import (
	"context"
	"encoding/json"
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
// request that replays a thinking block (the same block, by its JSON) whose
// messages before it are not, cache_control aside, those before it in the
// first request that carried it is refused with that 400. Request i (from
// 0) gets streams[i], unless it is refused so, or dead names a file for it:
// then the Files API's 404 for that file. hooks[i] runs as request i
// comes, before its answer. A file's delete is answered as done.
type thinkingAPI struct {
	streams [][]string
	dead    map[int]string
	hooks   map[int]func()

	mu       sync.Mutex
	bodies   [][]byte
	prefixes map[string]string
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
		hook, dead := api.hooks[n], api.dead[n]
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
			_, _ = io.WriteString(w, sseFrames(api.streams[min(n, len(api.streams)-1)]))
		}
	}))
	t.Cleanup(srv.Close)
	return anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
}

// bound reports whether every thinking block body replays has the
// messages before it that it was first carried with, cache_control aside,
// and notes those of each block it carries first. The caller holds api.mu.
func (api *thinkingAPI) bound(t *testing.T, body []byte) bool {
	var req struct {
		Messages []struct {
			Role    string            `json:"role"`
			Content []json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Errorf("a request body that is not JSON: %v", err)
		return false
	}
	if api.prefixes == nil {
		api.prefixes = map[string]string{}
	}
	var before []any
	for _, m := range req.Messages {
		var content []any
		for _, raw := range m.Content {
			block := uncached(t, raw)
			if kind, _ := block.(map[string]any)["type"].(string); kind == "thinking" || kind == "redacted_thinking" {
				key, prefix := canonical(t, block), canonical(t, append(before, map[string]any{"role": m.Role, "content": content}))
				if first, ok := api.prefixes[key]; ok && first != prefix {
					return false
				}
				api.prefixes[key] = prefix
			}
			content = append(content, block)
		}
		before = append(before, map[string]any{"role": m.Role, "content": content})
	}
	return true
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

// askWithHistory calls the model of b as conversation k's turn, its history
// one user message holding question, its cache breakpoint marked, and
// returns its reply and the call's lookup record.
func askWithHistory(t *testing.T, b *Bot, k convKey, question string) (reply, record string, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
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

			text, frame, isErr := b.viewFrames(t.Context(), k, viewFramesInput{Video: "v1", Start: 1, End: 1, Count: 1}, budget)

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

			views := resultViews(t, b.runClientTools(t.Context(), shopChat, toolCallMessage(t, lookups(frameAt("v1", 1, 1, 1), frameAt("v2", 1, 1, 1))...), budget))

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
