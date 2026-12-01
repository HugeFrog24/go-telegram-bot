package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Blind H-A #1: a draft counts as shown once it is handed to Telegram,
// before its call comes back, so a clear of the whole conversation that
// catches the error reply then does not have the turn write its reply
// again; and a draft not yet handed over when a redo is ordered is dropped
// with it, so nothing written from what the clear deleted is shown or filed.

// staleText is a draft written from the question a clear deletes.
const staleText = "Booked. Your PIN 4242 is safe with me."

// draftTurn begins a text turn, with drafts, for the customer's question
// Q12, after the secret question and its answer; the clear the tests send
// (10) deletes those two.
func draftTurn(t *testing.T) (*Bot, *MockTelegramClient, *sendStub, *chatTurn, context.Context, turnRequest) {
	t.Helper()
	b, _ := historyTestBot(t, nil)
	b.config.StreamDrafts = true
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	tg := b.tgBot.(*MockTelegramClient)
	sends := installSends(tg, nil)
	askedAndAnswered(t, b, customer)
	q := joinedQuestion(t, b, chatKey(customer.ID), customer, 12, "Q12: and tomorrow?")
	req := turnRequest{ctx: context.Background(), chatID: customer.ID, userID: customer.ID, username: customer.Username}
	turn, turnCtx, ok := b.beginTextTurn(req, q.Seq)
	require.True(t, ok)
	return b, tg, sends, turn, turnCtx, req
}

// clearOnFirstClaim lands the whole /clear (10) in place right before the
// turn's first reply is claimed, then runs after.
func clearOnFirstClaim(b *Bot, after func()) {
	var claims atomic.Int32
	hook := func(*chatTurn) {
		if claims.Add(1) == 1 {
			b.handleUpdate(context.Background(), nil, privateCommand(customer, 10, "/clear"))
			after()
		}
	}
	b.beforeClaim.Store(&hook)
}

// The blind probe inverted: the draft of the first answer is out at
// Telegram, its call not back yet, when the model call fails and the clear
// catches the error reply. The draft counts as shown: the turn does not
// write its reply again, and the user's Stop on that draft keeps nothing
// written from the cleared question.
func TestRedo_ADraftHandedToTelegramIsNeverWrittenAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg, sends, turn, turnCtx, req := draftTurn(t)
	k := chatKey(customer.ID)
	inFlight, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	tg.SendMessageDraftFunc = func(context.Context, *bot.SendMessageDraftParams) (bool, error) {
		held := false
		first.Do(func() { held = true })
		if held {
			close(inFlight)
			<-release // Telegram took the draft; its answer comes back late
		}
		return true, nil
	}
	var releaseOnce sync.Once
	clearOnFirstClaim(b, func() { releaseOnce.Do(func() { close(release) }) })
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	calls := 0
	b.runTurn(turn, turnCtx, req, func(ctx context.Context, out replyOutput) (string, error) {
		calls++
		b.snapshotForTurn(turn, b.getOrCreateChatMemory(k))
		if calls == 1 {
			out.onProgress(staleText)
			<-inFlight
			return "", errors.New("probe: overloaded mid-stream")
		}
		require.Eventually(t, func() bool {
			b.turnsMu.Lock()
			defer b.turnsMu.Unlock()
			return turn.shown
		}, 5*time.Second, time.Millisecond)
		require.True(t, b.stopTurn(k, int(turn.seq)), "the user taps Stop on the draft")
		<-ctx.Done()
		return "", ctx.Err()
	})
	waitAllIdle(t, b)

	assert.Equal(t, 1, calls, "a draft handed to Telegram: the reply is not written again")
	assert.NotContains(t, memoryIn(b, k), secretQuestion, "the clear deleted the secret")
	assert.False(t, storedAnywhere(t, b, staleText), "nothing written from the cleared question is kept (D7)")
	assert.NotContains(t, memoryIn(b, k), staleText, "nor in memory")
	_, sent := sends.snapshot()
	assert.Equal(t, []string{"Your chat history has been cleared.", b.anthropicErrorReply(nil, false)}, sent,
		"the error reply goes out, filed nowhere")
}

// A redo ordered while the first answer's draft is still on its way to the
// sender, not handed over yet: that draft never goes out, and the draft the
// rewritten answer streams is all the user is shown.
func TestRedo_ADraftNotHandedOverIsDroppedWithTheRedo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg, sends, turn, turnCtx, req := draftTurn(t)
	k := chatKey(customer.ID)
	var draftsMu sync.Mutex
	var drafts []string
	tg.SendMessageDraftFunc = func(_ context.Context, p *bot.SendMessageDraftParams) (bool, error) {
		draftsMu.Lock()
		defer draftsMu.Unlock()
		drafts = append(drafts, p.Text)
		return true, nil
	}
	drafting, proceed := make(chan struct{}), make(chan struct{})
	var held sync.Once
	hold := func() {
		held.Do(func() {
			close(drafting)
			<-proceed
		})
	}
	b.beforeDraft.Store(&hold)
	var proceedOnce sync.Once
	t.Cleanup(func() { proceedOnce.Do(func() { close(proceed) }) })
	clearOnFirstClaim(b, func() {})

	calls := 0
	b.runTurn(turn, turnCtx, req, func(ctx context.Context, out replyOutput) (string, error) {
		calls++
		b.snapshotForTurn(turn, b.getOrCreateChatMemory(k))
		if calls == 1 {
			out.onProgress(staleText)
			<-drafting // the sender has the text, and holds before handing it over
			return "", errors.New("probe: overloaded mid-stream")
		}
		proceedOnce.Do(func() { close(proceed) })
		time.Sleep(100 * time.Millisecond) // the sender, released, decides on the first answer's draft
		out.onProgress("Tomorrow is fine.")
		return "Tomorrow is fine.", nil
	})
	waitAllIdle(t, b)

	require.Equal(t, 2, calls, "nothing was handed over: the reply is written again")
	draftsMu.Lock()
	for _, d := range drafts {
		assert.NotContains(t, d, "4242", "the first answer's draft never goes out")
	}
	draftsMu.Unlock()
	_, sent := sends.snapshot()
	assert.Equal(t, []string{"Your chat history has been cleared.", "Tomorrow is fine."}, sent)
	assert.False(t, storedAnywhere(t, b, staleText))
	assert.Equal(t, []string{"Q12: and tomorrow?", "Tomorrow is fine."}, memoryIn(b, k))
}

// What a clear set aside stays set when the turn reads memory again once
// anything of its reply was shown or reached the user; a turn that showed
// nothing reads afresh.
func TestRedo_ARereadKeepsWhatAClearSetOnceSomethingWasShown(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	k := chatKey(customer.ID)
	for name, c := range map[string]struct {
		set  func(*chatTurn)
		kept bool
	}{
		"nothing shown":      {func(*chatTurn) {}, false},
		"a draft handed out": {func(t *chatTurn) { t.shown, t.drafted = true, true }, true},
		"a message sent":     {func(t *chatTurn) { t.sentText, t.sentIDs = "Hi.", []int{2001} }, true},
		"a send claimed":     {func(t *chatTurn) { t.shown = true }, true},
	} {
		b.turnsMu.Lock()
		turn, _ := b.registerTurnLocked(context.Background(), k, 0, true)
		delete(b.turns, k)
		turn.replyAside, turn.replyNowhere = true, true
		c.set(turn)
		b.turnsMu.Unlock()

		b.chatMemoriesMu.Lock()
		b.markContext(turn, nil, 0, 0)
		b.chatMemoriesMu.Unlock()

		b.turnsMu.Lock()
		assert.Equal(t, c.kept, turn.replyAside && turn.replyNowhere, name)
		b.turnsMu.Unlock()
	}
}
