package main

// I-27 (B2a r2 R2-F2): a call of a tool the bot does not have uses one of
// the turn's lookups (max_lookups), as a failed lookup does: README's "every
// call counts, a failed one too". Once the budget is used up it is refused
// for good, as before (R2-1), which turns the tools off for the next
// request, the call's last. Before, it counted against no budget, so a
// model that called an unknown tool every step ran to the step cap
// (maxToolSteps), not to max_lookups.

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A model that calls an unknown tool every step, max_lookups 2: its first
// two calls use the budget up, the tools on after each; its third is
// refused, and the request after it, the 4th, has tool_choice none; a
// response that asks for tools then ends the call. 4 requests, not the
// step cap's maxToolSteps+2.
func TestGetAnthropicResponse_AnUnknownToolEveryStepStopsAtMaxLookups(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var streams [][]string
	for i := range maxToolSteps + 2 {
		streams = append(streams, callsOf(fmt.Sprintf("toolu_u%d", i), "other_tool", `{}`))
	}
	stub := newAnthropicStub(t, append(streams, answer("never asked"))...)
	b := lookupBot(t, stub)
	b.video.MaxLookups = 2
	_ = captureErrors(t)
	tools := standInLookupTools(t)
	standInVideo(t, b, chatKey(42), 10)

	reply, _, err := askWithHistory(t, b, chatKey(42), "look")

	assert.EqualError(t, err, emptyStreamError("tool_use", "", 0, defaultMaxTokens).Error(), "nothing written: the usual empty reply")
	assert.Empty(t, reply)
	require.Len(t, stub.requestBetas(), 2+2, "max_lookups calls, the one refused, and the last request")
	for i := 1; i <= 2; i++ {
		assert.Empty(t, requestOf(t, stub, i).ToolChoice, "request %d: the tools on", i)
	}
	assert.JSONEq(t, `{"type":"none"}`, string(requestOf(t, stub, 3).ToolChoice), "the call past the budget refused: the tools off")
	for i := 1; i <= 3; i++ {
		results := toolResultsOf(t, stub, i)
		require.Len(t, results, 1)
		assert.True(t, results[0].IsError)
		assert.Equal(t, "unknown tool other_tool", results[0].text(), "request %d: the text as it was", i)
	}
	assert.Zero(t, tools.renders.Load())
}

// A mix, max_lookups 3, one call a step: a lookup, an unknown tool's call,
// a lookup (the three together use the budget up, the tools on), then an
// unknown tool's call, refused: the request after it, the 5th, has the
// tools off, and is the call's last. Two lookups ran.
func TestGetAnthropicResponse_LookupsAndUnknownCallsStopAtMaxLookupsTogether(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	streams := [][]string{callsOf("toolu_a", viewFramesToolName, frameAt("v1", 1, 1, 1)), callsOf("toolu_b", "other_tool", `{}`),
		callsOf("toolu_c", viewFramesToolName, frameAt("v1", 2, 2, 1)), callsOf("toolu_d", "other_tool", `{}`),
		callsOf("toolu_e", viewFramesToolName, frameAt("v1", 3, 3, 1)), callsOf("toolu_f", "other_tool", `{}`),
		callsOf("toolu_g", viewFramesToolName, frameAt("v1", 4, 4, 1))}
	stub := newAnthropicStub(t, append(streams, answer("never asked"))...)
	b := lookupBot(t, stub)
	b.video.MaxLookups = 3
	_ = captureErrors(t)
	tools := standInLookupTools(t)
	standInVideo(t, b, chatKey(42), 10)

	reply, _, err := askWithHistory(t, b, chatKey(42), "look")

	assert.EqualError(t, err, emptyStreamError("tool_use", "", 0, defaultMaxTokens).Error(), "nothing written: the usual empty reply")
	assert.Empty(t, reply)
	require.Len(t, stub.requestBetas(), 5, "three calls use the budget up, the 4th is refused, the 5th request is the last")
	for i := 1; i <= 3; i++ {
		assert.Empty(t, requestOf(t, stub, i).ToolChoice, "request %d: the tools on", i)
	}
	assert.Equal(t, "frame at 0:02.0, lookups left: 0", toolResultsOf(t, stub, 3)[0].text(), "the second lookup uses the budget up")
	assert.JSONEq(t, `{"type":"none"}`, string(requestOf(t, stub, 4).ToolChoice), "the unknown tool's call past the budget: the tools off")
	assert.Equal(t, "unknown tool other_tool", toolResultsOf(t, stub, 4)[0].text())
	assert.Equal(t, int32(2), tools.renders.Load(), "two lookups ran")
}
