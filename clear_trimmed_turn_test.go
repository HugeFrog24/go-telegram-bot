package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Scoped G1 F1: a clear or a deletion that runs while a turn waits for the
// model takes the user messages the turn read unanswered that the window
// trimmed out of memory since, by the row and the Telegram message the turn
// recorded of each (readUnanswered, trimmedOf), as it takes those memory
// still holds: a turn answering only what it takes ends silently, and its
// reply is not filed, live or later loaded back as context.

// trimmedTurn starts the question from sent as 50 in conversation k, with a
// window of two messages, waits for its request, and joins chatter's
// messages sent as 60 and 61 (Telegram ids, so a clear sent as 55 there
// runs in place), which trim the question out of the window; the turn waits
// for open. Every send is numbered from 2001 (installSends).
func trimmedTurn(t *testing.T, k convKey, question *models.Update, chatter *models.User) (b *Bot, sends *sendStub, open func(), done chan struct{}) {
	t.Helper()
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	b, _ = historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	sends = installSends(b.tgBot.(*MockTelegramClient), nil)
	b.memorySize = 1 // a window of two messages
	createUserWithRole(t, b, 7001, "member", "user")
	createUserWithRole(t, b, 301, "groupadmin", "admin")
	done = make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, question)
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, 5*time.Millisecond)
	joinedQuestion(t, b, k, chatter, 60, "A60: chatter")
	joinedQuestion(t, b, k, chatter, 61, "A61: more chatter")
	asked := question.Message
	if asked == nil {
		asked = question.BusinessMessage
	}
	require.NotContains(t, memoryIn(b, k), asked.Text, "trimmed from the window")
	return b, sends, open, done
}

// deliveredTexts is what s delivered, in order.
func deliveredTexts(s *sendStub) []string {
	_, sent := s.snapshot()
	return sent
}

// groupMember is the member trimmedTurn creates.
var groupMember = &models.User{ID: 7001, Username: "member"}

// groupAdmin is the group admin trimmedTurn creates.
var groupAdmin = &models.User{ID: 301, Username: "groupadmin"}

// The scoped probe: a whole /clear sent as 55, after the question (50),
// runs in place (memory holds alice's 60 and 61, sent after it) while the
// turn waits: the turn answers only the cleared question, so it ends
// silently, and its reply is neither sent nor filed, nor loaded back as
// context by the default window.
func TestClear_AWholeClearInPlaceStopsTheTurnOfATrimmedQuestion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const reply = "Open the Farm tab."
	k := chatKey(groupChatID)
	b, sends, open, done := trimmedTurn(t, k, textUpdate(groupChatID, 50, groupMember, "M50: the question"), alice)
	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 55, groupAdmin, "/clear"))
	assert.False(t, liveRow(t, b, "M50: the question"), "the clear took the question")
	open()
	<-done
	waitAllIdle(t, b)

	assert.False(t, liveRow(t, b, reply), "a reply to nothing but what the clear deletes goes with it")
	assert.NotContains(t, deliveredTexts(sends), reply, "the turn stopped unsent")
	assert.NotContains(t, memoryIn(b, k), reply)
	b.memorySize = 10 // the default window (20)
	dropMemory(b, k)
	assert.NotContains(t, memoryIn(b, k), reply, "not loaded back as context")
	assert.True(t, liveRow(t, b, "A60: chatter"), "sent after the clear: it stays")
}

// The same with a clear of the question's sender only, sent as 55 in the
// group: the member's own /clear, or an admin's /clear 7001 sent there. The
// turn answers only the member's question: it ends silently.
func TestClear_AClearOfTheSenderStopsTheTurnOfTheirTrimmedQuestion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const reply = "Open the Farm tab."
	for _, c := range []struct {
		name string
		from *models.User
		text string
	}{{"the member's own /clear", groupMember, "/clear"}, {"an admin's /clear 7001", groupAdmin, "/clear 7001"}} {
		t.Run(c.name, func(t *testing.T) {
			k := chatKey(groupChatID)
			b, sends, open, done := trimmedTurn(t, k, textUpdate(groupChatID, 50, groupMember, "M50: the question"), alice)
			b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 55, c.from, c.text))
			assert.False(t, liveRow(t, b, "M50: the question"), "the clear took the question")
			open()
			<-done
			waitAllIdle(t, b)

			assert.False(t, storedAnywhere(t, b, reply), "the turn answering only the cleared question files nothing")
			assert.NotContains(t, deliveredTexts(sends), reply, "nor sends it")
			assert.Equal(t, []string{"A60: chatter", "A61: more chatter"}, memoryIn(b, k))
		})
	}
}

// A clear that leaves the trimmed question leaves the turn alone: alice's
// own /clear, sent as 55, takes nothing of hers (sent after it) and none of
// the member's; the member's own /clear sent as 45, before the question,
// handled only now, takes nothing sent after it. The reply goes out, filed
// live, answering the trimmed question.
func TestClear_AClearLeavingTheTrimmedQuestionLeavesItsTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const reply = "Open the Farm tab."
	for _, c := range []struct {
		name string
		from *models.User
		sent int
	}{{"alice's own /clear", alice, 55}, {"the member's own /clear sent before the question", groupMember, 45}} {
		t.Run(c.name, func(t *testing.T) {
			k := chatKey(groupChatID)
			b, sends, open, done := trimmedTurn(t, k, textUpdate(groupChatID, 50, groupMember, "M50: the question"), alice)
			b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, c.sent, c.from, "/clear"))
			open()
			<-done
			waitAllIdle(t, b)

			assert.True(t, liveRow(t, b, "M50: the question"))
			assert.Contains(t, deliveredTexts(sends), reply)
			assert.True(t, liveRow(t, b, reply), "filed live")
			assert.Equal(t, 50, rowByText(t, b, reply).AnswersTelegramID)
		})
	}
}

// A deletion in a Business chat of the customer's question, which the
// window trimmed while its turn waits (the deletion finds its row by its
// Telegram message): the turn ends silently, its reply neither sent nor
// filed.
func TestDeleted_TheTurnOfATrimmedQuestionStops(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const reply = "Open the Farm tab."
	b, sends, open, done := trimmedTurn(t, shopChat, businessText("bc1", 50, customer, "C50: the question"), customer)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 50))
	assert.False(t, storedAnywhere(t, b, "C50: the question"), "deleted")
	open()
	<-done
	waitAllIdle(t, b)

	assert.False(t, storedAnywhere(t, b, reply), "nothing filed")
	assert.NotContains(t, deliveredTexts(sends), reply, "nor sent")
	assert.Equal(t, []string{"A60: chatter", "A61: more chatter"}, memoryIn(b, shopChat))
}

// Scoped G1 F2 (a pin): the same whole /clear (55) lands between the
// filing's steps, after the reply's row is written aside and before it is
// made live, and runs in place. Its delete reads that row's
// AnswersTelegramID (clearReach.rows), which the first step wrote as 50,
// the question the window trimmed (planFiling, trimmedOf): the row goes
// with the question, and the second step leaves it gone (the clear also
// stops the turn, which answers only that question: scoped G1 F1).
func TestClear_AWholeClearBetweenTheFilingStepsTakesTheReplyToATrimmedQuestion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const reply = "Open the Farm tab."
	k := chatKey(groupChatID)
	b, _, open, done := trimmedTurn(t, k, textUpdate(groupChatID, 50, groupMember, "M50: the question"), alice)
	var once sync.Once
	var cleared bool
	hook := func(*chatTurn) {
		once.Do(func() {
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 55, groupAdmin, "/clear"))
			}()
			select {
			case <-finished:
				cleared = true
			case <-time.After(10 * time.Second): // bounded: the test fails on what it finds, never hangs
			}
		})
	}
	b.afterFileWrite.Store(&hook)
	t.Cleanup(func() { b.afterFileWrite.Store(nil) })
	open()
	<-done
	waitAllIdle(t, b)

	require.True(t, cleared, "the clear ran between the filing's steps")
	assert.False(t, liveRow(t, b, "M50: the question"))
	assert.False(t, liveRow(t, b, reply), "the reply to the cleared question goes with it")
	assert.True(t, liveRow(t, b, "A60: chatter"), "sent after the clear: it stays")
	dropMemory(b, k)
	assert.NotContains(t, memoryIn(b, k), reply, "a reload agrees")
}

// Scoped G1 F2 (a pin of the reply row's AnswersTelegramID as its first
// step writes it, which the pin above no longer decides, as the clear stops
// the turn there, scoped G1 F1): in a Business chat the reply's sends time
// out once out, so its row is possibly delivered, and the customer deletes
// a message the bot holds no row of, sent as 45, between the filing's
// steps. That message is older than the question the reply answers, 50,
// which the window trimmed (planFiling, trimmedOf), so it cannot be the
// reply's (possiblyDeliveredRows): the reply stays, filed.
func TestDeleted_AnOlderUnknownMessageDeletedBetweenTheFilingStepsLeavesAReplyToATrimmedQuestion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const reply = "Open the Farm tab."
	b, _, open, done := trimmedTurn(t, shopChat, businessText("bc1", 50, customer, "C50: the question"), customer)
	b.tgBot.(*MockTelegramClient).SendMessageFunc = func(ctx context.Context, _ *bot.SendMessageParams) (*models.Message, error) {
		return nil, wroteThenFailed(ctx, context.DeadlineExceeded) // Telegram posted it, but its answer was lost
	}
	var once sync.Once
	var deleted bool
	hook := func(*chatTurn) {
		once.Do(func() {
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 45))
			}()
			select {
			case <-finished:
				deleted = true
			case <-time.After(10 * time.Second): // bounded: the test fails on what it finds, never hangs
			}
		})
	}
	b.afterFileWrite.Store(&hook)
	t.Cleanup(func() { b.afterFileWrite.Store(nil) })
	open()
	<-done
	waitAllIdle(t, b)

	require.True(t, deleted, "the deletion ran between the filing's steps")
	assert.True(t, storedAnywhere(t, b, reply), "message 45 cannot be the reply's: it stays")
	assert.True(t, liveRow(t, b, reply), "filed (the window of two trims it out of memory at once)")
	row := rowByText(t, b, reply)
	assert.False(t, row.Aside)
	assert.True(t, row.PossiblyDelivered)
	assert.Equal(t, 50, row.AnswersTelegramID, "it answers the trimmed question")
}
