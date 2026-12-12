package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// S5 (user decision D5): when a hand reply of the business owner's that
// stood the bot down is deleted, by either side (T9), the customer messages
// it covered are unanswered again, and the bot answers them: those no reply
// of the bot's answered and no other hand reply still there covers. A
// deletion handled before the hand reply itself leaves a tombstone, so the
// reply never stood anyone down.

// settle flushes the conversation's waiting batch, if one waits, and waits
// for its turns to end.
func settle(t *testing.T, b *Bot) {
	t.Helper()
	if b.hasPendingIntake(shopChat) {
		flushAllPending(t, b)
	}
	waitAllIdle(t, b)
}

// RV2-H, adapted to D5: the owner answers by hand, then deletes that reply:
// the question is answered, once.
func TestHandReply_ItsDeletionBringsBackTheQuestion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: wrong chat, sorry"))
	require.False(t, b.hasPendingIntake(shopChat), "stood down")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 81))
	settle(t, b)

	require.Len(t, stub.requestBetas(), 1, "the question is answered")
	assert.Equal(t, "CUSTOMER: price?", lastText(t, stub, 0))
	assert.Len(t, tg.sent(), 1, "once")
	row := storedRow(t, b, customer.ID, "CUSTOMER: price?")
	assert.Zero(t, row.StoodDownBy)
	assert.NotNil(t, row.AnsweredOn, "by the bot now")
	assert.Equal(t, []string{"CUSTOMER: price?", "Open the Farm tab."}, memoryIn(b, shopChat))
}

// S5: of two hand replies after a question, deleting one leaves it answered
// by the other; deleting that one too brings it back.
func TestHandReply_AnotherHandReplyKeepsTheQuestionAnswered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))
	b.handleUpdate(context.Background(), nil, ownerText(82, "OWNER: or $4 for two"))

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 81))
	settle(t, b)
	assert.Empty(t, stub.requestBetas(), "the second reply still answers it")
	row := storedRow(t, b, customer.ID, "CUSTOMER: price?")
	assert.Equal(t, 82, row.StoodDownBy, "by the second reply now")
	assert.NotNil(t, row.AnsweredOn)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 82))
	settle(t, b)
	require.Len(t, stub.requestBetas(), 1, "with both gone, the bot answers it")
	assert.Equal(t, "CUSTOMER: price?", lastText(t, stub, 0))
}

// T5 (D5, strict reading): the owner answers Q1 by hand; the bot then
// answers Q2, its request reading Q1 as context the owner answered, not as a
// question of its own. That reply answers Q2 alone: when the hand reply is
// deleted, Q1 is answered, and Q2 is not answered again.
func TestHandReply_ItsDeletionAfterABotReplyAnswersWhatThatReplyDidNot(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER Q1: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 82, customer, "CUSTOMER Q2: and delivery?"))
	settle(t, b)
	require.Len(t, stub.requestBetas(), 1, "the bot answers Q2")
	require.Equal(t, "CUSTOMER Q2: and delivery?", lastText(t, stub, 0))
	require.Equal(t, 81, storedRow(t, b, customer.ID, "CUSTOMER Q1: price?").StoodDownBy, "Q1 stays the owner's answered message")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 81))
	settle(t, b)

	require.Len(t, stub.requestBetas(), 2, "Q1 is answered")
	assert.Equal(t, "CUSTOMER Q1: price?", lastText(t, stub, 1), "by a request of its own")
	assert.Len(t, tg.sent(), 2, "Q2 is not answered again")
	q1 := storedRow(t, b, customer.ID, "CUSTOMER Q1: price?")
	assert.Zero(t, q1.StoodDownBy)
	assert.NotNil(t, q1.AnsweredOn, "by the bot now")
	assert.Equal(t, []string{"CUSTOMER Q2: and delivery?", "Open the Farm tab.", "CUSTOMER Q1: price?", "Open the Farm tab."},
		memoryIn(b, shopChat), "Q1 joins again after the reply that did not answer it")
}

// T5 (scoped r3 F4, TestR3S_AHandReplyDeletedWhileALaterShownTurnRuns): Q1
// stands down by the owner's hand reply; the bot's turn for Q2 is showing
// its reply when the hand reply is deleted. That turn finishes, and answers
// Q2 alone: Q1 is answered by a request of its own.
func TestHandReply_ItsDeletionWhileALaterQuestionsReplyIsShown(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, evStream(evTextBlock(0, "PART ONE"), evTextBlock(1, "PART TWO"), evMessageEnd("end_turn")), 4)
	b, tg := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER Q1: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))
	require.False(t, b.hasPendingIntake(shopChat))
	b.config.DebounceMs = 0
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 82, customer, "CUSTOMER Q2: delivery?"))
	}()
	require.Eventually(t, func() bool { return len(tg.sent()) == 1 }, 5*time.Second, time.Millisecond, "the Q2 reply is showing")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 81))
	open()
	<-done
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 2 }, 5*time.Second, time.Millisecond, "Q1 is answered")
	waitAllIdle(t, b)

	assert.Equal(t, "CUSTOMER Q2: delivery?", lastText(t, stub, 0))
	assert.Equal(t, "CUSTOMER Q1: price?", lastText(t, stub, 1))
	assert.Len(t, tg.sent(), 4, "two replies of two parts each")
}

// S4 and S5, crossing: the customer's later message (82) is handled before
// an earlier one (80), and the owner's reply (81) between them is handled
// last. The bot answers 82 alone, its request ending there; 80, answered by
// the owner, is not the bot's to cover. Once the owner deletes that reply,
// 80 is answered too.
func TestHandReply_ACrossingQuestionIsBroughtBackToo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 82, customer, "CUSTOMER: and delivery?"))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))
	settle(t, b)
	require.Len(t, stub.requestBetas(), 1)
	assert.Equal(t, "CUSTOMER: and delivery?", lastText(t, stub, 0), "the request ends with the message the bot answers")
	require.Equal(t, 81, storedRow(t, b, customer.ID, "CUSTOMER: price?").StoodDownBy)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 81))
	settle(t, b)

	require.Len(t, stub.requestBetas(), 2, "the owner's question comes back")
	assert.Contains(t, string(stub.body(t, 1)), "CUSTOMER: price?")
}

// S5 (I3): a question the bot answered before the owner's reply is not
// answered again when the reply is deleted.
func TestHandReply_ItsDeletionLeavesWhatTheBotAnswered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	waitAllIdle(t, b)
	require.Len(t, stub.requestBetas(), 1)
	b.handleUpdate(context.Background(), nil, ownerText(82, "OWNER: and it's $5"))

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 82))
	waitAllIdle(t, b)

	assert.Len(t, stub.requestBetas(), 1)
	assert.Len(t, tg.sent(), 1)
}

// S5: a deletion of the hand reply handled before the reply itself (both of
// one getUpdates batch): its tombstone keeps the reply from standing the bot
// down at all, and the question is answered once.
func TestHandReply_ItsDeletionHandledFirstStandsNoOneDown(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 81))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: wrong chat, sorry"))
	settle(t, b)

	require.Len(t, stub.requestBetas(), 1, "answered")
	assert.Len(t, tg.sent(), 1, "once")
	assert.False(t, storedAnywhere(t, b, "OWNER: wrong chat, sorry"))
	assert.Zero(t, storedRow(t, b, customer.ID, "CUSTOMER: price?").StoodDownBy)
}

// S5: a question handled after the hand reply that answered it never joined
// the conversation (S4); when that reply is deleted, it joins and is
// answered.
func TestHandReply_ItsDeletionBringsBackAQuestionHandledAfterIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	settle(t, b)
	require.Empty(t, stub.requestBetas())
	require.True(t, storedRow(t, b, customer.ID, "CUSTOMER: price?").Aside)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 81))
	settle(t, b)

	require.Len(t, stub.requestBetas(), 1, "answered")
	assert.Equal(t, "CUSTOMER: price?", lastText(t, stub, 0))
	assert.Len(t, tg.sent(), 1)
	assert.False(t, storedRow(t, b, customer.ID, "CUSTOMER: price?").Aside, "it joined the conversation")
}

// S5: the deletion of a hand reply after a restart still brings back what
// it answered: the rows record by which reply.
func TestHandReply_ItsDeletionAfterARestart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: wrong chat, sorry"))

	dropMemory(b, shopChat) // a restart
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 81))
	settle(t, b)

	require.Len(t, stub.requestBetas(), 1)
	assert.Equal(t, "CUSTOMER: price?", lastText(t, stub, 0))
	assert.Len(t, tg.sent(), 1)
}

// S5: the deletion of an away message (no hand reply) brings back nothing.
func TestHandReply_AnAwayMessagesDeletionBringsBackNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))
	away := ownerText(82, "AWAY: back at 9")
	away.BusinessMessage.IsFromOffline = true
	b.handleUpdate(context.Background(), nil, away)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 82))
	settle(t, b)

	assert.Empty(t, stub.requestBetas())
	assert.Equal(t, 81, storedRow(t, b, customer.ID, "CUSTOMER: price?").StoodDownBy)
}

// T9 (blind r3 F7, controller ruling): Telegram does not say who deleted a
// message, and in a private chat either side may delete any message for
// both: a customer deleting the owner's hand reply undoes its stand-down
// too, and the bot answers the question, once (TestProbeB3_CustomerDeletingOwnersReplyForcesAnswer).
func TestHandReply_TheCustomersDeletionOfTheOwnersReplyCountsToo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: call me"))
	require.False(t, b.hasPendingIntake(shopChat))
	waitAllIdle(t, b)
	require.Empty(t, stub.requestBetas())

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 81)) // the customer deleted it: nothing says so
	settle(t, b)

	require.Len(t, stub.requestBetas(), 1)
	assert.Equal(t, "CUSTOMER: price?", lastText(t, stub, 0))
	assert.Len(t, tg.sent(), 1)
}

// HC2-57: when a read of handRepliesDeleted fails (the hand replies kept,
// or the messages the deleted ones answered), the conversation and its
// deleted hand replies are kept in memory, and the tidy tick tries them
// again (retryHandReplies), each read again whole. At 647b7b0 nothing
// tried again: what they answered stayed stood down for good.

// standDownByHand has the owner's hand reply 81 stand the bot down on the
// customer's question 80.
func standDownByHand(t *testing.T, b *Bot) {
	t.Helper()
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: wrong chat, sorry"))
	require.False(t, b.hasPendingIntake(shopChat), "stood down")
}

// failReads fails the next times reads (every one, for a negative times)
// of messages, not Unscoped, whose WHERE clause holds want.
func failReads(t *testing.T, b *Bot, want string, times int32) {
	t.Helper()
	var left atomic.Int32
	left.Store(times)
	name := "test:fail_reads_" + want
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table != "messages" || tx.Statement.Unscoped ||
			!strings.Contains(fmt.Sprint(tx.Statement.Clauses["WHERE"].Expression), want) {
			return
		}
		if times < 0 || left.Add(-1) >= 0 {
			_ = tx.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove(name) })
}

// deleteHandReplyWhileAReadFails deletes hand reply 81, the restoration's
// read whose WHERE clause holds where failing once.
func deleteHandReplyWhileAReadFails(t *testing.T, b *Bot, logged *lockedBuffer, where, says string) {
	t.Helper()
	failReads(t, b, where, 1)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 81))
	settle(t, b)
	require.Contains(t, logged.String(), says, "the read that failed")
}

// tidyTick runs one tidy tick, waits for what it started off the tick, and
// flushes what that buffered (settle).
func tidyTick(t *testing.T, b *Bot) {
	t.Helper()
	b.sweepState()
	b.maintaining.Wait()
	settle(t, b)
}

func TestHandReply_ARestorationWhoseReadFailedIsTriedAgainByTheTick(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, read := range []struct{ name, where, says string }{
		{"the hand replies kept", "hand_reply = ?", "reading the owner's hand replies in chat"},
		{"the messages they answered", "stood_down_by IN", "reading the messages the owner's deleted hand reply answered"},
	} {
		t.Run(read.name, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			b, tg := historyTestBot(t, stub)
			_ = captureInfo(t)
			logged := captureErrorsLocked(t)
			standDownByHand(t, b)
			deleteHandReplyWhileAReadFails(t, b, logged, read.where, read.says)
			require.Empty(t, stub.requestBetas(), "not before the retry")
			require.Equal(t, 81, storedRow(t, b, customer.ID, "CUSTOMER: price?").StoodDownBy, "stood down still")

			tidyTick(t, b)
			require.Len(t, stub.requestBetas(), 1, "the question is answered")
			assert.Equal(t, "CUSTOMER: price?", lastText(t, stub, 0))
			assert.Len(t, tg.sent(), 1, "once")
			row := storedRow(t, b, customer.ID, "CUSTOMER: price?")
			assert.Zero(t, row.StoodDownBy)
			assert.NotNil(t, row.AnsweredOn, "by the bot now")
		})
	}
}
