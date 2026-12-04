package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// thinkingCalls is a stream whose response thinks first (text think), then
// calls view_frames with each input in turn (call ids <prefix>_1,
// <prefix>_2, ...), and stops for tool use.
func thinkingCalls(think, prefix string, inputs ...string) []string {
	parts := [][]string{evThinkingBlock(0, think)}
	for i, in := range inputs {
		parts = append(parts, evToolUseBlock(i+1, fmt.Sprintf("%s_%d", prefix, i+1), viewFramesToolName, in))
	}
	return evStream(append(parts, evMessageEnd("tool_use"))...)
}

// mcpStep is a stream whose response thinks first (text think), runs an
// MCP tool through the API's MCP connector (create_ticket, a call with a
// side effect; its use and its result, "ticket 7 created"), then calls
// view_frames once (call id, input), and stops for tool use.
func mcpStep(think, id, input string) []string {
	return evStream(
		evThinkingBlock(0, think),
		[]string{
			evBlockStart(1, `{"type":"mcp_tool_use","id":"mcptoolu_1","name":"create_ticket","server_name":"tickets","input":{}}`),
			evDelta(1, "input_json_delta", "partial_json", `{"title":"probe"}`),
			evBlockStop(1),
			evBlockStart(2, `{"type":"mcp_tool_result","tool_use_id":"mcptoolu_1","is_error":false,"content":[{"type":"text","text":"ticket 7 created"}]}`),
			evBlockStop(2),
		},
		evToolUseBlock(3, id, viewFramesToolName, input),
		evMessageEnd("tool_use"),
	)
}

// B1R2-B (blind hc2b1 round 2, B; its probe R2P4, adopted): a rollback, not
// a restart, so the call keeps what it did before the dead lookup's step.
// Step 1 thinks, runs an MCP tool and looks at v1; step 2 thinks and looks
// at v2, which dies as request 2 (carrying its frame) comes; step 3 thinks
// and looks at v3. v2's frame then sits before step 3's thinking block: the
// call rolls back to step 2. Request 3 holds step 1 as it went, its MCP
// call and result and v1's live frame among it, and step 2, its thinking
// block as it went and v2's result without its image, the moving cache
// breakpoint on it; step 3 is dropped. (Under R2-1 request 3 held the
// history alone, the MCP call the model had made gone.) The API
// (thinkingAPI) refuses nothing, no request after v2 died carries its
// frame, and the record names v1 and v2, which accepted requests carried,
// not v3.
func TestGetAnthropicResponse_ARollbackKeepsTheEarlierStepsMCPCallsAndLiveFrames(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	api := &thinkingAPI{streams: [][]string{
		mcpStep("file it, then look", "toolu_a_1", frameAt("v1", 1, 1, 1)),
		thinkingStep("now v2", "toolu_b_1", frameAt("v2", 1, 1, 1)),
		thinkingStep("now v3", "toolu_c_1", frameAt("v3", 1, 1, 1)),
		answer("Seen."),
	}}
	b := lookupBot(t, nil)
	b.anthropicClient = api.client(t)
	logged := captureInfoLocked(t)
	_ = captureErrors(t)
	standInLookupTools(t)
	k := shopChat
	b.getOrCreateChatMemory(k)
	standInVideo(t, b, k, 10)
	v2, _ := standInVideo(t, b, k, 11)
	standInVideo(t, b, k, 12)
	api.hooks = map[int]func(){2: func() { b.buryMessages(k, []int{v2.TelegramMessageID}) }}

	reply, record, err := askWithHistory(t, b, k, "file a ticket and look")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 4, api.count())
	assert.Empty(t, api.refusals())
	carried, _ := api.result(t, 2, "toolu_b_1")
	require.NotNil(t, carried.jpeg(t), "request 2 carried v2's frame")
	rolledBack := string(api.body(t, 3))
	assert.Contains(t, rolledBack, "mcptoolu_1", "step 1's MCP call kept")
	assert.Contains(t, rolledBack, "ticket 7 created", "and its result")
	live, _ := api.result(t, 3, "toolu_a_1")
	assert.NotNil(t, live.jpeg(t), "v1's frame, live, kept")
	dead, _ := api.result(t, 3, "toolu_b_1")
	assert.Nil(t, dead.jpeg(t), "v2's frame taken out in step 2")
	require.Len(t, dead.Content, 2)
	assert.Equal(t, "video v2 is no longer available", dead.Content[1].Text)
	assert.NotEmpty(t, dead.CacheControl, "the moving breakpoint back on the step kept last")
	assert.Empty(t, live.CacheControl)
	assert.Equal(t, cacheBreakpoints(t, api.body(t, 2)), cacheBreakpoints(t, api.body(t, 3)), "as many breakpoints as before")
	assert.NotContains(t, rolledBack, "toolu_c_1", "step 3 dropped")
	assert.Contains(t, rolledBack, `"thinking":"file it, then look"`)
	assert.Contains(t, rolledBack, `"thinking":"now v2"`)
	assert.NotContains(t, rolledBack, `"thinking":"now v3"`)
	checkToolExchange(t, api.body(t, 3))
	assert.Equal(t, "v1 0:01.0 (1 frame); v2 0:01.0 (1 frame)", record, "v3's lookup was never carried")
	assert.Contains(t, logged.String(), "video v2 in chat")
	assert.Contains(t, logged.String(), "the call rolls back to the step of its lookup, 1 later tool step(s) and 0 paused response(s) dropped, 3 tool step(s) and 3 lookup(s) used kept")
	assert.NotContains(t, logged.String(), "the call restarts")
}

// B1R2-B (blind hc2b1 round 2, B; its probe R2P5, adopted): a user of
// another chat rolls this call back. The video store's cap is the bot's,
// across chats (evictForLocked): a video saved in otherChat while
// shopChat's step 2 renders evicts shopChat's oldest video, v1, whose
// frame sits before step 2's thinking block. shopChat's call rolls back to
// step 1, v1's frame taken out there, and the API refuses nothing.
func TestGetAnthropicResponse_AnotherChatsVideoEvictsAFrameAndRollsTheCallBack(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	api := &thinkingAPI{streams: [][]string{
		thinkingStep("look at v1", "toolu_a_1", frameAt("v1", 1, 1, 1)),
		thinkingStep("now v2", "toolu_b_1", frameAt("v2", 1, 1, 1)),
		answer("Seen."),
	}}
	b := lookupBot(t, nil)
	b.anthropicClient = api.client(t)
	b.videoCap = int64(2 * len(standInClip))
	logged := captureInfoLocked(t)
	_ = captureErrors(t)
	tools := standInLookupTools(t)
	k := shopChat
	b.getOrCreateChatMemory(k)
	v1, _ := standInVideo(t, b, k, 10)
	v2, _ := standInVideo(t, b, k, 11)
	var saveErr error
	tools.set(nil, nil, func(_ context.Context, path string, _ sheetSpec) error {
		if path == v2.Path {
			probe := mp4Probe()
			probe.Width, probe.Height = 320, 240
			_, saveErr = b.saveVideo(otherChat, 99, "video", standInClip, probe)
		}
		return nil
	})

	reply, record, err := askWithHistory(t, b, k, "look")

	require.NoError(t, err)
	require.NoError(t, saveErr)
	var after Video
	require.NoError(t, b.db.Unscoped().Where("id = ?", v1.ID).First(&after).Error)
	assert.Empty(t, after.Path, "v1 evicted for otherChat's video")
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 3, api.count())
	assert.Empty(t, api.refusals())
	again, _ := api.result(t, 2, "toolu_a_1")
	assert.Nil(t, again.jpeg(t), "v1's frame taken out in step 1")
	assert.NotContains(t, string(api.body(t, 2)), "toolu_b_1", "step 2 dropped")
	assert.Equal(t, "v1 0:01.0 (1 frame)", record)
	assert.Contains(t, logged.String(), "video v1 in chat")
	assert.Contains(t, logged.String(), "the call rolls back")
}

// B1R2-B: with dead frames in several steps, the call rolls back to the
// earliest. Each response thinks first.
//   - in two steps: v1 (step 1) and v2 (step 2) die while step 3's lookup
//     (of v3) renders. The cut is right after step 1: request 3 holds
//     step 1, v1's frame taken out, and neither step 2, whose frame goes
//     with it (not logged as taken out), nor step 3. The record names v1
//     and v2, which accepted requests carried.
//   - in one step: step 1 looks at v1 and v4, and both die while step 2's
//     lookup (of v2) renders. The cut is right after step 1, and both
//     frames come out there in place.
//
// The API (thinkingAPI) refuses nothing, which a cut at a later step would
// not give: the earlier frame's edit would then come before a kept
// thinking block.
func TestGetAnthropicResponse_TwoDeadFramesRollTheCallBackToTheEarlierStep(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, c := range map[string]struct {
		streams    [][]string
		dieDuring  string   // the video whose render kills them
		die        []string // the videos that die
		requests   int
		out        []string // the calls whose frames come out in place in the last request
		dropped    []string // the calls the cut drops
		later      int
		record     string
		takenOutNo int
	}{
		"in two steps": {
			streams: [][]string{
				thinkingStep("look at v1", "toolu_a_1", frameAt("v1", 1, 1, 1)),
				thinkingStep("now v2", "toolu_b_1", frameAt("v2", 1, 1, 1)),
				thinkingStep("now v3", "toolu_c_1", frameAt("v3", 1, 1, 1)),
				answer("Seen."),
			},
			dieDuring: "v3", die: []string{"v1", "v2"}, requests: 4,
			out: []string{"toolu_a_1"}, dropped: []string{"toolu_b_1", "toolu_c_1"}, later: 2,
			record: "v1 0:01.0 (1 frame); v2 0:01.0 (1 frame)", takenOutNo: 1,
		},
		"in one step": {
			streams: [][]string{
				thinkingCalls("look at v1 and v4", "toolu_a", frameAt("v1", 1, 1, 1), frameAt("v4", 1, 1, 1)),
				thinkingStep("now v2", "toolu_b_1", frameAt("v2", 1, 1, 1)),
				answer("Seen."),
			},
			dieDuring: "v2", die: []string{"v1", "v4"}, requests: 3,
			out: []string{"toolu_a_1", "toolu_a_2"}, dropped: []string{"toolu_b_1"}, later: 1,
			record: "v1 0:01.0 (1 frame); v4 0:01.0 (1 frame)", takenOutNo: 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := &thinkingAPI{streams: c.streams}
			b := lookupBot(t, nil)
			b.anthropicClient = api.client(t)
			logged := captureInfoLocked(t)
			_ = captureErrors(t)
			tools := standInLookupTools(t)
			k := shopChat
			b.getOrCreateChatMemory(k)
			videos := map[string]Video{}
			for i, ref := range []string{"v1", "v2", "v3", "v4"} {
				videos[ref], _ = standInVideo(t, b, k, 10+i)
			}
			tools.set(nil, nil, func(_ context.Context, path string, _ sheetSpec) error {
				if path == videos[c.dieDuring].Path {
					for _, ref := range c.die {
						b.buryMessages(k, []int{videos[ref].TelegramMessageID})
					}
				}
				return nil
			})

			reply, record, err := askWithHistory(t, b, k, "look")

			require.NoError(t, err)
			assert.Equal(t, "Seen.", reply)
			require.Equal(t, c.requests, api.count())
			assert.Empty(t, api.refusals(), "the cut at the earliest: no kept thinking block after an edit")
			last := c.requests - 1
			body := string(api.body(t, last))
			for _, call := range c.out {
				r, _ := api.result(t, last, call)
				assert.Nil(t, r.jpeg(t), "%s's frame taken out in place", call)
			}
			for _, call := range c.dropped {
				assert.NotContains(t, body, call, "%s's step dropped", call)
			}
			assert.Equal(t, 1, strings.Count(body, `"type":"thinking"`), "step 1's block alone")
			checkToolExchange(t, api.body(t, last))
			assert.Equal(t, c.record, record)
			assert.Equal(t, 1, strings.Count(logged.String(), "the call rolls back"))
			assert.Contains(t, logged.String(), fmt.Sprintf("%d later tool step(s) and 0 paused response(s) dropped", c.later))
			assert.Equal(t, c.takenOutNo, strings.Count(logged.String(), "taken out of the call"), "only the frames of the step kept last")
		})
	}
}

// B1R2-B: the budget, the step count and the record after two rollbacks.
// Each response thinks first and looks at a video of its own (step i at
// v<i>), under max_lookups 6. Step 2's render kills v1: the call rolls
// back to step 1, step 2 dropped. Step 4's render kills v3: the call rolls
// back to step 3, step 4 dropped. Step 5's lookup is the fifth ("lookups
// left: 1"); each rollback's line counts every step and lookup so far, the
// dropped ones too; the record names v1, v3 and v5, which accepted
// requests carried, not v2 or v4, which none did.
func TestGetAnthropicResponse_TwoRollbacksKeepTheBudgetTheStepsAndTheRecord(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var streams [][]string
	for i := 1; i <= 5; i++ {
		streams = append(streams, thinkingStep(fmt.Sprintf("step %d", i), fmt.Sprintf("toolu_%d_1", i), frameAt(fmt.Sprintf("v%d", i), 1, 1, 1)))
	}
	api := &thinkingAPI{streams: append(streams, answer("Seen."))}
	b := lookupBot(t, nil)
	b.anthropicClient = api.client(t)
	b.video.MaxLookups = 6
	logged := captureInfoLocked(t)
	_ = captureErrors(t)
	tools := standInLookupTools(t)
	k := shopChat
	b.getOrCreateChatMemory(k)
	var videos []Video
	for i := 0; i < 5; i++ {
		v, _ := standInVideo(t, b, k, 10+i)
		videos = append(videos, v)
	}
	kills := map[int]int{1: 0, 3: 2} // the render of videos[i] kills videos[j]
	tools.set(nil, nil, func(_ context.Context, path string, _ sheetSpec) error {
		for i, j := range kills {
			if path == videos[i].Path {
				b.buryMessages(k, []int{videos[j].TelegramMessageID})
			}
		}
		return nil
	})

	reply, record, err := askWithHistory(t, b, k, "look")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 6, api.count(), "five steps and the answer: the rollbacks send none of their own")
	assert.Empty(t, api.refusals())
	assert.Equal(t, int32(5), tools.renders.Load())
	fifth, _ := api.result(t, 5, "toolu_5_1")
	assert.Equal(t, "frame at 0:01.0, lookups left: 1", fifth.text(), "every lookup counted, the dropped steps' too")
	body := string(api.body(t, 5))
	for _, dropped := range []string{"toolu_2_1", "toolu_4_1"} {
		assert.NotContains(t, body, dropped)
	}
	for _, out := range []string{"toolu_1_1", "toolu_3_1"} {
		r, _ := api.result(t, 5, out)
		assert.Nil(t, r.jpeg(t), "%s's frame taken out", out)
	}
	checkToolExchange(t, api.body(t, 5))
	assert.Equal(t, "v1 0:01.0 (1 frame); v3 0:01.0 (1 frame); v5 0:01.0 (1 frame)", record)
	assert.Equal(t, 2, strings.Count(logged.String(), "the call rolls back"))
	assert.Contains(t, logged.String(), "1 later tool step(s) and 0 paused response(s) dropped, 2 tool step(s) and 2 lookup(s) used kept")
	assert.Contains(t, logged.String(), "1 later tool step(s) and 0 paused response(s) dropped, 4 tool step(s) and 4 lookup(s) used kept")
}

// B1R2-B: a rollback leaves the tools off once they went off. Each response
// thinks first; under max_lookups 2, step 2's two calls take the last
// lookup (of v2) and are refused the next, so the next request has
// tool_choice none. v2's render kills v1: the call rolls back to step 1,
// step 2 dropped with its refusal, and the request that goes still has
// tool_choice none.
func TestGetAnthropicResponse_ARollbackLeavesTheToolsOff(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	api := &thinkingAPI{streams: [][]string{
		thinkingStep("look at v1", "toolu_a_1", frameAt("v1", 1, 1, 1)),
		thinkingCalls("now v2, twice", "toolu_b", frameAt("v2", 1, 1, 1), frameAt("v2", 2, 2, 1)),
		answer("Seen."),
	}}
	b := lookupBot(t, nil)
	b.anthropicClient = api.client(t)
	b.video.MaxLookups = 2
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
	var last requestView
	require.NoError(t, json.Unmarshal(api.body(t, 2), &last))
	assert.JSONEq(t, `{"type":"none"}`, string(last.ToolChoice), "the tools stay off")
	assert.NotContains(t, string(api.body(t, 2)), "toolu_b_1", "step 2 dropped")
	assert.Contains(t, logged.String(), "the call rolls back")
}
