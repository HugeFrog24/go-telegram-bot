package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type draftRecorder struct {
	mu    sync.Mutex
	calls []bot.SendMessageDraftParams
	err   error
	delay time.Duration
}

func (r *draftRecorder) send(_ context.Context, p *bot.SendMessageDraftParams) (bool, error) {
	time.Sleep(r.delay)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, *p)
	return r.err == nil, r.err
}

func (r *draftRecorder) texts() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.calls))
	for i, c := range r.calls {
		out[i] = c.Text
	}
	return out
}

func (r *draftRecorder) count() int { return len(r.texts()) }

const testDraftInterval = 40 * time.Millisecond

// buildTestDraft builds a draft stream against rec without starting its
// sender, so a test can adjust it first.
func buildTestDraft(t *testing.T, rec *draftRecorder, hand func(string) bool) *draftStream {
	t.Helper()
	b, mockTg := setupBotForTest(t, 123)
	mockTg.SendMessageDraftFunc = rec.send
	d := b.newDraftStream(context.Background(), replyTarget{chatID: 123}, "7", hand)
	d.interval = testDraftInterval
	d.keepalive = time.Hour
	t.Cleanup(d.close)
	return d
}

func newTestDraft(t *testing.T, rec *draftRecorder, hand func(string) bool) *draftStream {
	t.Helper()
	d := buildTestDraft(t, rec, hand)
	d.start()
	return d
}

// countingAfter is time.After that counts the timers it arms. A sender loop
// that sleeps arms a few; one that spins arms them as fast as it can.
func countingAfter(n *atomic.Int64) func(time.Duration) <-chan time.Time {
	return func(wait time.Duration) <-chan time.Time {
		n.Add(1)
		return time.After(wait)
	}
}

func eventuallyCalls(t *testing.T, rec *draftRecorder, n int) {
	t.Helper()
	require.Eventually(t, func() bool { return rec.count() == n }, time.Second, 2*time.Millisecond)
}

func TestDraftStream_FirstUpdateSendsPromptlyThenThrottles(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	rec := &draftRecorder{}
	d := newTestDraft(t, rec, nil)

	d.update("Hel")
	eventuallyCalls(t, rec, 1)
	assert.Equal(t, "Hel", rec.texts()[0], "the first text goes out without waiting for the window")

	d.update("Hello")
	d.update("Hello, wor")
	time.Sleep(testDraftInterval / 4)
	assert.Equal(t, 1, rec.count(), "inside the window nothing is sent")

	eventuallyCalls(t, rec, 2)
	assert.Equal(t, "Hello, wor", rec.texts()[1], "only the newest text is sent when the window elapses")
}

func TestDraftStream_SendsAreSequential(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	rec := &draftRecorder{delay: 3 * testDraftInterval}
	d := newTestDraft(t, rec, nil)

	d.update("a")
	time.Sleep(testDraftInterval)
	d.update("ab")
	time.Sleep(testDraftInterval)
	d.update("abc")

	eventuallyCalls(t, rec, 2)
	time.Sleep(2 * testDraftInterval)
	assert.Equal(t, []string{"a", "abc"}, rec.texts(), "a slow send never overlaps the next; the newest text wins")
}

func TestDraftStream_ParamsCarryStopButton(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	rec := &draftRecorder{}
	d := newTestDraft(t, rec, nil)

	d.update("x")
	eventuallyCalls(t, rec, 1)

	p := rec.calls[0]
	assert.Equal(t, "7", p.DraftID)
	assert.Equal(t, int64(123), p.ChatID)
	assert.True(t, p.CanStop)
	assert.True(t, p.KeepOnStop)
}

// Blind H-A #1: every draft is handed over, its turn told, before its call
// goes to Telegram, not once the call comes back.
func TestDraftStream_EachDraftIsHandedOverBeforeItsCall(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var mu sync.Mutex
	var handed []string
	rec := &draftRecorder{}
	d := buildTestDraft(t, rec, func(text string) bool {
		mu.Lock()
		defer mu.Unlock()
		handed = append(handed, text)
		return true
	})
	b := d.b
	b.tgBot.(*MockTelegramClient).SendMessageDraftFunc = func(ctx context.Context, p *bot.SendMessageDraftParams) (bool, error) {
		mu.Lock()
		assert.Equal(t, p.Text, handed[len(handed)-1], "handed over before its call")
		mu.Unlock()
		return rec.send(ctx, p)
	}
	d.start()

	d.update("a")
	eventuallyCalls(t, rec, 1)
	d.update("ab")
	eventuallyCalls(t, rec, 2)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"a", "ab"}, handed)
}

// A draft its turn refuses to have shown (a redo dropped it, or a clear
// stopped the turn) never goes to Telegram; the stream goes on.
func TestDraftStream_ARefusedDraftIsNotSent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	rec := &draftRecorder{}
	d := newTestDraft(t, rec, func(text string) bool { return text != "stale" })

	d.update("stale")
	time.Sleep(3 * testDraftInterval)
	assert.Zero(t, rec.count(), "the refused draft is not sent")
	d.update("fresh")
	eventuallyCalls(t, rec, 1)
	assert.Equal(t, []string{"fresh"}, rec.texts())
}

func TestDraftStream_FailureStopsFurtherSends(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	rec := &draftRecorder{err: errors.New("TEXTDRAFT_PEER_INVALID")}
	var handed atomic.Bool
	d := newTestDraft(t, rec, func(string) bool { handed.Store(true); return true })

	d.update("a")
	eventuallyCalls(t, rec, 1)
	d.update("ab")
	time.Sleep(3 * testDraftInterval)

	assert.Equal(t, 1, rec.count(), "after a failure the draft goes quiet")
	assert.True(t, handed.Load(), "a draft handed to Telegram counts as shown, though it was refused (blind H-A #1)")
	assert.Equal(t, "", d.current(), "but nothing is known to be on screen")
}

func TestDraftStream_ClampsToTelegramLimit(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	rec := &draftRecorder{}
	d := newTestDraft(t, rec, nil)

	d.update(strings.Repeat("é", telegramMessageLimit+500))
	eventuallyCalls(t, rec, 1)

	assert.Equal(t, telegramMessageLimit, len([]rune(rec.texts()[0])), "a draft over the cap is cut, not rejected")
	assert.Eventually(t, func() bool { return d.current() != "" }, time.Second, 2*time.Millisecond)
}

func TestDraftStream_KeepaliveResendsDuringSilence(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	rec := &draftRecorder{}
	d := newTestDraft(t, rec, nil)
	d.keepalive = 2 * testDraftInterval

	d.update("thinking")
	eventuallyCalls(t, rec, 1)

	require.Eventually(t, func() bool { return rec.count() >= 2 }, time.Second, 2*time.Millisecond)
	assert.Equal(t, "thinking", rec.texts()[1], "silence re-sends the same text to keep the draft alive")
}

func TestDraftStream_EmptyUpdateMeansNothingShown(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	rec := &draftRecorder{}
	d := buildTestDraft(t, rec, nil)
	d.keepalive = 2 * testDraftInterval
	var timers atomic.Int64
	d.after = countingAfter(&timers)
	d.start()

	d.update("Let me check")
	require.Eventually(t, func() bool { return d.current() == "Let me check" }, 5*time.Second, 2*time.Millisecond)

	// The text turned out to be a progress note, so the assembler redraws
	// the draft without it: nothing of the answer is on screen any more.
	d.update("")
	armed := timers.Load()
	assert.Equal(t, "", d.current(), "a Stop now has no partial answer to deliver")

	// After the empty update the sender has at most a throttle wait and one
	// look at the text left before it sleeps until new text arrives, so this
	// bound holds however the goroutines are scheduled. A keepalive still
	// armed fires at once from here on and the loop spins.
	time.Sleep(5 * d.keepalive)
	assert.LessOrEqual(t, timers.Load()-armed, int64(4), "the sender sleeps instead of spinning on an empty draft")
	assert.NotContains(t, rec.texts(), "", "an empty draft is never sent")
}

func TestDraftStream_CloseWaitsAndSilences(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	rec := &draftRecorder{delay: 2 * testDraftInterval}
	d := newTestDraft(t, rec, nil)

	d.update("a")
	time.Sleep(testDraftInterval / 4) // the send is now in flight
	d.close()

	n := rec.count()
	assert.LessOrEqual(t, n, 1)
	d.update("after close")
	time.Sleep(3 * testDraftInterval)
	assert.Equal(t, n, rec.count(), "nothing is sent after close returns")
}

func TestDraftEligible(t *testing.T) {
	b, _ := setupBotForTest(t, 123)

	assert.False(t, b.draftEligible(replyTarget{chatID: 123}), "off by default")
	b.config.StreamDrafts = true
	assert.True(t, b.draftEligible(replyTarget{chatID: 123}))
	assert.True(t, b.draftEligible(replyTarget{chatID: 123, threadID: 9}), "a topic does not change eligibility")
	assert.False(t, b.draftEligible(replyTarget{chatID: 123, businessConnectionID: "biz-1"}), "business connections keep segments")
	assert.False(t, b.draftEligible(replyTarget{chatID: -100123}), "groups keep segments")
}

// chunkTexts is text split to limit characters (splitText), as the pieces'
// texts.
func chunkTexts(text string, limit int) []string {
	var out []string
	for _, c := range splitText(text, limit, oneUnit) {
		out = append(out, c.text)
	}
	return out
}

func TestSplitTelegramMessage(t *testing.T) {
	assert.Nil(t, chunkTexts("   ", 10))
	assert.Equal(t, []string{"short"}, chunkTexts("short", 10))

	parts := chunkTexts("para one\n\npara two\n\npara three", 20)
	assert.Equal(t, []string{"para one\n\npara two", "para three"}, parts, "prefers paragraph breaks")

	words := chunkTexts("one two three four", 9)
	assert.Equal(t, []string{"one two", "three", "four"}, words, "falls back to spaces")

	for _, p := range chunkTexts(strings.Repeat("a", 25), 10) {
		assert.LessOrEqual(t, len([]rune(p)), 10, "hard cut when there is no separator")
	}

	multibyte := chunkTexts(strings.Repeat("é", 12), 5)
	assert.Len(t, multibyte, 3, "limits count runes, not bytes")

	units := splitText(strings.Repeat("😀", 5), 4, utf16Units)
	require.Len(t, units, 3)
	assert.Equal(t, []string{"😀😀", "😀😀", "😀"}, []string{units[0].text, units[1].text, units[2].text},
		"Telegram's limit counts UTF-16 code units: an emoji takes two")

	text := "  one two three\n\nfour  "
	pieces := splitText(text, 9, oneUnit)
	require.Len(t, pieces, 3)
	for _, c := range pieces {
		assert.True(t, strings.HasSuffix(strings.TrimSpace(text[:c.end]), c.text), "piece %q ends where its end says", c.text)
	}
	assert.Equal(t, "one two three\n\nfour", strings.TrimSpace(text[:pieces[2].end]), "the last piece ends the text")
}

func TestClampRunes(t *testing.T) {
	assert.Equal(t, "abc", clampRunes("abc", 5))
	assert.Equal(t, "abc", clampRunes("abcde", 3))
	assert.Equal(t, "éé", clampRunes("ééé", 2))
	assert.Equal(t, "", clampRunes("x", 0))
}

func TestJoinNonEmpty(t *testing.T) {
	assert.Equal(t, "", joinNonEmpty("", ""))
	assert.Equal(t, "a", joinNonEmpty("a", ""))
	assert.Equal(t, "b", joinNonEmpty("", "b"))
	assert.Equal(t, "a\n\nb", joinNonEmpty("a", "b"))
}

// S14 (scoped r2 mutation S12): a reply too long for one message goes out in
// several, and its row records each of them (R2).
func TestDraft_ALongReplyRecordsEveryMessageItWentOutAs(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	long := strings.Repeat("candle ", telegramMessageLimit/7+50) // over one message's limit
	stub := newAnthropicStub(t, evStream(evTextBlock(0, long), evMessageEnd("end_turn")))
	b, _ := historyTestBot(t, stub)
	b.config.StreamDrafts = true
	numberSends(b.tgBot.(*MockTelegramClient))
	b.handleUpdate(context.Background(), nil, directText(1, customer, "tell me about candles"))
	waitAllIdle(t, b)

	var reply Message
	require.NoError(t, b.db.Where("chat_id = ? AND is_user = ?", customer.ID, false).First(&reply).Error)
	assert.Equal(t, []int{1001, 1002}, reply.TelegramMessageIDs, "both messages")
	assert.Equal(t, 1001, reply.TelegramMessageID)
}

// Scoped H-A r2 N1: a turn cancelled for any reason, a clear, the user's
// Stop or a restart, hands no draft over: nothing more of it is shown, and
// it is not marked shown, drafted or committed. A running turn's is.
func TestDraft_ACancelledTurnHandsNoDraftOver(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	for _, reason := range []cancelReason{cancelRestart, cancelStop, cancelClear, cancelNone} {
		b.turnsMu.Lock()
		turn, _ := b.registerTurnLocked(context.Background(), chatKey(customer.ID), 0, false)
		delete(b.turns, chatKey(customer.ID))
		turn.reason = reason
		b.turnsMu.Unlock()
		d := b.newDraftStream(context.Background(), replyTarget{chatID: customer.ID}, turn.draftIDString(), nil)
		d.setLatest("Open the")

		handed := b.handDraft(turn, d, "Open the")

		b.turnsMu.Lock()
		marked := turn.drafted || turn.shown || turn.committed
		b.turnsMu.Unlock()
		assert.Equal(t, reason == cancelNone, handed, "reason %d: handed over", reason)
		assert.Equal(t, reason == cancelNone, marked, "reason %d: marked shown", reason)
	}
}
