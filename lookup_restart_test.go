package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// askAboutPhoto calls the model of b as conversation k's turn, one that
// read every message row of b (inTurnReadingAll), its history one user
// message holding a photo whose Files API file the API no longer has
// (file_dead) and question, its cache breakpoint marked, and returns its
// reply and the call's lookup record.
func askAboutPhoto(t *testing.T, b *Bot, k convKey, question string) (reply, record string, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(inTurnReadingAll(t.Context(), t, b), 60*time.Second)
	defer cancel()
	image := anthropic.BetaContentBlockParamUnion{OfImage: &anthropic.BetaImageBlockParam{
		Source: anthropic.BetaImageBlockParamSourceUnion{OfFile: &anthropic.BetaFileImageSourceParam{FileID: "file_dead"}}}}
	messages := []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(image, anthropic.NewBetaTextBlock(question))}
	markTrailingCacheBreakpoint(messages)
	reply, err = b.getAnthropicResponse(ctx, k, messages, false, "alice", "Alice", "", false, "en", 0,
		replySinks{onLookups: func(r string) { record = r }})
	return reply, record, err
}

// HC2-12 (Q13) and the rule for thinking blocks: a 404 for a file of the
// history (file_dead) on the request after a tool step whose response
// thought first. The self-heal takes the photo out of the history, which
// lies before the thinking block: the call restarts from the healed
// history without resumed, so the retry carries no edited prefix ahead of
// a thinking block, the API's check (thinkingAPI) takes it, and the turn
// answers. The lookup does not run again; it was never carried to the
// model, so the record leaves it out. The restart is logged, ids and
// counts alone. (With no thinking block held, the retry keeps the exchange
// as it went: TestGetAnthropicResponse_ASelfHealAfterALookupKeepsTheExchangeOnce.)
func TestGetAnthropicResponse_ASelfHealAheadOfAThinkingBlockRestartsTheCall(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	api := &thinkingAPI{dead: map[int]string{1: "file_dead"}, streams: [][]string{
		thinkingStep("look at v1", "toolu_a_1", frameAt("v1", 1, 1, 1)),
		nil,
		answer("Seen."),
	}}
	b := lookupBot(t, nil)
	b.anthropicClient = api.client(t)
	logged := captureInfoLocked(t)
	errs := captureErrors(t)
	tools := standInLookupTools(t)
	k := chatKey(42)
	standInVideo(t, b, k, 10)

	reply, record, err := askAboutPhoto(t, b, k, "what is at 0:01?")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 3, api.count())
	assert.Empty(t, api.refusals(), "no request refused by the thinking check")
	assert.Contains(t, string(api.body(t, 1)), "file_dead")
	assert.Contains(t, string(api.body(t, 1)), `"type":"thinking"`, "the failed request replayed the thinking block")
	retry := string(api.body(t, 2))
	assert.NotContains(t, retry, "file_dead")
	assert.Contains(t, retry, imageGoneText)
	assert.NotContains(t, retry, `"type":"thinking"`, "no thinking block replayed behind the edited history")
	assert.NotContains(t, retry, "toolu_a_1", "nor the exchange: the call restarted")
	assert.Equal(t, int32(1), tools.renders.Load(), "the lookup is not run again")
	assert.Empty(t, record, "its frame never reached the model")
	assert.Contains(t, errs.String(), "self-heal: replaced dead file_id file_dead")
	assert.Contains(t, errs.String(), "restarts from its healed history")
	assert.NotContains(t, errs.String()+logged.String(), "what is at", "no content in the log")
}

// HC2-12: the restart keeps the call's lookup budget spent. With
// max_lookups 2, the lookup before the restart still counts: the one after
// it leaves none ("lookups left: 0"); the next request keeps the tools on,
// since no lookup was refused (HC2-8). The record names the second alone,
// the one a request carried.
func TestGetAnthropicResponse_ARestartKeepsTheLookupBudgetSpent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	api := &thinkingAPI{dead: map[int]string{1: "file_dead"}, streams: [][]string{
		thinkingStep("look at v1", "toolu_a_1", frameAt("v1", 1, 1, 1)),
		nil,
		thinkingStep("again, at 2 s", "toolu_b_1", frameAt("v1", 2, 2, 1)),
		answer("Seen."),
	}}
	b := lookupBot(t, nil)
	b.anthropicClient = api.client(t)
	b.video.MaxLookups = 2
	_ = captureInfoLocked(t)
	_ = captureErrors(t)
	tools := standInLookupTools(t)
	k := chatKey(42)
	standInVideo(t, b, k, 10)

	reply, record, err := askAboutPhoto(t, b, k, "what is at 0:01?")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 4, api.count())
	assert.Empty(t, api.refusals())
	result, _ := api.result(t, 3, "toolu_b_1")
	assert.Equal(t, "frame at 0:02.0, lookups left: 0", result.text(), "the lookup before the restart still counts")
	var last requestView
	require.NoError(t, json.Unmarshal(api.body(t, 3), &last))
	assert.Empty(t, last.ToolChoice, "the budget used up, no lookup refused: tools on (HC2-8)")
	assert.Equal(t, int32(2), tools.renders.Load())
	assert.Equal(t, "v1 0:02.0 (1 frame)", record)
}

// HC2-12: the restart keeps the call's step count, so a call that restarts
// makes no more tool round trips than one that does not (maxToolSteps):
// two steps before the 404, then a model that never stops asking. Step 9
// is answered "no more lookups this turn" and the next request, the last,
// has tool_choice none: 11 requests in all, the refused one among them,
// as many as maxToolSteps+2 and the 404's.
func TestGetAnthropicResponse_ARestartKeepsTheStepCount(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	streams := [][]string{
		thinkingStep("step 1", "toolu_1_1", frameAt("v1", 0, 0, 1)),
		thinkingStep("step 2", "toolu_2_1", frameAt("v1", 1, 1, 1)),
		nil,
	}
	for i := 3; i <= 12; i++ {
		streams = append(streams, thinkingStep(fmt.Sprintf("step %d", i), fmt.Sprintf("toolu_%d_1", i), frameAt("v1", 2, 2, 1)))
	}
	api := &thinkingAPI{dead: map[int]string{2: "file_dead"}, streams: streams}
	b := lookupBot(t, nil)
	b.anthropicClient = api.client(t)
	b.video.MaxLookups = 20
	_ = captureInfoLocked(t)
	_ = captureErrors(t)
	standInLookupTools(t)
	k := chatKey(42)
	standInVideo(t, b, k, 10)

	_, _, _ = askAboutPhoto(t, b, k, "what is at 0:01?")

	require.Equal(t, maxToolSteps+2+1, api.count(), "the steps before the restart count")
	assert.Empty(t, api.refusals())
	var last requestView
	require.NoError(t, json.Unmarshal(api.body(t, maxToolSteps+2), &last))
	assert.JSONEq(t, `{"type":"none"}`, string(last.ToolChoice), "the step cap's last request")
	capped := 0
	for _, m := range last.Messages {
		for _, raw := range m.Content {
			if strings.Contains(string(raw), lookupNoMore) {
				capped++
			}
		}
	}
	assert.Equal(t, 1, capped, "step 9 answered with no more lookups")
}

// HC2-12 with a redacted_thinking block (scoped hc2b1 P1, adopted in R2-3):
// holdsThinking sees one too. A 404 of a history file after a step whose
// response held only a redacted_thinking block: the call restarts, so the
// retry carries no edited history ahead of the block, and answers.
func TestGetAnthropicResponse_ASelfHealAheadOfARedactedThinkingBlockRestartsTheCall(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	api := &thinkingAPI{dead: map[int]string{1: "file_dead"}, streams: [][]string{
		redactedStep("toolu_a_1", frameAt("v1", 1, 1, 1)),
		nil,
		answer("Seen."),
	}}
	b := lookupBot(t, nil)
	b.anthropicClient = api.client(t)
	_ = captureInfoLocked(t)
	errs := captureErrors(t)
	standInLookupTools(t)
	k := chatKey(42)
	standInVideo(t, b, k, 10)

	reply, record, err := askAboutPhoto(t, b, k, "what is at 0:01?")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 3, api.count())
	assert.Empty(t, api.refusals())
	assert.Contains(t, string(api.body(t, 1)), `"type":"redacted_thinking"`, "the failed request replayed the redacted block")
	retry := string(api.body(t, 2))
	assert.NotContains(t, retry, `"type":"redacted_thinking"`)
	assert.NotContains(t, retry, "toolu_a_1")
	assert.Empty(t, record)
	assert.Contains(t, errs.String(), "restarts from its healed history")
}

// HC2-12: a restart keeps in the record the lookups that a request the API
// accepted carried (forget(sent), not forget(0); scoped hc2b1 P2, adopted
// in R2-3), and drops the one only the refused request carried: step 1's
// lookup went in request 1, step 2's only in request 2, which a 404 of a
// history file refused.
func TestGetAnthropicResponse_ARestartKeepsTheCarriedLookupsInTheRecord(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	api := &thinkingAPI{dead: map[int]string{2: "file_dead"}, streams: [][]string{
		thinkingStep("look at 1 s", "toolu_a_1", frameAt("v1", 1, 1, 1)),
		thinkingStep("and 2 s", "toolu_b_1", frameAt("v1", 2, 2, 1)),
		nil,
		answer("Seen."),
	}}
	b := lookupBot(t, nil)
	b.anthropicClient = api.client(t)
	_ = captureInfoLocked(t)
	_ = captureErrors(t)
	tools := standInLookupTools(t)
	k := chatKey(42)
	standInVideo(t, b, k, 10)

	reply, record, err := askAboutPhoto(t, b, k, "what is at 0:01?")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 4, api.count())
	assert.Empty(t, api.refusals())
	assert.NotContains(t, string(api.body(t, 3)), "toolu_a_1")
	assert.Equal(t, int32(2), tools.renders.Load())
	assert.Equal(t, "v1 0:01.0 (1 frame)", record, "the lookup request 1 carried stays; the one only request 2 carried goes")
}

// R2-5 (scoped hc2b1 finding 4): a lookup whose result a restart left
// behind is in no request, so nothing is taken out of the call for it, and
// nothing is logged so. Step 1 looks at v1 (request 1 carries it), step 2
// at v2; request 2 is refused with a 404 of a history file, and as the
// responses think, the call restarts (HC2-12). Step 3, which does not
// think, looks at v2 again, and v1 dies as it renders: no "taken out of
// the call" line, as no request holds v1's frame (before, one was logged,
// "sent: true", for a frame in no request). The record names v1, which
// request 1 carried, and step 3's lookup.
func TestGetAnthropicResponse_AFrameARestartLeftBehindIsNotTakenOutAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	api := &thinkingAPI{dead: map[int]string{2: "file_dead"}, streams: [][]string{
		thinkingStep("look at v1", "toolu_a_1", frameAt("v1", 1, 1, 1)),
		thinkingStep("now v2", "toolu_b_1", frameAt("v2", 1, 1, 1)),
		nil,
		thinkingStep("", "toolu_c_1", frameAt("v2", 2, 2, 1)),
		answer("Seen."),
	}}
	b := lookupBot(t, nil)
	b.anthropicClient = api.client(t)
	logged := captureInfoLocked(t)
	errs := captureErrors(t)
	tools := standInLookupTools(t)
	k := shopChat
	b.getOrCreateChatMemory(k)
	v1, _ := standInVideo(t, b, k, 10)
	v2, _ := standInVideo(t, b, k, 11)
	renders := 0
	tools.set(nil, nil, func(_ context.Context, path string, _ sheetSpec) error {
		if path == v2.Path {
			if renders++; renders == 2 {
				b.buryMessages(k, []int{v1.TelegramMessageID})
			}
		}
		return nil
	})

	reply, record, err := askAboutPhoto(t, b, k, "look")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 5, api.count())
	assert.Empty(t, api.refusals())
	assert.Contains(t, errs.String(), "restarts from its healed history")
	assert.NotContains(t, string(api.body(t, 4)), "toolu_a_1", "v1's result was left behind by the restart")
	assert.NotContains(t, logged.String(), "taken out of the call")
	assert.Equal(t, "v1 0:01.0 (1 frame); v2 0:02.0 (1 frame)", record)
}
