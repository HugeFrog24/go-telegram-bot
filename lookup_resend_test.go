package main

import (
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
