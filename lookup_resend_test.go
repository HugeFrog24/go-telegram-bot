package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// resendsAsTheSDKDoes is the SDK's own resends, as NewBot's client keeps
// them (anthropicOptions sets none): a request is sent up to three times.
var resendsAsTheSDKDoes = option.WithMaxRetries(2)

// stamped is a request option that notes when each attempt of a request
// goes out, in order, ahead of every other middleware of the request's.
func stamped(at *[]time.Time, mu *sync.Mutex) option.RequestOption {
	return option.WithMiddleware(func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		mu.Lock()
		*at = append(*at, time.Now())
		mu.Unlock()
		return next(req)
	})
}

// B1R2-A (blind hc2b1 round 2, A; its probe R2P3, adopted): a resend
// checks again the frames it carries. Step 1 looks at v1 (no thinking
// block); request 1, carrying v1's frame, is answered 529 with a
// Retry-After-Ms, and v1 dies as it comes. The SDK waits as the API asks,
// then stops the resend before it goes (recheckOnResend): no request
// carries v1's frame after it died. The call goes round: request 2 holds
// v1's result without its image, and the turn answers. The record names
// nothing: no request the API accepted carried v1's frame. (Before B1R2-A
// the resend went out byte for byte as request 1 went, the frame in it.)
func TestGetAnthropicResponse_AResendNeverCarriesAFrameDeadSinceTheCheck(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const wait = 300 * time.Millisecond
	var b *Bot
	var v1 Video
	api := &thinkingAPI{
		streams: [][]string{thinkingStep("", "toolu_a_1", frameAt("v1", 1, 1, 1)), nil, answer("Seen.")},
		busy:    map[int]time.Duration{1: wait},
		hooks:   map[int]func(){1: func() { b.buryMessages(shopChat, []int{v1.TelegramMessageID}) }},
	}
	var mu sync.Mutex
	var at []time.Time
	b = lookupBot(t, nil)
	b.anthropicClient = api.client(t, resendsAsTheSDKDoes, stamped(&at, &mu))
	logged := captureInfoLocked(t)
	_ = captureErrors(t)
	standInLookupTools(t)
	b.getOrCreateChatMemory(shopChat)
	v1, _ = standInVideo(t, b, shopChat, 10)

	reply, record, err := askWithHistory(t, b, shopChat, "look")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 3, api.count(), "the resend never went")
	carried, _ := api.result(t, 1, "toolu_a_1")
	require.NotNil(t, carried.jpeg(t), "the refused request 1 carried v1's frame")
	again, _ := api.result(t, 2, "toolu_a_1")
	assert.Nil(t, again.jpeg(t), "the next request carries no frame of v1")
	require.Len(t, again.Content, 2)
	assert.Equal(t, "video v1 is no longer available", again.Content[1].Text)
	assert.Empty(t, record, "no accepted request carried v1's frame")
	assert.Equal(t, 1, strings.Count(logged.String(), "stopped before it went"))
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, at, 4, "request 1's resend began, and stopped before it went")
	assert.GreaterOrEqual(t, at[2].Sub(at[1]), wait, "the Retry-After wait honoured before the check")
}

// B1R2-A: a resend whose videos all live goes out as the SDK built it,
// byte for byte, and nothing is stopped.
func TestGetAnthropicResponse_AResendWithEveryVideoLiveGoesOutUnchanged(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	api := &thinkingAPI{
		streams: [][]string{thinkingStep("look at v1", "toolu_a_1", frameAt("v1", 1, 1, 1)), nil, answer("Seen.")},
		busy:    map[int]time.Duration{1: 20 * time.Millisecond},
	}
	b := lookupBot(t, nil)
	b.anthropicClient = api.client(t, resendsAsTheSDKDoes)
	logged := captureInfoLocked(t)
	_ = captureErrors(t)
	standInLookupTools(t)
	b.getOrCreateChatMemory(shopChat)
	standInVideo(t, b, shopChat, 10)

	reply, record, err := askWithHistory(t, b, shopChat, "look")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 3, api.count())
	assert.Equal(t, string(api.body(t, 1)), string(api.body(t, 2)), "the resend, unchanged")
	assert.Empty(t, api.refusals())
	assert.Equal(t, "v1 0:01.0 (1 frame)", record)
	assert.NotContains(t, logged.String(), "stopped before it went")
}

// B1R2-A: a request's first attempt is not checked again: the loop's check
// at its top is the one. A middleware of the client's, which runs ahead of
// the request's own, buries v1 just before request 1's first attempt
// goes: the attempt carries v1's frame, the API takes it, and nothing is
// stopped. That is the window that remains: the moment between a check and
// its attempt going out.
func TestGetAnthropicResponse_AFirstAttemptIsNeverCheckedAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var b *Bot
	var v1 Video
	api := &thinkingAPI{streams: [][]string{thinkingStep("", "toolu_a_1", frameAt("v1", 1, 1, 1)), answer("Seen.")}}
	attempts := 0
	bury := option.WithMiddleware(func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		if attempts++; attempts == 2 {
			b.buryMessages(shopChat, []int{v1.TelegramMessageID})
		}
		return next(req)
	})
	b = lookupBot(t, nil)
	b.anthropicClient = api.client(t, resendsAsTheSDKDoes, bury)
	logged := captureInfoLocked(t)
	_ = captureErrors(t)
	standInLookupTools(t)
	b.getOrCreateChatMemory(shopChat)
	v1, _ = standInVideo(t, b, shopChat, 10)

	reply, record, err := askWithHistory(t, b, shopChat, "look")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 2, api.count())
	carried, _ := api.result(t, 1, "toolu_a_1")
	assert.NotNil(t, carried.jpeg(t), "the first attempt went with v1's frame: not checked again")
	assert.Equal(t, "v1 0:01.0 (1 frame)", record)
	assert.NotContains(t, logged.String(), "stopped before it went")
}

// B1R2-A with B1R2-B: a video that dies during a resend's wait ahead of a
// thinking block. Each response thinks first; step 1 looks at v1, step 2 at
// v2; request 2 is answered 529, and v1 dies as it comes. The resend is
// stopped, and the loop's check then rolls the call back to step 1: request
// 3 holds step 1, v1's frame taken out, and not step 2. The stop counts as
// no tool step (the rollback's line counts 2), and the API refuses nothing.
func TestGetAnthropicResponse_AStopAheadOfAThinkingBlockIsFollowedByTheRollback(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var b *Bot
	var v1 Video
	api := &thinkingAPI{
		streams: [][]string{
			thinkingStep("look at v1", "toolu_a_1", frameAt("v1", 1, 1, 1)),
			thinkingStep("now v2", "toolu_b_1", frameAt("v2", 1, 1, 1)),
			nil,
			answer("Seen."),
		},
		busy:  map[int]time.Duration{2: 20 * time.Millisecond},
		hooks: map[int]func(){2: func() { b.buryMessages(shopChat, []int{v1.TelegramMessageID}) }},
	}
	b = lookupBot(t, nil)
	b.anthropicClient = api.client(t, resendsAsTheSDKDoes)
	logged := captureInfoLocked(t)
	_ = captureErrors(t)
	standInLookupTools(t)
	b.getOrCreateChatMemory(shopChat)
	v1, _ = standInVideo(t, b, shopChat, 10)
	standInVideo(t, b, shopChat, 11)

	reply, record, err := askWithHistory(t, b, shopChat, "look")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 4, api.count())
	assert.Empty(t, api.refusals())
	again, _ := api.result(t, 3, "toolu_a_1")
	assert.Nil(t, again.jpeg(t), "v1's frame taken out in step 1")
	assert.NotContains(t, string(api.body(t, 3)), "toolu_b_1", "step 2 dropped")
	assert.Equal(t, "v1 0:01.0 (1 frame)", record, "v2's frame went only in the refused request 2")
	assert.Equal(t, 1, strings.Count(logged.String(), "stopped before it went"))
	assert.Contains(t, logged.String(), "the call rolls back to the step of its lookup, 1 later tool step(s) and 0 paused response(s) dropped, 2 tool step(s) and 2 lookup(s) used kept")
}

// B1R2-A, the bound: a video that dies in every wait. Step 1 looks at v1, v2
// and v3; each of the next four requests is answered 529 at first, and as
// each of the first three comes, one more of the videos dies. Each resend is
// stopped and the next request rebuilt without that frame; the fourth's
// resend, its videos all gone, goes out as built and is answered. A call is
// stopped so at most once per successful lookup (three here), each stop
// followed by one rebuilt request with the SDK's resends of its own, and no
// stopped attempt goes out: six attempts in all.
func TestGetAnthropicResponse_AVideoDyingInEveryWaitStopsTheCallOncePerLookup(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var b *Bot
	var videos []Video
	kill := func(i int) func() {
		return func() { b.buryMessages(shopChat, []int{videos[i].TelegramMessageID}) }
	}
	wait := 20 * time.Millisecond
	api := &thinkingAPI{
		streams: [][]string{
			callsOf("toolu_a", viewFramesToolName, frameAt("v1", 1, 1, 1), frameAt("v2", 1, 1, 1), frameAt("v3", 1, 1, 1)),
			nil, nil, nil, nil,
			answer("Seen."),
		},
		busy:  map[int]time.Duration{1: wait, 2: wait, 3: wait, 4: wait},
		hooks: map[int]func(){1: kill(0), 2: kill(1), 3: kill(2)},
	}
	b = lookupBot(t, nil)
	b.anthropicClient = api.client(t, resendsAsTheSDKDoes)
	logged := captureInfoLocked(t)
	_ = captureErrors(t)
	tools := standInLookupTools(t)
	b.getOrCreateChatMemory(shopChat)
	for i := range 3 {
		v, _ := standInVideo(t, b, shopChat, 10+i)
		videos = append(videos, v)
	}

	reply, record, err := askWithHistory(t, b, shopChat, "look")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 6, api.count(), "one step, three stopped requests, the last one and its resend")
	stops := strings.Count(logged.String(), "stopped before it went")
	assert.Equal(t, 3, stops)
	assert.LessOrEqual(t, stops, int(tools.renders.Load()), "at most once per successful lookup")
	assert.Equal(t, string(api.body(t, 4)), string(api.body(t, 5)), "the last request's resend, unchanged")
	for r := 1; r < api.count(); r++ {
		for i, call := range []string{"toolu_a_1", "toolu_a_2", "toolu_a_3"} {
			res, _ := api.result(t, r, call)
			assert.Equal(t, r <= i+1, res.jpeg(t) != nil, "request %d, v%d's frame: only before v%d died", r, i+1, i+1)
		}
	}
	assert.Empty(t, record, "no accepted request carried a frame")
}

// B1R2-A: a video a check found no longer available stays so for the call
// (deadLookups), so the loop's own check after a stop never finds it live
// again: a call is stopped at most once for each of its lookups.
func TestDeadLookups_AVideoFoundDeadStaysDeadForTheCall(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureErrors(t)
	b := lookupBot(t, nil)
	v, _ := standInVideo(t, b, chatKey(42), 10)
	budget := b.newLookupBudget()
	budget.saw("toolu_1", v, "v1 0:01.0 (1 frame)")
	steps := [][]anthropic.BetaContentBlockParamUnion{{toolResult("toolu_1", "frame at 0:01.0", []byte{0xff, 0xd8}, false)}}
	require.Empty(t, b.deadLookups(chatKey(42), budget, steps), "live")

	expire(t, b, v)
	require.Equal(t, []deadLookup{{i: 0, at: 0}}, b.deadLookups(chatKey(42), budget, steps), "expired")
	require.NoError(t, b.db.Model(&Video{}).Where("id = ?", v.ID).UpdateColumn("expires_at", b.clock.Now().Add(time.Hour)).Error)
	live, err := b.lookupLive(chatKey(42), v)
	require.NoError(t, err)
	require.True(t, live, "its record would read live again")

	assert.Equal(t, []deadLookup{{i: 0, at: 0}}, b.deadLookups(chatKey(42), budget, steps), "dead once, dead for the call")
}

// R2-3 (scoped hc2b2a, points 3 and 8: its probe AResendAfterARollbackIs
// NotStoppedForADroppedStepsFrame, adopted): the request a rollback
// builds, resent by the SDK, is checked against the frames it holds, not
// against those of the steps the rollback dropped. v1 (step 1) and v2
// (step 2) die while step 3 renders; the call rolls back to step 1 (v2's
// lookup, carried and dead, is left in a dropped step). The request after
// it is answered 529: its resend goes out unchanged, not stopped, as no
// frame it holds died.
func TestGetAnthropicResponse_AResendAfterARollbackIsNotStoppedForADroppedStepsFrame(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var b *Bot
	videos := map[string]Video{}
	api := &thinkingAPI{
		streams: [][]string{
			thinkingStep("look at v1", "toolu_a_1", frameAt("v1", 1, 1, 1)),
			thinkingStep("now v2", "toolu_b_1", frameAt("v2", 1, 1, 1)),
			thinkingStep("", "toolu_c_1", frameAt("v3", 1, 1, 1)),
			nil,
			answer("Seen."),
		},
		busy: map[int]time.Duration{3: 20 * time.Millisecond},
	}
	b = lookupBot(t, nil)
	b.anthropicClient = api.client(t, resendsAsTheSDKDoes)
	logged := captureInfoLocked(t)
	_ = captureErrors(t)
	tools := standInLookupTools(t)
	b.getOrCreateChatMemory(shopChat)
	for i, ref := range []string{"v1", "v2", "v3"} {
		videos[ref], _ = standInVideo(t, b, shopChat, 10+i)
	}
	tools.set(nil, nil, func(_ context.Context, path string, _ sheetSpec) error {
		if path == videos["v3"].Path {
			b.buryMessages(shopChat, []int{videos["v1"].TelegramMessageID, videos["v2"].TelegramMessageID})
		}
		return nil
	})

	reply, record, err := askWithHistory(t, b, shopChat, "look")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 5, api.count(), "three steps, the rolled-back request refused 529, and its resend")
	assert.Empty(t, api.refusals())
	assert.Equal(t, string(api.body(t, 3)), string(api.body(t, 4)), "the resend, unchanged")
	assert.NotContains(t, logged.String(), "stopped before it went", "no frame the request holds died")
	assert.Equal(t, 1, strings.Count(logged.String(), "the call rolls back"))
	assert.Equal(t, "v1 0:01.0 (1 frame); v2 0:01.0 (1 frame)", record)
}

// R2-3 (scoped hc2b2a, points 8 and 11: its probe AStopAfterTheToolsWent
// OffKeepsThemOff, adopted): a stop after the tools went off. With
// max_lookups 1, step 1's second call is refused, so request 1 has
// tool_choice none; it is answered 529, v1 dies in the wait, the resend is
// stopped, and the request built again, which follows the step that
// turned the tools off too, still has them off and no breakpoint on its
// messages.
func TestGetAnthropicResponse_AStopAfterTheToolsWentOffKeepsThemOff(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var b *Bot
	var v1 Video
	api := &thinkingAPI{
		streams: [][]string{callsOf("toolu_a", viewFramesToolName, frameAt("v1", 1, 1, 1), frameAt("v1", 2, 2, 1)), nil, answer("Seen.")},
		busy:    map[int]time.Duration{1: 20 * time.Millisecond},
		hooks:   map[int]func(){1: func() { b.buryMessages(shopChat, []int{v1.TelegramMessageID}) }},
	}
	b = lookupBot(t, nil)
	b.anthropicClient = api.client(t, resendsAsTheSDKDoes)
	b.video.MaxLookups = 1
	logged := captureInfoLocked(t)
	_ = captureErrors(t)
	standInLookupTools(t)
	b.getOrCreateChatMemory(shopChat)
	v1, _ = standInVideo(t, b, shopChat, 10)

	reply, record, err := askWithHistory(t, b, shopChat, "look")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 3, api.count())
	for i := 1; i <= 2; i++ {
		var req requestView
		require.NoError(t, json.Unmarshal(api.body(t, i), &req))
		assert.JSONEq(t, `{"type":"none"}`, string(req.ToolChoice), "request %d: tools off", i)
		assert.Zero(t, cacheBreakpointsIn(t, api.body(t, i), "messages"), "request %d: no breakpoint on its messages", i)
	}
	carried, _ := api.result(t, 1, "toolu_a_1")
	require.NotNil(t, carried.jpeg(t))
	again, _ := api.result(t, 2, "toolu_a_1")
	assert.Nil(t, again.jpeg(t), "the rebuilt request carries no frame of v1")
	refused, _ := api.result(t, 2, "toolu_a_2")
	assert.Equal(t, fmt.Sprintf(lookupBudgetUsed, 1), refused.text())
	assert.Equal(t, 1, strings.Count(logged.String(), "stopped before it went"))
	assert.Empty(t, record, "no accepted request carried v1's frame")
}

// R2-3 (scoped hc2b2a, point 8: its probe AStopCountsAsNoHeal, adopted): a
// history with one file may be healed once (selfHealBound 1). A stopped
// resend comes first, then the file's 404: the heal is still allowed.
func TestGetAnthropicResponse_AStopCountsAsNoHeal(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var b *Bot
	var v1 Video
	api := &thinkingAPI{
		streams: [][]string{thinkingStep("", "toolu_a_1", frameAt("v1", 1, 1, 1)), nil, nil, answer("Seen.")},
		busy:    map[int]time.Duration{1: 20 * time.Millisecond},
		dead:    map[int]string{2: "file_dead"},
		hooks:   map[int]func(){1: func() { b.buryMessages(shopChat, []int{v1.TelegramMessageID}) }},
	}
	b = lookupBot(t, nil)
	b.anthropicClient = api.client(t, resendsAsTheSDKDoes)
	logged := captureInfoLocked(t)
	errs := captureErrors(t)
	standInLookupTools(t)
	b.getOrCreateChatMemory(shopChat)
	v1, _ = standInVideo(t, b, shopChat, 10)

	reply, _, err := askAboutPhoto(t, b, shopChat, "look")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 4, api.count(), "the step, the 529, the 404, the healed retry")
	assert.Equal(t, 1, strings.Count(logged.String(), "stopped before it went"))
	assert.Contains(t, errs.String(), "self-heal: replaced dead file_id file_dead")
	assert.Contains(t, errs.String(), "(attempt 1/1)")
}

// R2-3 (scoped hc2b2a, point 8: its probe AStopCountsAsNoPauseContinuation,
// adopted): after a stopped resend, the call may still continue a paused
// response five times (maxPauseTurnContinuations).
func TestGetAnthropicResponse_AStopCountsAsNoPauseContinuation(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var b *Bot
	var v1 Video
	streams := [][]string{thinkingStep("", "toolu_a_1", frameAt("v1", 1, 1, 1)), nil}
	for range maxPauseTurnContinuations {
		streams = append(streams, pausedStep(""))
	}
	api := &thinkingAPI{
		streams: append(streams, answer("Seen.")),
		busy:    map[int]time.Duration{1: 20 * time.Millisecond},
		hooks:   map[int]func(){1: func() { b.buryMessages(shopChat, []int{v1.TelegramMessageID}) }},
	}
	b = lookupBot(t, nil)
	b.anthropicClient = api.client(t, resendsAsTheSDKDoes)
	logged := captureInfoLocked(t)
	errs := captureErrors(t)
	standInLookupTools(t)
	b.getOrCreateChatMemory(shopChat)
	v1, _ = standInVideo(t, b, shopChat, 10)

	reply, _, err := askWithHistory(t, b, shopChat, "look")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 3+maxPauseTurnContinuations, api.count())
	assert.Equal(t, 1, strings.Count(logged.String(), "stopped before it went"))
	assert.NotContains(t, errs.String(), "pause_turn continuations exceeded")
}

// R2-3 (scoped hc2b2a, point 8: its probe ATurnCancelledInAResendsWait
// EndsTheCall, adopted): the turn is cancelled (a Stop, a /clear, a
// restart) as the SDK is about to wait for a resend, and a video the
// request carries died. The cancel wins: the SDK returns the caller's
// context error before the resend begins, nothing is stopped or built
// again, no request more goes, and the call ends with the context's error.
func TestGetAnthropicResponse_ATurnCancelledInAResendsWaitEndsTheCall(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var b *Bot
	var v1 Video
	var cancel context.CancelFunc
	api := &thinkingAPI{
		streams: [][]string{thinkingStep("", "toolu_a_1", frameAt("v1", 1, 1, 1)), nil, answer("never asked")},
		busy:    map[int]time.Duration{1: 200 * time.Millisecond},
	}
	answered := 0
	cancelTurn := option.WithMiddleware(func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		res, err := next(req)
		if answered++; answered == 2 { // request 1's first attempt, answered 529
			b.buryMessages(shopChat, []int{v1.TelegramMessageID})
			cancel()
		}
		return res, err
	})
	b = lookupBot(t, nil)
	b.anthropicClient = api.client(t, resendsAsTheSDKDoes, cancelTurn)
	logged := captureInfoLocked(t)
	_ = captureErrors(t)
	standInLookupTools(t)
	b.getOrCreateChatMemory(shopChat)
	v1, _ = standInVideo(t, b, shopChat, 10)
	var ctx context.Context
	ctx, cancel = context.WithCancel(inTurnReadingAll(t.Context(), t, b))
	defer cancel()
	messages := []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock("look"))}
	markTrailingCacheBreakpoint(messages)
	record := "unset"
	began := time.Now()

	reply, err := b.getAnthropicResponse(ctx, shopChat, messages, false, "alice", "Alice", "", false, "en", 0,
		replySinks{onLookups: func(r string) { record = r }})

	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled, "the call's error is the cancel's")
	assert.Empty(t, reply)
	assert.Equal(t, 2, api.count(), "no resend, no request built again")
	assert.NotContains(t, logged.String(), "stopped before it went")
	assert.Empty(t, record, "no accepted request carried v1's frame")
	assert.Less(t, time.Since(began), 10*time.Second)
}
