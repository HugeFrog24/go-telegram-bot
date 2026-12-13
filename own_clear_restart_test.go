package main

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// HC2-64: a clear of one sender's messages (their own /clear, or an admin's
// /clear <user_id>) during a turn that read one of those messages, answered
// or not, deals with the turn as a whole clear or a deletion does: having
// shown nothing, the turn restarts without them; committed, it finishes
// with its reply set aside (not nowhere: only a clear of the whole
// conversation wants that, D7). In a Business chat the customer's own
// clears draw on the restart budgets deletions draw on (L5); elsewhere a
// clear's restarts are not bounded.

// HC2-64 (the digest's first probe): member 7001's own /clear (16) lands
// while the turn answering member 7002's question (14) runs, having read
// 7001's answered message: the turn restarts, and its answer is written
// from a request that holds nothing the clear took.
func TestClear_AnOwnClearRestartsAnothersTurnThatReadWhatItClears(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	b, tg := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	member := createUserWithRole(t, b, 7001, "member", "user")
	asker := createUserWithRole(t, b, 7002, "asker", "user")
	storeTextFrom(t, b, groupChatID, member, "A5: OLD-SECRET of the member")
	answerInTurn(t, b, groupChatID, "R5: the answer to it")

	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 14, asker, "Q14: the asker's question"))
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, 5*time.Millisecond)
	require.Contains(t, string(stub.body(t, 0)), "OLD-SECRET", "the turn read the member's message")
	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 16, member, "/clear"))
	require.False(t, liveRow(t, b, "A5: OLD-SECRET of the member"))
	open()
	<-done
	waitAllIdle(t, b)

	last := len(stub.requestBetas()) - 1
	require.GreaterOrEqual(t, last, 1, "the turn restarted")
	assert.Equal(t, "Q14: the asker's question", lastText(t, stub, last))
	assert.NotContains(t, string(stub.body(t, last)), "OLD-SECRET", "the restarted request holds nothing the clear took")
	assert.Equal(t, 1, noticesSent(tg.sent(), "Open the Farm tab."), "one answer")
	assert.True(t, answeredRow(t, b, "Q14: the asker's question"))
	assert.Equal(t, []string{"R5: the answer to it", "Q14: the asker's question", "Open the Farm tab."},
		memoryIn(b, chatKey(groupChatID)))
}

// HC2-64 (the digest's second probe, the table's case): a member's late own
// /clear (10) lands while the turn for their own later message (14) runs,
// having read their older, answered message, which the clear takes: the
// turn restarts without it, and the later message, which the clear keeps,
// is answered once.
func TestClear_ALateOwnClearRestartsTheSendersLaterTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	b, tg := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	member := createUserWithRole(t, b, 7001, "member", "user")
	storeTextFrom(t, b, groupChatID, member, "A5: OLD-SECRET of the member")
	answerInTurn(t, b, groupChatID, "R5: the answer to it")

	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 14, member, "M14: after the clear"))
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, 5*time.Millisecond)
	require.Contains(t, string(stub.body(t, 0)), "OLD-SECRET")
	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, member, "/clear"))
	require.False(t, liveRow(t, b, "A5: OLD-SECRET of the member"), "the late own clear took it")
	require.True(t, liveRow(t, b, "M14: after the clear"), "but not what was sent after it")
	open()
	<-done
	waitAllIdle(t, b)

	last := len(stub.requestBetas()) - 1
	require.GreaterOrEqual(t, last, 1, "the turn restarted")
	assert.Equal(t, "M14: after the clear", lastText(t, stub, last))
	assert.NotContains(t, string(stub.body(t, last)), "OLD-SECRET", "the restarted request holds nothing the clear took")
	assert.Equal(t, 1, noticesSent(tg.sent(), "Open the Farm tab."), "one answer")
	assert.True(t, answeredRow(t, b, "M14: after the clear"))
}

// HC2-64: a committed turn answering member 7002's question read member
// 7001's answered message, which 7001's own /clear takes: the turn finishes,
// its reply stored aside, out of the conversation, as a deletion or a whole
// clear leaves it; not nowhere (9e149b8: only a clear of the whole
// conversation wants that), and the question counts as answered.
func TestClear_AnOwnClearSetsAsideTheReplyOfACommittedTurnThatReadWhatItClears(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	k := chatKey(groupChatID)
	member := createUserWithRole(t, b, 7001, "member", "user")
	asker := createUserWithRole(t, b, 7002, "asker", "user")
	joinedQuestion(t, b, k, member, 5, "A5: OLD-SECRET of the member")
	answerInTurn(t, b, groupChatID, "R5: the answer to it")
	joinedQuestion(t, b, k, asker, 14, "Q14: the asker's question")
	turn, _, ok := b.beginTextTurn(textReq(groupChatID), b.newestAnswerableSeqInChat(k))
	require.True(t, ok)
	b.snapshotForTurn(turn, b.getOrCreateChatMemory(k))
	b.markCommitted(turn) // its draft is on screen

	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 16, member, "/clear"))
	_, err := b.recordTurnReply(turn, k, "REPLY-S: OLD-SECRET noted")
	require.NoError(t, err)
	b.finishTurn(turn)
	waitAllIdle(t, b)

	require.True(t, storedAnywhere(t, b, "REPLY-S: OLD-SECRET noted"), "stored aside, not nowhere")
	assert.True(t, rowByText(t, b, "REPLY-S: OLD-SECRET noted").Aside)
	assert.Equal(t, []string{"R5: the answer to it", "Q14: the asker's question"}, memoryIn(b, k), "out of the conversation")
	assert.True(t, answeredRow(t, b, "Q14: the asker's question"))
	assert.Empty(t, stub.requestBetas(), "and is not answered again")
}

// HC2-64, L5: the customer's own clears in a Business chat draw on the
// restart budgets deletions draw on. The first (3), within the budget,
// restarts the turn, which read the answered messages it takes; the second
// (5), past it, still stops the turn, before what it clears leaves memory,
// and its rerun waits for the budget: it answers then, without what either
// clear took.
func TestRestart_ACustomersOwnClearsDrawOnTheBudget(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	model := &holdingModel{}
	model.hold.Store(true)
	b := restartBot(t, model, []string{"bc1"}, 10)
	t.Cleanup(model.open) // a failing test lets its held answer end before the stub closes
	logs := captureInfo(t)
	b.restartBudget = restartRules{convBurst: 1, convEvery: 500 * time.Millisecond, userBurst: 6, userEvery: 10 * time.Millisecond}
	go b.handleUpdate(context.Background(), nil, businessText("bc1", 100, customer, "Q: the question"))
	heldRequest(t, b, model, shopChat, 1)
	b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 3, customer, "/clear")) // within the budget: restarts
	heldRequest(t, b, model, shopChat, 2)
	require.NotContains(t, model.requests()[1], "OLD-bc1-2\"", "the restart reads memory without what the clear took")
	model.hold.Store(false)
	b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 5, customer, "/clear")) // past it: stopped, its rerun deferred
	require.Eventually(t, func() bool { return chatIdle(b, customer.ID) }, 5*time.Second, time.Millisecond)
	assert.Len(t, model.requests(), 2, "no rerun at once")
	require.Eventually(t, func() bool { return len(model.requests()) == 3 }, 5*time.Second, 10*time.Millisecond, "the deferred rerun runs")
	waitAllIdle(t, b)
	assert.Contains(t, logs.String(), "past its restart budget")
	assert.NotNil(t, answeredOn(t, b, storedRow(t, b, customer.ID, "Q: the question").ID), "and answers")
	assert.NotContains(t, model.requests()[2], "OLD-bc1-4\"", "without what the second clear took")
}

// historyFrom joins messages OLD-1 to OLD-n from from in conversation k,
// sent as Telegram messages 1 to n, and answers them.
func historyFrom(t *testing.T, b *Bot, k convKey, from *models.User, n int) {
	t.Helper()
	for id := 1; id <= n; id++ {
		joinedQuestion(t, b, k, from, id, fmt.Sprintf("OLD-%d", id))
	}
	answerIn(t, b, k, "answered")
}

// HC2-64: in a group, a member's own clears restart a turn that read what
// they take as often as they come: only a Business chat's are bounded
// (L5). The budget is one restart, and two own clears each restart the
// turn at once.
func TestRestart_AnOwnClearInAGroupDrawsOnNoBudget(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	model := &holdingModel{}
	model.hold.Store(true)
	b, _ := historyTestBot(t, nil)
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL(model.serve(t)), option.WithAPIKey("test"), option.WithMaxRetries(0))
	t.Cleanup(model.open) // a failing test lets its held answer end before the stub closes
	b.config.MessagePerHour, b.config.MessagePerDay = 1000, 1000
	logs := captureInfo(t)
	b.restartBudget = restartRules{convBurst: 1, convEvery: time.Hour, userBurst: 1, userEvery: time.Hour}
	k := chatKey(groupChatID)
	member := createUserWithRole(t, b, 7001, "member", "user")
	asker := createUserWithRole(t, b, 7002, "asker", "user")
	historyFrom(t, b, k, member, 10)
	go b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 100, asker, "Q: the question"))
	heldRequest(t, b, model, k, 1)
	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 3, member, "/clear"))
	heldRequest(t, b, model, k, 2)
	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 5, member, "/clear"))
	heldRequest(t, b, model, k, 3)
	model.open()
	waitAllIdle(t, b)

	assert.NotContains(t, logs.String(), "past its restart budget")
	requests := model.requests()
	assert.Len(t, requests, 3, "two restarts, each at once")
	assert.NotContains(t, requests[2], "OLD-4\"", "the last holds nothing either clear took")
	assert.True(t, answeredRow(t, b, "Q: the question"))
}

// HC2-64: an admin's /clear <user_id>, sent from another chat, lands while
// the group's turn answering member 7002's question runs, having read
// member 7001's answered message: the turn restarts without it, as for
// 7001's own clear.
func TestClear_AnAdminsUserClearRestartsATurnThatReadTheTargetsMessage(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	b, tg := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	admin := createUserWithRole(t, b, 301, "botadmin", "admin")
	member := createUserWithRole(t, b, 7001, "member", "user")
	asker := createUserWithRole(t, b, 7002, "asker", "user")
	storeTextFrom(t, b, groupChatID, member, "A5: OLD-SECRET of the member")
	answerInTurn(t, b, groupChatID, "R5: the answer to it")

	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 14, asker, "Q14: the asker's question"))
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, 5*time.Millisecond)
	require.Contains(t, string(stub.body(t, 0)), "OLD-SECRET")
	b.handleUpdate(context.Background(), nil, privateCommand(admin, 20, "/clear 7001"))
	require.False(t, liveRow(t, b, "A5: OLD-SECRET of the member"))
	open()
	<-done
	waitAllIdle(t, b)

	last := len(stub.requestBetas()) - 1
	require.GreaterOrEqual(t, last, 1, "the turn restarted")
	assert.NotContains(t, string(stub.body(t, last)), "OLD-SECRET", "the restarted request holds nothing the clear took")
	assert.Equal(t, 1, noticesSent(tg.sent(), "Open the Farm tab."), "one answer")
	assert.True(t, answeredRow(t, b, "Q14: the asker's question"))
}

// HC2-64, L5: an admin's /clear <user_id> draws on no restart budget, in a
// Business chat too. The business owner's message (50), which the turn
// read, is the one an admin's clear naming the owner takes there; a
// deletion has taken the conversation's one restart first, and the admin's
// clear still restarts the turn at once.
func TestRestart_AnAdminsUserClearDrawsOnNoBudget(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	model := &holdingModel{}
	model.hold.Store(true)
	b := restartBot(t, model, []string{"bc1"}, 10)
	t.Cleanup(model.open) // a failing test lets its held answer end before the stub closes
	logs := captureInfo(t)
	b.restartBudget = restartRules{convBurst: 1, convEvery: time.Hour, userBurst: 6, userEvery: time.Hour}
	admin := createUserWithRole(t, b, 301, "botadmin", "admin")
	b.handleUpdate(context.Background(), nil, ownerText(50, "OWNER-50: the code is 77"))
	waitAllIdle(t, b)
	go b.handleUpdate(context.Background(), nil, businessText("bc1", 100, customer, "Q: the question"))
	heldRequest(t, b, model, shopChat, 1)
	require.Contains(t, model.requests()[0], "OWNER-50")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 1)) // takes the conversation's one restart
	heldRequest(t, b, model, shopChat, 2)
	b.handleUpdate(context.Background(), nil, privateCommand(admin, 20, fmt.Sprintf("/clear %d", shop.ID)))
	heldRequest(t, b, model, shopChat, 3)
	model.open()
	waitAllIdle(t, b)

	assert.NotContains(t, logs.String(), "past its restart budget")
	requests := model.requests()
	assert.Len(t, requests, 3, "two restarts, each at once")
	assert.NotContains(t, requests[2], "OWNER-50", "the last holds nothing the clear took")
	assert.NotNil(t, answeredOn(t, b, storedRow(t, b, customer.ID, "Q: the question").ID))
}
