package main

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// R5 (scoped F1; user decision D1): the business owner's hand reply in a
// Business chat answers the customer's messages before it, and the bot
// stands down: a waiting batch of only those messages is dropped, a running
// turn that has shown nothing stops silently, one that has shown something
// finishes, and media still waiting gives up. Automatic away and greeting
// messages (is_from_offline), another bot's messages and the owner's bot
// commands are no hand reply. business.answer_after_owner_reply turns it
// off; by default the bot stands down.

// answerAfterOwner turns the stand-down off, as the config does.
func answerAfterOwner(b *Bot) {
	b.config.Business.AnswerAfterOwnerReply = true
}

// RV1-10 inverted: the owner answers by hand while the customer's question
// waits in its quiet window: the bot does not answer it too.
func TestStandDown_AnOwnerReplyInTheWindow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)

	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))

	assert.False(t, b.hasPendingIntake(shopChat), "the waiting batch is dropped")
	if b.hasPendingIntake(shopChat) {
		flushAllPending(t, b)
	}
	waitAllIdle(t, b)
	assert.Empty(t, stub.requestBetas(), "no turn")
	assert.Empty(t, tg.sent(), "the customer gets one answer: the owner's")
	assert.Equal(t, []string{"CUSTOMER: price?", "OWNER: it's $5"}, memoryIn(b, shopChat))
	assert.NotNil(t, storedRow(t, b, customer.ID, "CUSTOMER: price?").AnsweredOn, "the question is answered")
	assert.Nil(t, storedRow(t, b, customer.ID, "OWNER: it's $5").AnsweredOn)
}

// R5: a customer message after the owner's reply is answered as usual, and
// its request holds the owner's reply.
func TestStandDown_ACustomerMessageAfterTheOwnersReplyIsAnswered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))

	b.handleUpdate(context.Background(), nil, businessText("bc1", 82, customer, "CUSTOMER: ok, two please"))
	flushAllPending(t, b)
	waitAllIdle(t, b)

	require.Len(t, stub.requestBetas(), 1)
	msgs := requestMessages(t, stub.body(t, 0))
	require.Len(t, msgs, 3)
	assert.Equal(t, "OWNER: it's $5", msgs[1].Text)
	assert.Equal(t, "assistant", msgs[1].Role)
	assert.Equal(t, "CUSTOMER: ok, two please", msgs[2].Text)
	assert.Len(t, tg.sent(), 1)

	dropMemory(b, shopChat) // after a restart, the first question is still answered
	b.handleUpdate(context.Background(), nil, businessText("bc1", 83, customer, "CUSTOMER: thanks"))
	flushAllPending(t, b)
	waitAllIdle(t, b)
	require.Len(t, stub.requestBetas(), 2)
	assert.Len(t, tg.sent(), 2)
}

// R5: the owner answers while the bot's turn runs and has shown nothing: it
// stops silently, sends and files nothing, and does not run again.
func TestStandDown_AnOwnerReplyWhileATurnRunsUnshown(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	b, tg := historyTestBot(t, stub)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, time.Millisecond)

	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))
	open()
	<-done
	waitAllIdle(t, b)

	assert.Len(t, stub.requestBetas(), 1, "no rerun")
	assert.Empty(t, tg.sent())
	assert.Equal(t, []string{"CUSTOMER: price?", "OWNER: it's $5"}, memoryIn(b, shopChat), "nothing filed")
}

// R5: the owner answers after the bot's reply has started to appear: the
// bot's turn finishes, as the customer has seen part of it.
func TestStandDown_AnOwnerReplyAfterTheTurnShowedSomething(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, answerStream("PART ONE", "PART TWO"), firstPartOut)
	b, tg := historyTestBot(t, stub)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	}()
	require.Eventually(t, func() bool { return len(tg.sent()) == 1 }, 5*time.Second, time.Millisecond, "the first part is out")

	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))
	open()
	<-done
	waitAllIdle(t, b)

	assert.Equal(t, []string{"PART ONE", "PART TWO"}, sentTexts(tg.sent), "the reply finishes")
	assert.Equal(t, []string{"CUSTOMER: price?", "PART ONE\n\nPART TWO", "OWNER: it's $5"}, memoryIn(b, shopChat))
}

// R5: an automatic away or greeting message (is_from_offline) is no hand
// reply: the question is answered.
func TestStandDown_AnAwayMessageIsNoReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	away := ownerText(81, "AWAY: we are closed, back at 9")
	away.BusinessMessage.IsFromOffline = true
	b.handleUpdate(context.Background(), nil, away)

	flushAllPending(t, b)
	waitAllIdle(t, b)

	require.Len(t, stub.requestBetas(), 1, "answered")
	role, text := stub.lastMessage(t, 0)
	assert.Equal(t, "user", role)
	assert.Equal(t, "CUSTOMER: price?", text)
	assert.Len(t, tg.sent(), 1)
}

// R5: a message another bot sent on behalf of the business account is kept
// as the business side (RM-11), but is no hand reply either.
func TestStandDown_AnotherBotsMessageIsTheBusinessSideButNoReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.selfID = 777000111
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	other := ownerText(81, "OTHER BOT: let me check")
	other.BusinessMessage.SenderBusinessBot = &models.User{ID: 999000222, IsBot: true, Username: "otherbot"}
	b.handleUpdate(context.Background(), nil, other)

	row := storedRow(t, b, customer.ID, "OTHER BOT: let me check")
	assert.False(t, row.IsUser, "kept as the business side")
	assert.Equal(t, roleBusinessOwner, row.UserRole)
	assert.Contains(t, memoryIn(b, shopChat), "OTHER BOT: let me check")
	flushAllPending(t, b)
	waitAllIdle(t, b)
	require.Len(t, stub.requestBetas(), 1, "the question is still answered")
	assert.Len(t, tg.sent(), 1)
}

// R5: the owner's bot command is no hand reply (R12).
func TestStandDown_AnOwnerCommandIsNoReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	b.handleUpdate(context.Background(), nil, ownerCommand(81, "/stats", len("/stats")))

	assert.True(t, b.hasPendingIntake(shopChat))
	flushAllPending(t, b)
	waitAllIdle(t, b)
	assert.Len(t, stub.requestBetas(), 1)
}

// R5: with business.answer_after_owner_reply the bot answers as before: the
// owner's reply, which came after the question, stays after the bot's reply,
// and the request still ends with the question (I1).
func TestStandDown_TurnedOffTheBotAnswersToo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	answerAfterOwner(b)
	errs := captureErrors(t)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)

	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))
	flushPending(t, b, customer.ID)
	waitIdle(t, b, customer.ID)

	require.Len(t, stub.requestBetas(), 1)
	role, text := stub.lastMessage(t, 0)
	assert.Equal(t, "user", role, "the request ends with a user message")
	assert.Equal(t, "CUSTOMER: price?", text)
	assert.NotContains(t, errs.String(), "BUG")
	assert.Equal(t, []string{"CUSTOMER: price?", "Open the Farm tab.", "OWNER: it's $5"}, memoryIn(b, shopChat))
	assert.Len(t, tg.sent(), 1)

	dropMemory(b, shopChat) // after a restart the owner's message is still not a reply
	b.handleUpdate(context.Background(), nil, businessText("bc1", 82, customer, "CUSTOMER: ok, two please"))
	flushPending(t, b, customer.ID)
	waitIdle(t, b, customer.ID)
	require.Len(t, stub.requestBetas(), 2)
	msgs := requestMessages(t, stub.body(t, 1))
	assert.Equal(t, []string{"user", "assistant", "assistant", "user"},
		[]string{msgs[0].Role, msgs[1].Role, msgs[2].Role, msgs[3].Role})
}

// R5: a sticker the customer sent before the owner's reply, still waiting
// for its turn behind the running one, gives up: it is answered by the
// owner's reply, and never reaches the model.
func TestStandDown_MediaWaitingBeforeTheOwnersReplyGivesUp(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	// The break ends the reply's run: it is shown while the turn still runs.
	stub, open := newGatedAnthropicStub(t, evStream(evTextBlock(0, "PART ONE"), evPartBreak(1), evMessageEnd("end_turn")), firstPartOut)
	b, tg := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 1000, 10000
	done := make(chan struct{}, 2)
	go func() {
		b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "TEXT first"))
		done <- struct{}{}
	}()
	require.Eventually(t, func() bool { return len(tg.sent()) == 1 }, 5*time.Second, time.Millisecond, "shown: it finishes")
	go func() {
		b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 2,
			Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
			Sticker: &models.Sticker{FileID: "stk", Emoji: "😀"}}})
		done <- struct{}{}
	}()
	waitForMediaWaiter(t, b, customer.ID)

	b.handleUpdate(context.Background(), nil, ownerText(3, "OWNER: got it, thanks!"))
	open()
	<-done
	<-done
	waitAllIdle(t, b)

	assert.Len(t, stub.requestBetas(), 1, "the sticker never called the model")
	assert.NotContains(t, memoryIn(b, shopChat), "Sent a sticker: 😀")
	assert.Equal(t, []string{"PART ONE"}, sentTexts(tg.sent))
}

// R5: the setting is a JSON boolean in the business block, off when absent.
func TestConfig_BusinessAnswerAfterOwnerReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	dir := t.TempDir()
	write := func(business string) string {
		path := dir + "/shop.json"
		require.NoError(t, os.WriteFile(path, []byte(`{"id":"shop","telegram_token":"t","model":"m","active":true,
			"messages_per_hour":1,"messages_per_day":1`+business+`}`), 0o600))
		return path
	}
	cfg, err := loadConfig(write(`,"business":{"answer_after_owner_reply":true}`))
	require.NoError(t, err)
	assert.True(t, cfg.Business.AnswerAfterOwnerReply)
	b := &Bot{config: cfg}
	assert.False(t, b.standsDownForOwner())

	cfg, err = loadConfig(write(`,"business":{}`))
	require.NoError(t, err)
	b.config = cfg
	assert.True(t, b.standsDownForOwner(), "the default stands down")
	cfg, err = loadConfig(write(``))
	require.NoError(t, err)
	b.config = cfg
	assert.True(t, b.standsDownForOwner(), "no business block at all stands down too")

	_, err = loadConfig(write(`,"business":{"answer_after_owner_reply":"yes"}`))
	assert.Error(t, err, "a non-boolean is refused")
}

// R5: a customer message collected behind a turn that had shown something,
// from before the owner's reply, was answered by that reply: it does not
// run once the turn is done.
func TestStandDown_WorkCollectedBeforeTheOwnersReplyDoesNotRun(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, answerStream("PART ONE", "PART TWO"), firstPartOut)
	b, tg := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 1000, 10000
	logged := captureInfo(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	}()
	require.Eventually(t, func() bool { return len(tg.sent()) == 1 }, 5*time.Second, time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 81, customer, "CUSTOMER: and shipping?"))
	require.NotNil(t, collectedBehind(b, shopChat))

	b.handleUpdate(context.Background(), nil, ownerText(82, "OWNER: $5, shipping is free"))
	open()
	<-done
	waitAllIdle(t, b)

	assert.Len(t, stub.requestBetas(), 1, "the collected message, answered by the owner, does not run")
	assert.Equal(t, []string{"PART ONE", "PART TWO"}, sentTexts(tg.sent))
	assert.NotContains(t, logged.String(), "nothing is left to answer", "no turn even starts for it")
}

// R5: a memory loaded from the database takes a message marked answered
// for answered, though no bot reply follows it: the owner's reply answered
// it (D1), or a reply stored aside did.
func TestStandDown_AReloadKeepsWhatTheOwnerAnswered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	now := time.Now()
	messages := []Message{
		{IsUser: true, Text: "Q1", Seq: 1, AnsweredOn: &now},
		{IsUser: false, UserRole: roleBusinessOwner, Text: "OWNER", Seq: 2},
		{IsUser: true, Text: "Q2", Seq: 3},
	}
	assert.Equal(t, uint64(1), reloadedAnsweredThrough(messages))
	messages[2].AnsweredOn = &now
	assert.Equal(t, uint64(3), reloadedAnsweredThrough(messages))
}

// R10: the shipped config template carries the Business block, with its
// neutral defaults: no one but the owner, and the owner's reply stands the
// bot down.
func TestConfig_TheTemplateHasTheBusinessBlock(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	if _, err := os.Stat("config/default.json"); os.IsNotExist(err) {
		t.Skip("config/ is not part of this copy of the tree")
	}
	cfg, err := loadConfig("config/default.json")
	require.NoError(t, err)
	require.NotNil(t, cfg.Business)
	assert.Empty(t, cfg.Business.AllowedConnectionUsers)
	assert.False(t, cfg.Business.AnswerAfterOwnerReply)
	assert.NoError(t, cfg.Business.validate())
}

// T11 (scoped r3 RS-2, TestR3S_TheOffSwitchHoldsAfterARestart): with
// business.answer_after_owner_reply set, the owner's hand reply is still
// recorded as one, and a memory loaded after a restart reloads it as the
// conversation's boundary; the off switch still keeps a question handled
// after it from being refused: the bot answers it.
func TestStandDown_TheOffSwitchHoldsAfterARestart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.Business.AnswerAfterOwnerReply = true
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))
	dropMemory(b, shopChat) // a restart
	require.Equal(t, 81, b.getOrCreateChatMemory(shopChat).handReplyID, "the boundary reloads")

	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	waitAllIdle(t, b)

	require.Len(t, stub.requestBetas(), 1, "with the switch on, the bot answers")
	assert.Equal(t, "CUSTOMER: price?", lastText(t, stub, 0))
	assert.Len(t, tg.sent(), 1)
	assert.Zero(t, storedRow(t, b, customer.ID, "CUSTOMER: price?").StoodDownBy)
}
