package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// HC2-67a: a reply records the newest message it answers (AnswersTelegramID,
// D7) though later messages trimmed that message out of the window before
// the reply was filed: its turn recorded the user messages it read
// unanswered (readUnanswered), and fileReply reads those the window trimmed
// since (trimmedOf) with memory.

// trimmedQuestion runs a turn for the member's question 50 in the group, a
// window of two messages, which alice's chatter (A60, A61) trims the
// question out of while the turn asks the model; the reply goes out as 1000.
func trimmedQuestion(t *testing.T) *Bot {
	t.Helper()
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	numberSends(b.tgBot.(*MockTelegramClient))
	b.memorySize = 1 // a window of two messages
	member := createUserWithRole(t, b, 7001, "member", "user")
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 50, member, "M50: the question"))
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, 5*time.Millisecond)
	storeTextFrom(t, b, groupChatID, alice, "A60: chatter")
	storeTextFrom(t, b, groupChatID, alice, "A61: more chatter")
	require.NotContains(t, memoryIn(b, chatKey(groupChatID)), "M50: the question", "trimmed from the window")
	open()
	<-done
	waitAllIdle(t, b)
	return b
}

// The digest's probe: the reply knows it answered message 50.
func TestReply_KnowsTheQuestionTheWindowTrimmedBeforeItWasFiled(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := trimmedQuestion(t)

	reply := rowByText(t, b, "Open the Farm tab.")
	assert.Equal(t, 50, reply.AnswersTelegramID, "the reply answered message 50")
}

// D7 with it: a late whole /clear sent after the question (55), though
// before the reply went out (1000), takes the reply with the question: it
// answered nothing the clear leaves.
func TestClear_ALateClearTakesAReplyWhoseQuestionTheWindowTrimmed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := trimmedQuestion(t)
	admin := createUserWithRole(t, b, 301, "groupadmin", "admin")
	require.True(t, liveRow(t, b, "Open the Farm tab."))

	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 55, admin, "/clear"))
	waitAllIdle(t, b)

	assert.False(t, liveRow(t, b, "M50: the question"))
	assert.False(t, liveRow(t, b, "Open the Farm tab."), "the reply to the cleared question goes with it")
	assert.NotContains(t, memoryIn(b, chatKey(groupChatID)), "Open the Farm tab.")
	dropMemory(b, chatKey(groupChatID))
	assert.NotContains(t, memoryIn(b, chatKey(groupChatID)), "Open the Farm tab.", "a reload agrees")
}
