package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// HC2-72 F1 (option b): a deletion of a message no row stands for takes the
// conversation's possibly delivered replies on a guess (ruling R-f), from
// the database and memory; the reply being written, whose turn read one of
// them, goes on. A deletion that names such a reply's own message, placed,
// still restarts that turn, as a /clear of what it read would.

// uncertainReply is the possibly delivered reply these tests file.
const uncertainReply = "Order 77 ships Monday."

// turnOverAnUncertainReply files uncertainReply, answering message 1, into
// the shop chat's memory (as Telegram message ids, when given), then starts
// the customer's question sent as 50, whose turn reads it and waits for
// open; every send is recorded.
func turnOverAnUncertainReply(t *testing.T, ids ...int) (b *Bot, stub *anthropicStub, sends *sendStub, open func(), done chan struct{}) {
	t.Helper()
	stub, open = newGatedAnthropicStub(t, answerStream("Order 78 ships Tuesday."), 1)
	b, _ = historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	sends = installSends(b.tgBot.(*MockTelegramClient), nil)
	maybeRow(t, b, shopChat, uncertainReply, 1, ids...)
	done = make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 50, customer, "And order 78?"))
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, 5*time.Millisecond)
	require.True(t, requestHas(t, stub, 0, uncertainReply), "the turn read the uncertain reply")
	return b, stub, sends, open, done
}

// guessedDeletion deletes message 3000, which no row stands for, during the
// turn turnOverAnUncertainReply started, with its rows' read failing when
// owed says so, and lets the turn go on: the deletion takes the uncertain
// reply on a guess, out of memory at once, and the turn goes on, one
// request.
func guessedDeletion(t *testing.T, owed bool) {
	t.Helper()
	b, stub, sends, open, done := turnOverAnUncertainReply(t)
	if owed {
		failRowsRead(t, b.db, "json_each")
	}
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 3000))
	assert.NotContains(t, memoryIn(b, shopChat), uncertainReply, "the guess takes it out of memory")
	open()
	<-done
	waitAllIdle(t, b)

	assert.Len(t, stub.requestBetas(), 1, "the reply being written goes on")
	assert.Equal(t, []string{"Order 78 ships Tuesday."}, deliveredTexts(sends))
	assert.NotContains(t, memoryIn(b, shopChat), uncertainReply)
	if !owed {
		assert.False(t, storedAnywhere(t, b, uncertainReply), "and out of the database")
	}
}

// The red, as the deletion's rows are read (applyDeletion's memory step).
// At fdd197a the turn restarted.
func TestBusiness_AGuessedDeletionLeavesTheReplyBeingWritten(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	guessedDeletion(t, false)
}

// The red, as the deletion is owed, its rows' read failing (fileUnread's
// memory step). At fdd197a the turn restarted.
func TestBusiness_AGuessedDeletionOwedLeavesTheReplyBeingWritten(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	guessedDeletion(t, true)
}

// A pin: a deletion that names the uncertain reply's own message (2001: a
// part of it went out with its id) is placed, not a guess: the turn that
// read the reply restarts without it.
func TestBusiness_APlacedDeletionOfAnUncertainReplyStillRestartsTheTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, open, done := turnOverAnUncertainReply(t, 2001)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2001))
	open()
	<-done
	waitAllIdle(t, b)

	assert.Len(t, stub.requestBetas(), 2, "the turn restarted")
	assert.False(t, requestHas(t, stub, 1, uncertainReply), "without the deleted reply")
	assert.False(t, storedAnywhere(t, b, uncertainReply))
}
