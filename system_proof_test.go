package main

// HC2-1: the system-message proof per model. A 400 to a request holding a
// role:"system" message falls back to the records in their replies only
// when the model is not proven (no request to it holding one was accepted
// since the process started, the call's own included) and a canary to it
// is refused with a 400 too; the switch that follows a retry accepted is
// the model's alone. Every test runs against the stand-in model (srStub),
// never the API.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The 400s of the reviews' probes: a request just past the context window
// (blind t7r4 B1, B2), an image the API takes too big (scoped t7r4 P1),
// and the preserved-thinking check's refusal of an edited prefix (P1).
var (
	promptTooLong = srRefusal{status: http.StatusBadRequest,
		body: `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 200017 tokens > 200000 maximum"}}`}
	imageTooBig = srRefusal{status: http.StatusBadRequest,
		body: `{"type":"error","error":{"type":"invalid_request_error","message":"messages.5.content.0.content.0.image.source.base64: image exceeds 5 MB maximum: 5300000 bytes > 5242880 bytes"}}`}
	thinkingCheck = srRefusal{status: http.StatusBadRequest,
		body: `{"type":"error","error":{"type":"invalid_request_error","message":"messages.3.content.0: Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block. The block is bound to a different conversation."}}`}
)

// proofTurns sends b each of questions in the owner's private chat, one
// turn after the other.
func proofTurns(t *testing.T, b *Bot, first int, questions ...string) {
	t.Helper()
	for i, q := range questions {
		b.handleUpdate(context.Background(), nil, directText(first+i, owner, q))
		waitAllIdle(t, b)
	}
}

// lastSent is the last message the bot sent.
func lastSent(t *testing.T, sends *sendStub) string {
	t.Helper()
	_, sent := sends.snapshot()
	require.NotEmpty(t, sent)
	return sent[len(sent)-1]
}

// The scoped t7r4 review's P1, adopted (F1): a 400 later in a call, after a
// tool round trip whose response holds a thinking block, on a request that
// holds a system message the API took earlier in the same call. The model
// is proven by then, so there is no canary and no fallback, which would
// have rewritten the history ahead of the thinking block: the turn fails
// with its own 400, the owner in his private chat sees that one, and
// nothing switches. Whether a fallback retry would have been refused (a)
// or accepted (b) no longer matters: none is sent. (b) goes on: the next
// turn's request holds the record as a system message again.
func TestSystemProof_P1_AMidCallRefusalAfterAnAcceptedRequestFailsTheTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name  string
		retry srRefusal // what a fallback retry, request 4, would get
	}{
		{"a: a retry would be refused by the thinking check", thinkingCheck},
		{"b: a retry would be accepted", srRefusal{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			k := chatKey(ownerChat)
			refuse := map[int]srRefusal{3: imageTooBig}
			if c.retry.status != 0 {
				refuse[4] = c.retry
			}
			s := &srStub{hold: -1, refuse: refuse, streams: [][]string{
				// turn 1: a lookup, then the answer: a reply with a record
				callsOf("a", viewFramesToolName, frameAt("v1", 1, 1, 1)), answer("A cat."),
				// turn 2: request 2 (the record a system message) accepted,
				// thinking then a lookup; request 3 (the same history and
				// the exchange) refused, unrelated
				evStream(evThinkingBlock(0, "look again at 2 s"), evToolUseBlock(1, "b_1", viewFramesToolName, frameAt("v1", 2, 2, 1)), evMessageEnd("tool_use")),
				nil,
				// turn 3
				answer("Again."),
			}}
			b, _ := srBot(t, k, s)
			b.useModel(anthropic.ModelClaudeSonnet5_5)
			errs := captureErrorsLocked(t)
			sends := installSends(b.tgBot.(*MockTelegramClient), nil)
			proofTurns(t, b, 57, "what is in v1?", "and at 2 s?")

			require.Equal(t, 4, s.requests(), "turn 2: the accepted request and the refused one, no fallback retry")
			assert.Zero(t, s.canaryCount(), "the call proved the model: no canary")
			assert.Contains(t, s.body(2), `"role":"system"`, "the call's first request held the record as a system message, and was accepted")
			assert.Contains(t, s.body(3), `"role":"system"`)
			assert.True(t, b.proofs.isProven(anthropic.ModelClaudeSonnet5_5))
			assert.False(t, b.proofs.isSwitched(anthropic.ModelClaudeSonnet5_5))
			assert.Zero(t, fallbackLogged(errs.String()))
			assert.Zero(t, switchLogged(errs.String()))
			assert.Contains(t, errs.String(), "claude-sonnet-5-5 took one since the process started, so the refusal is the request's own: no fallback")
			_, sent := sends.snapshot()
			require.Len(t, sent, 2)
			assert.Contains(t, sent[1], "image exceeds", "the error reply reports the 400 that failed the call")
			assert.NotContains(t, sent[1], "bound to a different conversation")
			if c.retry.status != 0 {
				return
			}
			proofTurns(t, b, 59, "again")
			require.Equal(t, 5, s.requests())
			assert.Contains(t, s.body(4), systemJSON(shownBefore("v1 0:01.0 (1 frame)")), "not switched: the record is a system message")
			assert.NotContains(t, s.body(4), "[frames you looked at this turn")
			assert.Equal(t, "Again.", lastSent(t, sends))
		})
	}
}

// Blind t7r4 B1: a 400 that has nothing to do with the system role (the
// window), on a later request of a call whose first request, holding the
// same system message, the API accepted: no canary, no fallback, no
// switch; the turn fails with its own error.
func TestSystemProof_B1_AMidCall400NeverFallsBack(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	k := chatKey(ownerChat)
	s := &srStub{hold: -1, refuse: map[int]srRefusal{3: promptTooLong}, streams: [][]string{
		callsOf("a", viewFramesToolName, frameAt("v1", 1, 1, 1)), answer("A cat."),
		callsOf("b", viewFramesToolName, frameAt("v1", 2, 2, 1)), nil, answer("A dog."),
	}}
	b, _ := srBot(t, k, s)
	b.useModel(anthropic.ModelClaudeSonnet5_5)
	errs := captureErrorsLocked(t)
	sends := installSends(b.tgBot.(*MockTelegramClient), nil)
	proofTurns(t, b, 57, "what is in v1?", "and at 2 s?")

	require.Equal(t, 4, s.requests(), "no fallback retry")
	assert.Zero(t, s.canaryCount())
	assert.Contains(t, s.body(2), `"role":"system"`, "turn 2's first request held the record as a system message")
	assert.Contains(t, s.body(3), `"role":"system"`, "the refused tool round trip held it too")
	assert.False(t, b.proofs.isSwitched(anthropic.ModelClaudeSonnet5_5))
	assert.Zero(t, fallbackLogged(errs.String()))
	assert.Contains(t, lastSent(t, sends), "prompt is too long")
}

// Blind t7r4 B2: a request just past the context window in the system form
// (which the in-reply form, a few bytes shorter, would pass), on a model no
// request has proven yet: the canary, which holds nothing of the chat's, is
// accepted, so the model is proven and the turn fails with its own 400:
// no fallback, no switch, and every model, this one included, still places
// records as system messages, in this chat and another.
func TestSystemProof_B2_AWindowMarginRefusalSwitchesNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	k := chatKey(ownerChat)
	s := &srStub{hold: -1, refuse: map[int]srRefusal{2: promptTooLong}, streams: [][]string{
		callsOf("a", viewFramesToolName, frameAt("v1", 1, 1, 1)), answer("A cat."), nil, answer("Again."),
	}}
	b, _ := srBot(t, k, s)
	b.useModel(anthropic.ModelClaudeSonnet5_5)
	errs := captureErrorsLocked(t)
	sends := installSends(b.tgBot.(*MockTelegramClient), nil)
	proofTurns(t, b, 57, "what is in v1?", strings.Repeat("x", 3000))

	require.Equal(t, 3, s.requests(), "the refused request alone: no fallback retry")
	assert.Equal(t, 1, s.canaryCount(), "one canary, accepted")
	assert.True(t, b.proofs.isProven(anthropic.ModelClaudeSonnet5_5), "the canary proved the model")
	assert.False(t, b.proofs.isSwitched(anthropic.ModelClaudeSonnet5_5))
	assert.Zero(t, fallbackLogged(errs.String()))
	assert.Contains(t, errs.String(), "the canary to claude-sonnet-5-5 took one, so the refusal is the request's own: no fallback")
	assert.Contains(t, lastSent(t, sends), "prompt is too long")

	other := b.buildContextMessages([]Message{
		b.createMessage(chatKey(999), 999, "someone", "user", "hi", true),
		func() Message {
			r := b.createMessage(chatKey(999), 0, "", "assistant", "hello", false)
			r.LookupNote = "v7 0:03.0 (1 frame)"
			return r
		}(),
		b.createMessage(chatKey(999), 999, "someone", "user", "and?", true),
	})
	for _, model := range []string{anthropic.ModelClaudeSonnet5_5, anthropic.ModelClaudeOpus5_5} {
		placed := b.placeRecords(model, other)
		require.Len(t, placed, 4, model)
		assert.NotNil(t, placed[1].OfSystem, "another chat on %s: the record still a system message", model)
	}
	proofTurns(t, b, 59, "again")
	require.Equal(t, 4, s.requests())
	assert.Contains(t, s.body(3), systemJSON(shownBefore("v1 0:01.0 (1 frame)")))
	assert.Equal(t, 1, s.canaryCount(), "a proven model: no canary more")
}

// Blind t7r4 B4: an input the API refuses with a 400 (an image it cannot
// process) stays in the window while a record sits as a system message:
// the first such turn costs the refused request and one canary, which
// proves the model; every later one the refused request alone. Before
// HC2-1 each cost two requests, 8 for these 4 turns.
func TestSystemProof_B4_AFailingInputCostsOneRequestATurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	k := chatKey(ownerChat)
	bad := refusalOf("messages.0.content.0.image.source: Could not process image")
	refuse := map[int]srRefusal{}
	for i := 2; i < 20; i++ {
		refuse[i] = bad
	}
	s := &srStub{hold: -1, refuse: refuse, streams: [][]string{
		callsOf("a", viewFramesToolName, frameAt("v1", 1, 1, 1)), answer("A cat."), nil,
	}}
	b, _ := srBot(t, k, s)
	b.useModel(anthropic.ModelClaudeSonnet5_5)
	_ = captureErrorsLocked(t)
	sends := installSends(b.tgBot.(*MockTelegramClient), nil)
	proofTurns(t, b, 57, "what is in v1?", "a", "b", "c")

	assert.Equal(t, 2+3, s.requests(), "one request a failing turn")
	assert.Equal(t, 1, s.canaryCount(), "one canary, on the first")
	assert.False(t, b.proofs.isSwitched(anthropic.ModelClaudeSonnet5_5))
	assert.Contains(t, lastSent(t, sends), "Could not process image")
}

// HC2-1 ruling 3: the canary's outcomes, on a model no request has proven,
// after a 400 unrelated to the system role. Accepted: the model is proven,
// and the turn fails with its own 400. Refused with a 400: today's path,
// the retry with the records in their replies, which is accepted, and the
// model switches (the log line names it and what was proven). Any other
// failure (a 500, a 429, an overload, a timeout): no fallback, no switch,
// nothing learned of the model; the canary backs off (I-26), so the next
// such 400 within canaryBackOff sends none and gets no fallback either.
func TestSystemProof_TheCanarysOutcomes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	unrelated := refusalOf("an unrelated refusal")
	failed := func(name string) []string {
		return []string{name, "the canary to claude-sonnet-5-5 failed ("}
	}
	for _, c := range []struct {
		name     string
		canary   srRefusal
		timeout  bool
		proven   bool
		switched bool
		logs     []string
	}{
		{"accepted", srRefusal{}, false, true, false,
			[]string{"the canary to claude-sonnet-5-5 took one, so the refusal is the request's own: no fallback"}},
		{"refused with a 400", refusalOf("role 'system' is not supported on this model"), false, false, true,
			[]string{"the canary to claude-sonnet-5-5 was refused too (", "retrying once with the records in their replies",
				"model claude-sonnet-5-5 refused a role:\"system\" message in the canary, then took the retry with the records in their replies (chat ",
				"claude-sonnet-5-5's frame lookup records go in their replies until the process restarts; other models are unchanged"}},
		{"a 500", srRefusal{status: http.StatusInternalServerError,
			body: `{"type":"error","error":{"type":"api_error","message":"Internal server error"}}`}, false, false, false, failed("500")},
		{"a 429", srRefusal{status: http.StatusTooManyRequests, header: map[string]string{"retry-after": "1"},
			body: `{"type":"error","error":{"type":"rate_limit_error","message":"Number of requests has exceeded your rate limit"}}`}, false, false, false, failed("429")},
		{"an overload", srRefusal{status: 529,
			body: `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`}, false, false, false, failed("529")},
		{"a timeout", srRefusal{}, true, false, false, failed("deadline exceeded")},
	} {
		t.Run(c.name, func(t *testing.T) {
			k := chatKey(ownerChat)
			s := &srStub{hold: -1, canary: c.canary, refuse: map[int]srRefusal{2: unrelated}, streams: [][]string{
				callsOf("a", viewFramesToolName, frameAt("v1", 1, 1, 1)), answer("A cat."), nil, answer("Bye."),
			}}
			if c.timeout {
				s.canaryHold = make(chan struct{})
				t.Cleanup(func() { close(s.canaryHold) })
			}
			b, _ := srBot(t, k, s)
			b.useModel(anthropic.ModelClaudeSonnet5_5)
			if c.timeout {
				b.proofs.timeout = 300 * time.Millisecond
			}
			errs := captureErrorsLocked(t)
			sends := installSends(b.tgBot.(*MockTelegramClient), nil)
			proofTurns(t, b, 57, "what is in v1?", "bye")

			require.Equal(t, 1, s.canaryCount())
			assert.JSONEq(t, `{"max_tokens":1,"model":"claude-sonnet-5-5","stream":true,"messages":[`+
				`{"content":[{"text":"Hello.","type":"text"}],"role":"user"},`+
				`{"content":[{"text":`+jsonString(canarySystemText)+`,"type":"text"}],"role":"system"},`+
				`{"content":[{"text":"Hello.","type":"text"}],"role":"assistant"},`+
				`{"content":[{"text":"One word, please.","type":"text"}],"role":"user"}]}`, string(s.canaries[0]),
				"[user, system, assistant, user], max_tokens 1, nothing else: no tools, no system prompt, nothing of the chat's")
			assert.Equal(t, c.proven, b.proofs.isProven(anthropic.ModelClaudeSonnet5_5), "proven")
			assert.Equal(t, c.switched, b.proofs.isSwitched(anthropic.ModelClaudeSonnet5_5), "switched")
			for _, line := range c.logs {
				assert.Contains(t, errs.String(), line)
			}
			if c.switched {
				require.Equal(t, 4, s.requests(), "the refused request and the retry")
				assert.NotContains(t, s.body(3), `"role":"system"`)
				assert.Equal(t, 1, switchLogged(errs.String()))
				assert.Equal(t, "Bye.", lastSent(t, sends))
				return
			}
			require.Equal(t, 3, s.requests(), "the refused request alone: no fallback retry")
			assert.Zero(t, fallbackLogged(errs.String()))
			assert.Zero(t, switchLogged(errs.String()))
			assert.Contains(t, lastSent(t, sends), "an unrelated refusal", "the turn fails with its own 400")
			assert.NotContains(t, lastSent(t, sends), "Overloaded")

			s.mu.Lock()
			s.refuse[3] = unrelated
			s.mu.Unlock()
			proofTurns(t, b, 59, "again")
			require.Equal(t, 4, s.requests(), "no fallback retry")
			assert.Equal(t, 1, s.canaryCount(), "a proven model: none; a failed canary's back-off: none")
			assert.Zero(t, fallbackLogged(errs.String()))
		})
	}
}

// HC2-1 ruling 2: a model a request proved, holding a system message, is
// never sent a canary, nor falls back, for the rest of the process: here
// the next turn's first request, refused.
func TestSystemProof_AProvenModelNeverSendsACanary(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	k := chatKey(ownerChat)
	s := &srStub{hold: -1, canary: refusalOf("never sent"), refuse: map[int]srRefusal{3: refusalOf("a refusal of its own")}, streams: [][]string{
		callsOf("a", viewFramesToolName, frameAt("v1", 1, 1, 1)), answer("A cat."), answer("Bye."), nil,
	}}
	b, _ := srBot(t, k, s)
	b.useModel(anthropic.ModelClaudeSonnet5_5)
	errs := captureErrorsLocked(t)
	sends := installSends(b.tgBot.(*MockTelegramClient), nil)
	proofTurns(t, b, 57, "what is in v1?", "bye")
	require.Equal(t, 3, s.requests())
	assert.Contains(t, s.body(2), `"role":"system"`)
	require.True(t, b.proofs.isProven(anthropic.ModelClaudeSonnet5_5), "turn 2's request held a system message and was accepted")

	proofTurns(t, b, 59, "again")
	require.Equal(t, 4, s.requests(), "no fallback retry")
	assert.Contains(t, s.body(3), `"role":"system"`)
	assert.Zero(t, s.canaryCount(), "no canary")
	assert.False(t, b.proofs.isSwitched(anthropic.ModelClaudeSonnet5_5))
	assert.Zero(t, fallbackLogged(errs.String()))
	assert.Contains(t, lastSent(t, sends), "a refusal of its own")
}

// HC2-1 ruling 4: the switch is the model's. Claude Sonnet 5.5's canary
// refused and its retry accepted switch Sonnet 5.5 alone: the next turn,
// on Claude Opus 5.5, shows the record as a system message, and the
// switch's log line names Sonnet 5.5.
func TestSystemProof_TheSwitchIsPerModel(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	k := chatKey(ownerChat)
	s := &srStub{hold: -1, canary: refusalOf("refused"), refuse: map[int]srRefusal{2: refusalOf("refused")}, streams: [][]string{
		callsOf("a", viewFramesToolName, frameAt("v1", 1, 1, 1)), answer("A cat."), nil, answer("Bye."), answer("Again."), answer("Once more."),
	}}
	b, _ := srBot(t, k, s)
	b.useModel(anthropic.ModelClaudeSonnet5_5)
	errs := captureErrorsLocked(t)
	sends := installSends(b.tgBot.(*MockTelegramClient), nil)
	proofTurns(t, b, 57, "what is in v1?", "bye")
	require.Equal(t, 4, s.requests())
	require.True(t, b.proofs.isSwitched(anthropic.ModelClaudeSonnet5_5))
	assert.Equal(t, 1, switchLogged(errs.String()))
	assert.Contains(t, errs.String(), "model claude-sonnet-5-5 refused")

	b.useModel(anthropic.ModelClaudeOpus5_5)
	proofTurns(t, b, 59, "again")
	require.Equal(t, 5, s.requests())
	assert.Contains(t, s.body(4), `"model":"claude-opus-5-5"`)
	assert.Contains(t, s.body(4), systemJSON(shownBefore("v1 0:01.0 (1 frame)")), "Opus 5.5 is not switched")
	assert.False(t, b.proofs.isSwitched(anthropic.ModelClaudeOpus5_5))
	assert.True(t, b.proofs.isProven(anthropic.ModelClaudeOpus5_5))

	b.useModel(anthropic.ModelClaudeSonnet5_5)
	proofTurns(t, b, 60, "once more")
	require.Equal(t, 6, s.requests())
	assert.NotContains(t, s.body(5), `"role":"system"`, "Sonnet 5.5 still is")
	assert.Equal(t, 1, s.canaryCount())
	_, sent := sends.snapshot()
	assert.Equal(t, []string{"A cat.", "Bye.", "Again.", "Once more."}, sent)
}

// HC2-1 ruling 3, the cap: one canary a model at a time, per bot (R3-1:
// another bot's 400 sends its own, AnotherBotsCanaryInFlightIsNotWaitedFor).
// Two calls of one bot refused at once both wait for its one canary in
// flight; a third call, which ends
// while it waits (a Stop), fails its turn at once, the canary going on.
// Once the canary is accepted, the two fail with their own errors, and
// nothing falls back.
func TestSystemProof_OneCanaryAModelAtATime(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	k := chatKey(ownerChat)
	refused := refusalOf("refused on its own")
	s := &srStub{hold: -1, canaryHold: make(chan struct{}), refuse: map[int]srRefusal{0: refused, 1: refused, 2: refused}, streams: [][]string{nil}}
	b, _ := srBot(t, k, s)
	b.useModel(anthropic.ModelClaudeSonnet5_5)
	errs := captureErrorsLocked(t)
	reply := b.createMessage(k, 0, "", "assistant", "A cat.", false)
	reply.LookupNote = recordOf("v1 0:01.0 (1 frame)")
	messages := b.buildContextMessages([]Message{b.createMessage(k, owner.ID, "owner", "user", "look", true), reply,
		b.createMessage(k, owner.ID, "owner", "user", "and?", true)})

	type result struct {
		reply string
		err   error
	}
	call := func(ctx context.Context) <-chan result {
		done := make(chan result, 1)
		go func() {
			got, err := b.getAnthropicResponse(ctx, k, messages, false, "owner", "", "", false, "en", 0, replySinks{})
			done <- result{got, err}
		}()
		return done
	}
	waitFor := func(requests, canaries int) {
		require.Eventually(t, func() bool { return s.requests() == requests && s.canaryCount() == canaries },
			5*time.Second, 10*time.Millisecond, "%d requests, %d canaries", requests, canaries)
	}
	first, second := call(t.Context()), call(t.Context())
	waitFor(2, 1)
	stopped, stop := context.WithCancel(t.Context())
	third := call(stopped)
	waitFor(3, 1)
	time.Sleep(300 * time.Millisecond)
	assert.Equal(t, 1, s.canaryCount(), "one canary in flight for the model")
	stop()
	select {
	case r := <-third:
		require.Error(t, r.err, "the call that ended while it waited fails")
	case <-time.After(5 * time.Second):
		t.Fatal("the stopped call still waits for the canary")
	}
	assert.Contains(t, errs.String(), "the call ended before the canary to claude-sonnet-5-5 came back: no fallback")

	close(s.canaryHold)
	for _, done := range []<-chan result{first, second} {
		select {
		case r := <-done:
			require.Error(t, r.err)
			assert.Contains(t, r.err.Error(), "refused on its own", "the call's own error")
		case <-time.After(10 * time.Second):
			t.Fatal("a call still waits for the canary")
		}
	}
	assert.Equal(t, 3, s.requests(), "no fallback retry")
	assert.Equal(t, 1, s.canaryCount())
	assert.True(t, b.proofs.isProven(anthropic.ModelClaudeSonnet5_5))
	assert.Equal(t, 2, strings.Count(errs.String(), "the canary to claude-sonnet-5-5 took one"))
}

// The proofs are the process's: the bots main runs (processBots.newBot)
// share one, so a model one bot's call proved is proven for the other.
func TestSystemProof_TheBotsMainMakesShareTheProofs(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	template, _ := setupBotForTest(t, 123)
	shared := newProcessBots(nil, configsNotRun{})
	var bots []*Bot
	for _, id := range []string{"proof-a", "proof-b"} {
		cfg := template.config
		cfg.ID = id
		b, err := shared.newBot(context.Background(), template.db, cfg, template.clock, template.tgBot)
		require.NoError(t, err)
		bots = append(bots, b)
	}
	require.Same(t, bots[0].proofs, bots[1].proofs)
	require.NotSame(t, template.proofs, bots[0].proofs, "a bot made alone has its own")
	bots[0].proofs.prove(anthropic.ModelClaudeOpus5_5)
	assert.True(t, bots[1].proofs.isProven(anthropic.ModelClaudeOpus5_5))
	assert.False(t, template.proofs.isProven(anthropic.ModelClaudeOpus5_5))
}

// canaryCall runs one call of b on messages of k in a goroutine: its
// result comes on the channel it returns.
type canaryCallResult struct {
	reply string
	err   error
}

func canaryCall(ctx context.Context, b *Bot, k convKey, messages []anthropic.BetaMessageParam) <-chan canaryCallResult {
	done := make(chan canaryCallResult, 1)
	go func() {
		got, err := b.getAnthropicResponse(ctx, k, messages, false, "owner", "", "", false, "en", 0, replySinks{})
		done <- canaryCallResult{got, err}
	}()
	return done
}

// recordHistory is a history of k whose reply holds a record of frame
// lookups, so its request holds a role:"system" message: a question, the
// reply, and question.
func recordHistory(b *Bot, k convKey, question string) []anthropic.BetaMessageParam {
	reply := b.createMessage(k, 0, "", "assistant", "A cat.", false)
	reply.LookupNote = recordOf("v1 0:01.0 (1 frame)")
	return b.buildContextMessages([]Message{b.createMessage(k, owner.ID, "owner", "user", "look", true), reply,
		b.createMessage(k, owner.ID, "owner", "user", question, true)})
}

// awaitCall is the result of a call, which must come within limit.
func awaitCall(t *testing.T, done <-chan canaryCallResult, limit time.Duration, name string) canaryCallResult {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(limit):
		t.Fatalf("%s: no result within %v", name, limit)
	}
	return canaryCallResult{}
}

// Round 2 (blind #3, scoped F9, SP2): the canary is no call's. The call
// that started it, in one chat, is stopped while it is in flight: that call
// returns at once, and the canary goes on, so a call waiting on it in
// another chat gets its outcome, refused, and falls back: its retry with
// the records in their replies is accepted, and the model is switched.
func TestSystemProof_AStoppedStarterLeavesTheCanaryToItsWaiters(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	k, other := chatKey(ownerChat), chatKey(groupChatID)
	refused := refusalOf("refused on its own")
	s := &srStub{hold: -1, canaryHold: make(chan struct{}), canary: refusalOf("role 'system' is not supported on this model"),
		refuse: map[int]srRefusal{0: refused, 1: refused}, streams: [][]string{nil, nil, answer("Fell back.")}}
	b, _ := srBot(t, k, s)
	b.useModel(anthropic.ModelClaudeSonnet5_5)
	errs := captureErrorsLocked(t)

	starterCtx, stopStarter := context.WithCancel(t.Context())
	starter := canaryCall(starterCtx, b, k, recordHistory(b, k, "and?"))
	require.Eventually(t, func() bool { return s.requests() == 1 && s.canaryCount() == 1 }, 5*time.Second, 10*time.Millisecond)
	waiter := canaryCall(t.Context(), b, other, recordHistory(b, other, "and then?"))
	require.Eventually(t, func() bool { return s.requests() == 2 }, 5*time.Second, 10*time.Millisecond)
	time.Sleep(200 * time.Millisecond) // the waiter is waiting on the canary
	stopStarter()
	r := awaitCall(t, starter, 2*time.Second, "the stopped starter")
	require.Error(t, r.err, "the stopped starter fails its own call")
	assert.Contains(t, errs.String(), fmt.Sprintf("(chat %v): ", k))
	assert.Contains(t, errs.String(), "the call ended before the canary to claude-sonnet-5-5 came back: no fallback")

	close(s.canaryHold)
	w := awaitCall(t, waiter, 10*time.Second, "the waiter")
	require.NoError(t, w.err)
	assert.Equal(t, "Fell back.", w.reply)
	assert.Equal(t, 1, s.canaryCount(), "one canary")
	require.Equal(t, 3, s.requests(), "the two refused requests and the waiter's retry")
	assert.NotContains(t, s.body(2), `"role":"system"`, "the retry shows the record in its reply")
	assert.True(t, b.proofs.isSwitched(anthropic.ModelClaudeSonnet5_5))
	assert.NotContains(t, errs.String(), "the canary to claude-sonnet-5-5 failed (")
	assert.Contains(t, errs.String(), fmt.Sprintf("(chat %v): ", other))
}

// Round 2 (scoped F9): a panic in the canary's send (here the test hook,
// beforeCanary, panics once) is recovered and logged, the process going
// on; the canary settles as failed, so neither call waiting on it hangs,
// and neither falls back; once its back-off is over (I-26), the next 400
// sends a new canary, which the model accepts.
func TestSystemProof_APanickingCanarySettlesAsFailed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	k, other := chatKey(ownerChat), chatKey(groupChatID)
	refused := refusalOf("refused on its own")
	s := &srStub{hold: -1, refuse: map[int]srRefusal{0: refused, 1: refused, 2: refused}, streams: [][]string{nil}}
	b, _ := srBot(t, k, s)
	b.useModel(anthropic.ModelClaudeSonnet5_5)
	errs := captureErrorsLocked(t)
	clock := moveProofsClock(b.proofs)
	release := make(chan struct{})
	var canaries atomic.Int32
	b.proofs.beforeCanary = func() {
		if canaries.Add(1) == 1 {
			<-release
			panic("a canary that panics")
		}
	}

	first := canaryCall(t.Context(), b, k, recordHistory(b, k, "and?"))
	require.Eventually(t, func() bool { return s.requests() == 1 && canaries.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	second := canaryCall(t.Context(), b, other, recordHistory(b, other, "and then?"))
	require.Eventually(t, func() bool { return s.requests() == 2 }, 5*time.Second, 10*time.Millisecond)
	time.Sleep(200 * time.Millisecond) // the second call is waiting on the canary
	close(release)
	for name, done := range map[string]<-chan canaryCallResult{"the starter": first, "the waiter": second} {
		r := awaitCall(t, done, 5*time.Second, name)
		require.Error(t, r.err, name)
		assert.Contains(t, r.err.Error(), "refused on its own", "%s: its own error", name)
	}
	assert.Contains(t, errs.String(), "PANIC recovered in the canary to claude-sonnet-5-5: string")
	assert.NotContains(t, errs.String(), "a canary that panics", "the panic's value is never logged")
	assert.Equal(t, 2, strings.Count(errs.String(), "the canary to claude-sonnet-5-5 failed (the canary panicked): no fallback"))
	assert.Equal(t, 2, s.requests(), "no fallback retry")
	assert.Zero(t, s.canaryCount(), "the panicking canary sent nothing")
	assert.False(t, b.proofs.isProven(anthropic.ModelClaudeSonnet5_5))

	clock.Add(int64(canaryBackOff))
	r := awaitCall(t, canaryCall(t.Context(), b, k, recordHistory(b, k, "again?")), 5*time.Second, "the next call")
	require.Error(t, r.err)
	assert.Equal(t, 1, s.canaryCount(), "the next 400 after the back-off sends a new canary")
	assert.True(t, b.proofs.isProven(anthropic.ModelClaudeSonnet5_5), "which the model accepts")
}

// Scoped F3, m1: a canary refused while another request to the model was
// accepted (prove, as a call's own request is) does not make the waiting
// call fall back: the model takes a system message, so the refusal was the
// request's own. Nor is the model switched.
func TestSystemProof_ACanaryRefusedAfterTheModelWasProvenFallsBackNever(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	k := chatKey(ownerChat)
	s := &srStub{hold: -1, canaryHold: make(chan struct{}), canary: systemRoleRefused, streams: [][]string{nil}}
	b, _ := srBot(t, k, s)
	model := anthropic.ModelClaudeSonnet5_5
	errs := captureErrorsLocked(t)

	done := make(chan bool, 1)
	go func() { done <- b.fallBack(t.Context(), k, model, errors.New("refused on its own")) }()
	require.Eventually(t, func() bool { return s.canaryCount() == 1 }, 5*time.Second, 10*time.Millisecond)
	b.proofs.prove(model) // a request to the model accepted while the canary is in flight
	close(s.canaryHold)

	select {
	case fell := <-done:
		assert.False(t, fell, "no fallback")
	case <-time.After(5 * time.Second):
		t.Fatal("fallBack did not return")
	}
	assert.Contains(t, errs.String(), "the canary to claude-sonnet-5-5 was refused, but claude-sonnet-5-5 took one since: no fallback")
	assert.NotContains(t, errs.String(), "retrying once")
	assert.False(t, b.proofs.isSwitched(model))
}

// Scoped F3, m2: a canary answered 200 whose stream ends before it began
// (no message_start) failed, as the state diagram says: nothing learned,
// so no call falls back and the model is not proven; the canary backs off
// (I-26), so the next 400 sends none and is answered as it was.
func TestSystemProof_ACanaryStreamThatEndsBeforeItBeganFailed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	k := chatKey(ownerChat)
	refused := refusalOf("refused on its own")
	s := &srStub{hold: -1, canaryEmpty: true, refuse: map[int]srRefusal{0: refused, 1: refused}, streams: [][]string{nil}}
	b, _ := srBot(t, k, s)
	b.useModel(anthropic.ModelClaudeSonnet5_5)
	errs := captureErrorsLocked(t)

	for _, question := range []string{"and?", "and then?"} {
		r := awaitCall(t, canaryCall(t.Context(), b, k, recordHistory(b, k, question)), 5*time.Second, question)
		require.Error(t, r.err, question)
		assert.Contains(t, r.err.Error(), "refused on its own", "%s: its own error", question)
		assert.Equal(t, 1, s.canaryCount(), "%s: the first canary, the second backing off", question)
	}
	assert.Equal(t, 1, strings.Count(errs.String(), "the canary to claude-sonnet-5-5 failed (the stream ended before it began): no fallback"))
	assert.Equal(t, 1, strings.Count(errs.String(), "this bot's last canary to claude-sonnet-5-5 (it sends none again within 10m0s of it) failed (the stream ended before it began): no fallback"))
	assert.NotContains(t, errs.String(), "took one")
	assert.False(t, b.proofs.isProven(anthropic.ModelClaudeSonnet5_5))
	assert.Equal(t, 2, s.requests(), "no retry")
}

// Scoped F3, m3: toReplies never switches a proven model, whatever a
// fallback's retry says (a call that raced the proof); an unproven one it
// switches once.
func TestSystemProof_AProvenModelIsNeverSwitched(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	p := newSystemProofs()
	p.prove(anthropic.ModelClaudeSonnet5_5)
	assert.False(t, p.toReplies(anthropic.ModelClaudeSonnet5_5), "proven: not switched")
	assert.False(t, p.isSwitched(anthropic.ModelClaudeSonnet5_5))

	assert.True(t, p.toReplies(anthropic.ModelClaudeOpus5_5), "unproven: switched")
	assert.False(t, p.toReplies(anthropic.ModelClaudeOpus5_5), "once")
	assert.True(t, p.isSwitched(anthropic.ModelClaudeOpus5_5))
}

// moveProofsClock makes p's back-off read off a clock the test moves
// (systemProofs.monotonic), at 0 until the test adds to it.
func moveProofsClock(p *systemProofs) *atomic.Int64 {
	var now atomic.Int64
	p.monotonic = func() time.Duration { return time.Duration(now.Load()) }
	return &now
}

// I-2: the canary runs on the run of the bot whose call started it
// (runContext), detached from that call: the bot's stop ends the canary's
// request (the stub sees its context end), the canary failing at once, so
// the call waiting on it gets no fallback and its own error. A call's own
// end still leaves the canary to its waiters
// (AStoppedStarterLeavesTheCanaryToItsWaiters).
func TestSystemProof_ABotsStopEndsItsCanary(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	k := chatKey(ownerChat)
	refused := refusalOf("refused on its own")
	s := &srStub{hold: -1, canaryHold: make(chan struct{}), canary: systemRoleRefused, refuse: map[int]srRefusal{0: refused}, streams: [][]string{nil}}
	b, _ := srBot(t, k, s)
	t.Cleanup(func() { close(s.canaryHold) }) // before the stub's server closes, which waits for its requests
	b.useModel(anthropic.ModelClaudeSonnet5_5)
	errs := captureErrorsLocked(t)
	run, stop := context.WithCancel(t.Context())
	b.run.Store(&run) // the bot's run, as Start stores it

	call := canaryCall(t.Context(), b, k, recordHistory(b, k, "and?"))
	require.Eventually(t, func() bool { return s.requests() == 1 && s.canaryCount() == 1 }, 5*time.Second, 10*time.Millisecond)
	time.Sleep(200 * time.Millisecond) // the call waits on the canary, which the stub holds
	assert.Zero(t, s.canariesCut())
	stop()
	r := awaitCall(t, call, 5*time.Second, "the call waiting on the stopped bot's canary")
	require.Error(t, r.err)
	assert.Contains(t, r.err.Error(), "refused on its own", "the call's own error")
	require.Eventually(t, func() bool { return s.canariesCut() == 1 }, 5*time.Second, 10*time.Millisecond, "the canary's request ended")
	assert.Contains(t, errs.String(), "the canary to claude-sonnet-5-5 failed (")
	assert.Contains(t, errs.String(), context.Canceled.Error())
	assert.Zero(t, fallbackLogged(errs.String()))
	assert.Equal(t, 1, s.requests(), "no fallback retry")
	assert.False(t, b.proofs.isSwitched(anthropic.ModelClaudeSonnet5_5))
}

// I-26 (batch A's scoped F2, case a): a canary answered 529 backs its
// bot's canaries to the model off (a failure backs off its own bot alone:
// AFailedCanaryBacksOffItsOwnBotAlone). The 400s of the next two calls,
// within canaryBackOff of it, send none: each is answered as that canary
// was, no fallback and the call's own error, its line naming the bot's last
// canary. A second before the back-off ends, still none; once it has ended,
// the next 400 sends a canary again.
func TestSystemProof_ThreeRefusalsAfterAnOverloadedCanarySendOne(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	k := chatKey(ownerChat)
	refused := refusalOf("refused on its own")
	overloaded := srRefusal{status: 529, body: `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`}
	refuse := map[int]srRefusal{}
	for i := range 5 {
		refuse[i] = refused
	}
	s := &srStub{hold: -1, canary: overloaded, refuse: refuse, streams: [][]string{nil}}
	b, _ := srBot(t, k, s)
	b.useModel(anthropic.ModelClaudeSonnet5_5)
	errs := captureErrorsLocked(t)
	clock := moveProofsClock(b.proofs)
	ask := func(question string) {
		t.Helper()
		r := awaitCall(t, canaryCall(t.Context(), b, k, recordHistory(b, k, question)), 5*time.Second, question)
		require.Error(t, r.err, question)
		assert.Contains(t, r.err.Error(), "refused on its own", "%s: its own error", question)
	}

	for _, question := range []string{"and?", "and then?", "and after?"} {
		ask(question)
		assert.Equal(t, 1, s.canaryCount(), "%s: one canary for the three", question)
	}
	assert.Equal(t, 3, s.requests(), "no fallback retry")
	assert.Equal(t, 1, strings.Count(errs.String(), "the canary to claude-sonnet-5-5 failed ("))
	assert.Equal(t, 2, strings.Count(errs.String(), "this bot's last canary to claude-sonnet-5-5 (it sends none again within 10m0s of it) failed ("))
	assert.Contains(t, errs.String(), "529")
	assert.Zero(t, fallbackLogged(errs.String()))

	clock.Add(int64(canaryBackOff - time.Second))
	ask("a second before the end?")
	assert.Equal(t, 1, s.canaryCount(), "within the back-off still")
	clock.Add(int64(time.Second))
	ask("and now?")
	assert.Equal(t, 2, s.canaryCount(), "the back-off over: a canary again")
	assert.Equal(t, 5, s.requests())
	assert.False(t, b.proofs.isProven(anthropic.ModelClaudeSonnet5_5))
}

// I-26 (batch A's scoped F2, case b): a canary refused with a 400, then
// the call's retry refused too (the sender's own input, not the system
// message): the refusal is remembered through the back-off, so the next
// call's 400 falls back at once, with no canary: two requests a call, its
// own and the retry, as before HC2-1, not three. Nothing is switched.
func TestSystemProof_ARefusedCanaryIsRememberedThroughItsBackOff(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	k := chatKey(ownerChat)
	refused := refusalOf("refused on its own")
	s := &srStub{hold: -1, canary: systemRoleRefused, refuse: map[int]srRefusal{0: refused, 1: refused, 2: refused, 3: refused}, streams: [][]string{nil}}
	b, _ := srBot(t, k, s)
	b.useModel(anthropic.ModelClaudeSonnet5_5)
	errs := captureErrorsLocked(t)

	for _, question := range []string{"and?", "and then?"} {
		r := awaitCall(t, canaryCall(t.Context(), b, k, recordHistory(b, k, question)), 5*time.Second, question)
		require.Error(t, r.err, question)
		assert.Contains(t, r.err.Error(), "refused on its own", "%s: the retry's own error", question)
	}
	assert.Equal(t, 1, s.canaryCount(), "one canary, refused, for both calls")
	require.Equal(t, 4, s.requests(), "each call: its request and the retry")
	assert.NotContains(t, s.body(3), `"role":"system"`, "the second call's retry shows the record in its reply")
	assert.Equal(t, 2, fallbackLogged(errs.String()))
	assert.Contains(t, errs.String(), "the canary to claude-sonnet-5-5 was refused too (")
	assert.Contains(t, errs.String(), "this bot's last canary to claude-sonnet-5-5 (it sends none again within 10m0s of it) was refused too (")
	assert.False(t, b.proofs.isSwitched(anthropic.ModelClaudeSonnet5_5))
	assert.False(t, b.proofs.isProven(anthropic.ModelClaudeSonnet5_5))
}

// twoBotsOfAProcess is two bots of one process (processBots.newBot), whose
// proofs they share, "backoff-a" and "backoff-b", each with an Anthropic
// stub of its own (a and b): per-bot API keys (anthropic_api_key), as two
// organisations' would be.
func twoBotsOfAProcess(t *testing.T, a, b *srStub) (*Bot, *Bot) {
	t.Helper()
	template, _ := setupBotForTest(t, 123)
	shared := newProcessBots(nil, configsNotRun{})
	var bots []*Bot
	for i, s := range []*srStub{a, b} {
		cfg := template.config
		cfg.ID = fmt.Sprintf("backoff-%c", 'a'+i)
		made, err := shared.newBot(context.Background(), template.db, cfg, template.clock, template.tgBot)
		require.NoError(t, err)
		useAnthropicStub(made, &anthropicStub{url: s.serve(t)})
		bots = append(bots, made)
	}
	return bots[0], bots[1]
}

// R3-1 (blind N1, its P16b inverted): a refused canary backs off only the
// bot whose canary it was, as a failed one does: a 400 can be that bot's
// key's own, a workspace's spend limit reached (the API's errors page). Bot
// a's canary is refused so: a falls back, and a's next 400s within the
// back-off send none and fall back from it, till the back-off ends, when
// a's next 400 sends a canary again (refused again). Bot b's 400 within a's
// back-off sends b's own canary, which the model accepts: b gets no
// fallback, the model is proven, and nothing is switched.
func TestSystemProof_ARefusedCanaryBacksOffItsOwnBotAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	spendLimit := srRefusal{status: http.StatusBadRequest,
		body: `{"type":"error","error":{"type":"invalid_request_error","message":"You have reached your specified workspace API usage limits. You will regain access on 2027-01-01 at 00:00 UTC."}}`}
	sa := &srStub{hold: -1, canary: spendLimit, streams: [][]string{nil}}
	sb := &srStub{hold: -1, streams: [][]string{nil}}
	a, b := twoBotsOfAProcess(t, sa, sb)
	errs := captureErrorsLocked(t)
	clock := moveProofsClock(a.proofs)
	model := anthropic.ModelClaudeSonnet5_5
	k := chatKey(ownerChat)

	assert.True(t, a.fallBack(t.Context(), k, model, errors.New("refused")), "a: its canary refused, a falls back")
	assert.True(t, a.fallBack(t.Context(), k, model, errors.New("refused")), "a, within its back-off: from its refused canary")
	assert.Equal(t, 1, sa.canaryCount(), "a's one canary")
	clock.Add(int64(canaryBackOff - time.Second))
	assert.True(t, a.fallBack(t.Context(), k, model, errors.New("refused")), "a, a second before its back-off ends")
	assert.Equal(t, 1, sa.canaryCount(), "within the back-off still")
	clock.Add(int64(time.Second))
	assert.True(t, a.fallBack(t.Context(), k, model, errors.New("refused")), "a, its back-off over: its new canary refused")
	assert.Equal(t, 2, sa.canaryCount(), "the back-off over: a canary again")
	assert.Contains(t, errs.String(), "[backoff-a] a request to claude-sonnet-5-5")
	assert.Contains(t, errs.String(), "the canary to claude-sonnet-5-5 was refused too (")
	assert.Contains(t, errs.String(), "workspace API usage limits")
	assert.Contains(t, errs.String(), "this bot's last canary to claude-sonnet-5-5 (it sends none again within 10m0s of it) was refused too (")

	assert.False(t, b.fallBack(t.Context(), k, model, errors.New("refused")), "b: its own canary accepted, no fallback")
	assert.Equal(t, 1, sb.canaryCount(), "b sends its own canary within a's back-off")
	assert.Equal(t, 2, sa.canaryCount(), "a's two, none more")
	assert.Contains(t, errs.String(), fmt.Sprintf("[backoff-b] a request to claude-sonnet-5-5 holding a role:\"system\" message was refused (chat %v): refused; "+
		"the canary to claude-sonnet-5-5 took one, so the refusal is the request's own: no fallback", k))
	assert.True(t, b.proofs.isProven(model), "b's canary proved the model")
	assert.False(t, b.proofs.isSwitched(model), "nothing switched")
	assert.Equal(t, 4, fallbackLogged(errs.String()), "a's four fallbacks, b's none")
}

// R3-1: fallBack's lines write each error as loggedError does, on one
// line: the call's own (a proven model's line) and its canary's, whose
// refusal quotes the answer's body, here a body that holds a newline and
// a forged line.
func TestSystemProof_FallBacksLinesWriteTheirErrorsOnOneLine(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	forged := srRefusal{status: http.StatusBadRequest,
		body: "{\"type\":\"error\",\n\"error\":{\"type\":\"invalid_request_error\",\"message\":\"role 'system' is not supported\"}}"}
	sa := &srStub{hold: -1, canary: forged, streams: [][]string{nil}}
	sb := &srStub{hold: -1, streams: [][]string{nil}}
	a, _ := twoBotsOfAProcess(t, sa, sb)
	errs := captureErrorsLocked(t)
	k := chatKey(ownerChat)

	assert.True(t, a.fallBack(t.Context(), k, anthropic.ModelClaudeSonnet5_5, errors.New("refused\nERROR: [other] a forged line")))
	a.proofs.prove(anthropic.ModelClaudeOpus5_5)
	assert.False(t, a.fallBack(t.Context(), k, anthropic.ModelClaudeOpus5_5, errors.New("refused\nERROR: [other] a forged line")))
	assert.Equal(t, 2, strings.Count(errs.String(), `refused\nERROR: [other] a forged line`), "the call's error, escaped, in both lines")
	assert.Contains(t, errs.String(), `{"type":"error",\n"error":{`, "the canary's refusal, escaped")
	assert.NotContains(t, errs.String(), "\nERROR: [other]")
	assert.NotContains(t, errs.String(), "\n\"error\"")
}

// Scoped I1 r3 Q1 (F-1, I-43): a canary that failed, a 529 whose body
// holds a newline before a key that reads as a log line, then 4 KiB more:
// fallBack's "failed (...)" line writes the canary's error as loggedError
// does, on one line, the newline escaped, no forged line after it, cut to
// 1 KiB, the note after it, the line's own words after the note.
func TestSystemProof_AFailedCanarysErrorIsWrittenAsLoggedErrorDoes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	overloaded := srRefusal{status: 529, body: "{\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"},\n" +
		"\"ERROR: [other] a forged line\":1,\"filler\":\"" + strings.Repeat("filler ", 4<<10/7) + "\"}"}
	sa := &srStub{hold: -1, canary: overloaded, streams: [][]string{nil}}
	sb := &srStub{hold: -1, streams: [][]string{nil}}
	a, _ := twoBotsOfAProcess(t, sa, sb)
	errs := captureErrorsLocked(t)

	assert.False(t, a.fallBack(t.Context(), chatKey(ownerChat), anthropic.ModelClaudeSonnet5_5, errors.New("refused")), "a failed canary: no fallback")
	out := errs.String()
	assert.NotContains(t, "\n"+out, "\n\"ERROR: [other]", "no forged line")
	var line string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "the canary to claude-sonnet-5-5 failed (") {
			line = l
		}
	}
	require.NotEmpty(t, line, "the failed line in %q", out[:min(len(out), 600)])
	assert.True(t, strings.HasPrefix(line, "[backoff-a] "), "the bot's id heads it")
	assert.Contains(t, line, `"Overloaded"},\n"ERROR: [other] a forged line":1,`, "the canary's error, its newline escaped")
	assert.True(t, strings.HasSuffix(line, errorCutNote+"): no fallback"), "cut, the note after it: %q", line[max(0, len(line)-80):])
	assert.LessOrEqual(t, len(line), maxLoggedError+len(errorCutNote)+400, "its words and 1 KiB of the error at most")
}

// R3-1 (blind N6): a canary in flight is its own bot's. Bot a's canary is
// held in flight; bot b's 400 sends b's own canary meanwhile, which the
// model accepts, and b returns, with no fallback, while a's is still in
// flight. Once a's is answered, refused, a gets no fallback either: the
// model was proven since, by b's canary.
func TestSystemProof_AnotherBotsCanaryInFlightIsNotWaitedFor(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	sa := &srStub{hold: -1, canary: systemRoleRefused, canaryHold: make(chan struct{}), streams: [][]string{nil}}
	sb := &srStub{hold: -1, streams: [][]string{nil}}
	a, b := twoBotsOfAProcess(t, sa, sb)
	var release sync.Once
	let := func() { release.Do(func() { close(sa.canaryHold) }) }
	t.Cleanup(let) // before the stubs' servers close, which wait for their requests
	errs := captureErrorsLocked(t)
	model := anthropic.ModelClaudeSonnet5_5
	k := chatKey(ownerChat)

	aDone := make(chan bool, 1)
	go func() { aDone <- a.fallBack(t.Context(), k, model, errors.New("refused")) }()
	require.Eventually(t, func() bool { return sa.canaryCount() == 1 }, 5*time.Second, 10*time.Millisecond, "a's canary in flight")

	bDone := make(chan bool, 1)
	go func() { bDone <- b.fallBack(t.Context(), k, model, errors.New("refused")) }()
	select {
	case fell := <-bDone:
		assert.False(t, fell, "b: its own canary accepted, no fallback")
	case <-time.After(5 * time.Second):
		t.Fatal("b waits for a's canary")
	}
	assert.Equal(t, 1, sb.canaryCount(), "b sent its own canary")
	assert.Contains(t, errs.String(), "[backoff-b] a request to claude-sonnet-5-5")
	assert.Contains(t, errs.String(), "the canary to claude-sonnet-5-5 took one, so the refusal is the request's own: no fallback")
	select {
	case <-aDone:
		t.Fatal("a returned before its canary was answered")
	default:
	}

	let()
	select {
	case fell := <-aDone:
		assert.False(t, fell, "a: its canary refused, but the model proven since")
	case <-time.After(5 * time.Second):
		t.Fatal("a did not return")
	}
	assert.Contains(t, errs.String(), "the canary to claude-sonnet-5-5 was refused, but claude-sonnet-5-5 took one since: no fallback")
	assert.Equal(t, 1, sa.canaryCount())
	assert.Zero(t, fallbackLogged(errs.String()))
	assert.False(t, a.proofs.isSwitched(model))
}

// Scoped I1 r3 Q2 (F-2, I-43): two bots' canaries to one model in flight
// at once. Bot a's settles, refused, and a falls back; that leaves bot b's
// in flight (settle takes out a's entry alone): b's next 400 waits for b's
// own canary, and sends none, till b's is accepted, when both of b's calls
// return with no fallback.
func TestSystemProof_AnotherBotsSettleLeavesThisBotsCanaryInFlight(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	sa := &srStub{hold: -1, canary: systemRoleRefused, canaryHold: make(chan struct{}), streams: [][]string{nil}}
	sb := &srStub{hold: -1, canaryHold: make(chan struct{}), streams: [][]string{nil}}
	a, b := twoBotsOfAProcess(t, sa, sb)
	var onceA, onceB sync.Once
	letA := func() { onceA.Do(func() { close(sa.canaryHold) }) }
	letB := func() { onceB.Do(func() { close(sb.canaryHold) }) }
	t.Cleanup(letA) // before the stubs' servers close, which wait for their requests
	t.Cleanup(letB)
	_ = captureErrorsLocked(t)
	model := anthropic.ModelClaudeSonnet5_5
	k := chatKey(ownerChat)
	call := func(of *Bot) chan bool {
		done := make(chan bool, 1)
		go func() { done <- of.fallBack(t.Context(), k, model, errors.New("refused")) }()
		return done
	}
	wait := func(done chan bool, who string) bool {
		select {
		case fell := <-done:
			return fell
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not return", who)
			return false
		}
	}

	aDone := call(a)
	require.Eventually(t, func() bool { return sa.canaryCount() == 1 }, 5*time.Second, 10*time.Millisecond, "a's canary in flight")
	b1 := call(b)
	require.Eventually(t, func() bool { return sb.canaryCount() == 1 }, 5*time.Second, 10*time.Millisecond, "b's canary in flight")
	letA()
	assert.True(t, wait(aDone, "a"), "a: its canary refused, the model not proven: a falls back")
	b2 := call(b)
	assert.Never(t, func() bool { return sb.canaryCount() > 1 }, 300*time.Millisecond, 10*time.Millisecond,
		"b's second 400 waits for b's own canary in flight, and sends none")
	select {
	case <-b2:
		t.Fatal("b's second 400 returned before b's canary came back")
	default:
	}
	letB()
	assert.False(t, wait(b1, "b's first call"), "b: its canary accepted")
	assert.False(t, wait(b2, "b's second call"), "b: its canary accepted")
	assert.Equal(t, 1, sb.canaryCount())
	assert.Equal(t, 1, sa.canaryCount())
}

// R3-1: an accepted canary proves the model for every bot of the process.
// Bot a's canary is accepted; bot b's later 400 sends no canary, and is
// answered at once: the refusal is the request's own, no fallback.
func TestSystemProof_AnAcceptedCanaryProvesTheModelForEveryBot(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	sa := &srStub{hold: -1, streams: [][]string{nil}}
	sb := &srStub{hold: -1, canary: refusalOf("never sent"), streams: [][]string{nil}}
	a, b := twoBotsOfAProcess(t, sa, sb)
	errs := captureErrorsLocked(t)
	model := anthropic.ModelClaudeSonnet5_5
	k := chatKey(ownerChat)

	assert.False(t, a.fallBack(t.Context(), k, model, errors.New("refused")), "a: its canary accepted")
	assert.Equal(t, 1, sa.canaryCount())
	assert.False(t, b.fallBack(t.Context(), k, model, errors.New("refused")), "b: the model proven by a's canary")
	assert.Zero(t, sb.canaryCount(), "b sends no canary")
	assert.Contains(t, errs.String(), fmt.Sprintf("[backoff-b] a request to claude-sonnet-5-5 holding a role:\"system\" message was refused (chat %v): refused; "+
		"claude-sonnet-5-5 took one since the process started, so the refusal is the request's own: no fallback", k))
	assert.Zero(t, fallbackLogged(errs.String()))
}

// R2-1 (g), the blind review's P8 inverted: a failed canary backs off only
// the bot whose canary it was. Bot a's canary fails (its key's 429): a's
// next 400 within the back-off sends none and is answered from it, no
// fallback; bot b's 400 sends b's own canary, which the model refuses, and
// b falls back.
func TestSystemProof_AFailedCanaryBacksOffItsOwnBotAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	limited := srRefusal{status: http.StatusTooManyRequests,
		body: `{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your organization's rate limit."}}`}
	sa := &srStub{hold: -1, canary: limited, streams: [][]string{nil}}
	sb := &srStub{hold: -1, canary: systemRoleRefused, streams: [][]string{nil}}
	a, b := twoBotsOfAProcess(t, sa, sb)
	errs := captureErrorsLocked(t)
	model := anthropic.ModelClaudeSonnet5_5
	k := chatKey(ownerChat)

	assert.False(t, a.fallBack(t.Context(), k, model, errors.New("refused")), "a: its canary failed")
	assert.False(t, a.fallBack(t.Context(), k, model, errors.New("refused")), "a, within its back-off")
	assert.Equal(t, 1, sa.canaryCount(), "a's one canary")
	assert.Contains(t, errs.String(), "[backoff-a] a request to claude-sonnet-5-5")
	assert.Contains(t, errs.String(), "this bot's last canary to claude-sonnet-5-5 (it sends none again within 10m0s of it) failed (")

	assert.True(t, b.fallBack(t.Context(), k, model, errors.New("refused")), "b's own canary refused: b falls back")
	assert.Equal(t, 1, sb.canaryCount(), "b's own canary")
	assert.Contains(t, errs.String(), "[backoff-b] a request to claude-sonnet-5-5 holding a role:\"system\" message was refused (chat ")
	assert.Contains(t, errs.String(), "the canary to claude-sonnet-5-5 was refused too (")
}

// R2-1 (g), the blind review's P9 inverted: a canary that its own bot's stop
// cut short (it fails at once) backs off no other bot: bot b's 400 sends
// b's own canary, which the model refuses, and b falls back.
func TestSystemProof_ACanaryItsBotsStopCutBacksOffNoOtherBot(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	sa := &srStub{hold: -1, canary: systemRoleRefused, streams: [][]string{nil}}
	sb := &srStub{hold: -1, canary: systemRoleRefused, streams: [][]string{nil}}
	a, b := twoBotsOfAProcess(t, sa, sb)
	errs := captureErrorsLocked(t)
	run, stop := context.WithCancel(context.Background())
	stop()
	a.run.Store(&run) // a's run, ended: the bot stopped
	model := anthropic.ModelClaudeSonnet5_5
	k := chatKey(ownerChat)

	assert.False(t, a.fallBack(t.Context(), k, model, errors.New("refused")), "a: its canary cut short")
	assert.Zero(t, sa.canaryCount(), "the stopped bot's canary reaches nothing")
	assert.Contains(t, errs.String(), context.Canceled.Error())
	assert.True(t, b.fallBack(t.Context(), k, model, errors.New("refused")), "b's own canary refused: b falls back")
	assert.Equal(t, 1, sb.canaryCount(), "b's own canary")
}

// I-26: the back-off is read off the process's monotonic clock
// (RealClock.Monotonic), as lookupShareClock is: newSystemProofs' clock
// reads what it reads.
func TestSystemProof_TheBackOffReadsTheProcesssMonotonicClock(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	p := newSystemProofs()
	require.NotNil(t, p.monotonic)
	time.Sleep(time.Millisecond)
	before := RealClock{}.Monotonic()
	got := p.monotonic()
	after := RealClock{}.Monotonic()
	assert.Positive(t, got)
	assert.LessOrEqual(t, before, got)
	assert.LessOrEqual(t, got, after)
}
