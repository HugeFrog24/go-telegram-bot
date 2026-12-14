package main

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Ruling R-f, revised (blind H-A r2 #2, scoped r3 D1): in a Business chat,
// a reply a part of which may have reached the customer, but whose Telegram
// id the bot does not know (its send failed once the request was out, R-e),
// is filed as any reply: stored, in later requests' context, so the model
// does not answer its question again, and what it covered is answered (I3).
// A deletion there of a message the bot has no row of, newer than the
// message the reply answers, takes it, from memory and the database: the
// customer's deletion of that message cannot name it otherwise. The rows are
// the bot's own record of an uncertain message, so taking them on such a
// deletion loses nothing of the customer's.

// postedButLost makes the shop's sends time out once their request is out:
// every one, or with firstOnly the first alone, the rest going out as
// ordinary messages from 2001.
func postedButLost(b *Bot, firstOnly bool) *sendStub {
	mock := b.tgBot.(*MockTelegramClient)
	sends := installSends(mock, nil)
	inner := mock.SendMessageFunc
	var calls atomic.Int32
	mock.SendMessageFunc = func(ctx context.Context, p *bot.SendMessageParams) (*models.Message, error) {
		if calls.Add(1) == 1 || !firstOnly {
			return nil, wroteThenFailed(ctx, context.DeadlineExceeded) // Telegram posted it, as 2001, but its answer was lost
		}
		return inner(ctx, p)
	}
	return sends
}

// Blind P8 inverted: the customer deletes the bot's message, which the bot
// never learned the id of; the reply leaves the database.
func TestBusiness_ACustomersDeletionTakesAPossiblyDeliveredReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const reply = "Noted: you live at 1 Main St."
	b, _ := historyTestBot(t, newAnthropicStub(t, answerStream(reply)))
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	postedButLost(b, false)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "My address is 1 Main St"))
	waitAllIdle(t, b)
	require.True(t, storedAnywhere(t, b, reply), "the reply that may have reached the customer is kept")
	require.Contains(t, memoryIn(b, shopChat), reply, "in the conversation")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2001))
	waitAllIdle(t, b)

	assert.False(t, storedAnywhere(t, b, reply), "the deleted reply leaves the database")
	assert.NotContains(t, memoryIn(b, shopChat), reply, "and the conversation")
	assert.True(t, answeredRow(t, b, "My address is 1 Main St"), "what it answered stays answered")
}

// Scoped r3 S5 inverted: the reply is in the conversation, so the next
// request holds the first question with its answer after it, and the model
// is not led to answer it again; its question, answered, is not answered
// again either.
func TestBusiness_APossiblyDeliveredReplyStaysInContext(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, answerStream("Order 77 ships Monday."), answerStream("Order 78 ships Tuesday."))
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	sends := postedButLost(b, true)

	b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "When does order 77 ship?"))
	waitAllIdle(t, b)
	row := rowByText(t, b, "Order 77 ships Monday.")
	assert.False(t, row.Aside, "filed as any reply")
	assert.True(t, row.PossiblyDelivered)
	assert.Equal(t, []string{"When does order 77 ship?", "Order 77 ships Monday."}, memoryIn(b, shopChat), "in the conversation, after its question")
	assert.True(t, answeredRow(t, b, "When does order 77 ship?"), "its question counts as answered")

	b.handleUpdate(context.Background(), nil, businessText("bc1", 3, customer, "And order 78?"))
	waitAllIdle(t, b)

	require.Len(t, stub.requestBetas(), 2, "one request for each question")
	assert.True(t, requestHas(t, stub, 1, "When does order 77 ship?"), "the first question is in context")
	assert.True(t, requestHas(t, stub, 1, "Order 77 ships Monday."), "and so is its answer")
	_, last := stub.lastMessage(t, 1)
	assert.Equal(t, "And order 78?", last)
	_, sent := sends.snapshot()
	assert.Equal(t, []string{"Order 78 ships Tuesday."}, sent, "and only the new question is answered")
}

// A deletion handled while the send is still out, before the bot files the
// reply, takes it as well: the reply, filed after it, finds it; but not one
// of a message older than the one the reply answers.
func TestBusiness_ADeletionWhileThePossiblyDeliveredSendIsOutTakesIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, deleted := range []int{2001, 7} {
		t.Run(fmt.Sprintf("message %d deleted", deleted), func(t *testing.T) {
			const reply = "Noted: you live at 1 Main St."
			b, _ := historyTestBot(t, newAnthropicStub(t, answerStream(reply)))
			b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
			b.tgBot.(*MockTelegramClient).SendMessageFunc = func(ctx context.Context, _ *bot.SendMessageParams) (*models.Message, error) {
				b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, deleted)) // the customer deletes a message at once
				return nil, wroteThenFailed(ctx, context.DeadlineExceeded)
			}

			b.handleUpdate(context.Background(), nil, businessText("bc1", 50, customer, "My address is 1 Main St"))
			waitAllIdle(t, b)

			assert.Equal(t, deleted < 50, storedAnywhere(t, b, reply), "the reply is kept only when the deleted message cannot be it")
			assert.Equal(t, deleted < 50, slices.Contains(memoryIn(b, shopChat), reply), "in the conversation as well")
			assert.True(t, answeredRow(t, b, "My address is 1 Main St"), "what it answered is answered")
		})
	}
}

// How far back a deletion reaches: a message the bot has no row of that is
// older than the message the reply answers cannot be the reply's, and does
// not take it; nor does a deletion of a message the bot has a row of; one of
// a newer message the bot has no row of does, and only the reply that may
// have gone out as it, however long ago it was filed.
func TestBusiness_HowFarBackADeletionTakesAPossiblyDeliveredReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, answerStream("Order 77 ships Monday."), answerStream("Order 78 ships Tuesday."))
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	postedButLost(b, true)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 50, customer, "When does order 77 ship?"))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 60, customer, "And order 78?"))
	waitAllIdle(t, b)
	require.True(t, storedAnywhere(t, b, "Order 77 ships Monday."))
	require.Equal(t, []string{"Order 77 ships Monday.", "Order 78 ships Tuesday."}, filedReplies(t, b, shopChat), "the second reply went out as 2001")
	require.Equal(t, 2001, rowByText(t, b, "Order 78 ships Tuesday.").TelegramMessageID)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 7)) // sent before the bot knew the chat
	waitAllIdle(t, b)
	assert.True(t, storedAnywhere(t, b, "Order 77 ships Monday."), "an older message is not the reply's")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 60)) // the customer's own, which the bot holds
	waitAllIdle(t, b)
	assert.True(t, storedAnywhere(t, b, "Order 77 ships Monday."), "a message the bot holds is not the reply's")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 55))
	waitAllIdle(t, b)
	assert.False(t, storedAnywhere(t, b, "Order 77 ships Monday."), "a newer one it holds no row of may be")
	assert.NotContains(t, memoryIn(b, shopChat), "Order 77 ships Monday.", "it leaves the conversation too")
	assert.True(t, storedAnywhere(t, b, "Order 78 ships Tuesday."), "the reply with its id stays")
	assert.Contains(t, memoryIn(b, shopChat), "Order 78 ships Tuesday.")
}

// Blind H-A r3 #4: the bot's own status line in a Business chat is no row's
// message, and the bot deletes it itself; Telegram's echo of that deletion
// (deleted_business_messages) names a message no row stands for, newer than
// the one a possibly delivered reply answers, but it is the bot's own: it
// takes no reply. A deletion of a message the bot knows nothing of still
// does.
func TestBusiness_TheBotsOwnStatusLineDeletionTakesNoReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const reply = "Order 77 ships Monday."
	b, _ := historyTestBot(t, newAnthropicStub(t, answerStream(reply)))
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	postedButLost(b, false)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "When does order 77 ship?"))
	waitAllIdle(t, b)
	require.True(t, rowByText(t, b, reply).PossiblyDelivered)

	// A later turn's status line: shown as message 4242, then deleted by the
	// bot.
	mock := b.tgBot.(*MockTelegramClient)
	var shown, deleted atomic.Int32
	mock.SendMessageFunc = func(context.Context, *bot.SendMessageParams) (*models.Message, error) {
		shown.Add(1)
		return &models.Message{ID: 4242}, nil
	}
	mock.DeleteBusinessMessagesFunc = func(_ context.Context, p *bot.DeleteBusinessMessagesParams) (bool, error) {
		assert.Equal(t, []int{4242}, p.MessageIDs)
		deleted.Add(1)
		return true, nil
	}
	b.statusFirstDelay = time.Millisecond
	line := b.newStatusLine(context.Background(), context.Background(), replyTarget{chatID: customer.ID, businessConnectionID: "bc1", shared: true})
	line.start()
	line.note("Looking up order 77...")
	require.Eventually(t, func() bool { return shown.Load() > 0 }, 5*time.Second, 2*time.Millisecond, "the status line is shown")
	line.close()
	require.Equal(t, int32(1), deleted.Load(), "the bot deleted its status line")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4242)) // Telegram's echo of it
	waitAllIdle(t, b)
	assert.True(t, storedAnywhere(t, b, reply), "the bot's own deletion takes no reply")
	assert.Contains(t, memoryIn(b, shopChat), reply)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4300))
	waitAllIdle(t, b)
	assert.False(t, storedAnywhere(t, b, reply), "a deletion of a message the bot knows nothing of takes it")
	assert.NotContains(t, memoryIn(b, shopChat), reply)
}

// Scoped H-B1 M6: a message refused before anything of it was stored (the
// rate limit, the command limit, a command for another bot, an album the
// rate limit refused) has no row, but the bot saw it: a customer's deletion
// of it, within a tombstone's life, is not of a message the bot knows
// nothing of, and takes no possibly delivered reply. Past that, it is
// forgotten, as a tombstone is, and such a deletion takes it again.
func TestBusiness_ADeletionOfARefusedMessageTakesNoReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const reply = "Order 77 ships Monday."
	for _, c := range []struct {
		name    string
		refused func(b *Bot)
		ids     []int
	}{
		{"over the rate limit", func(b *Bot) {
			banFor(b, customer.ID, time.Hour)
			b.handleUpdate(context.Background(), nil, businessText("bc1", 50, customer, "and order 78?"))
		}, []int{50}},
		{"over the command limit", func(b *Bot) {
			for i := range commandsPerMinute + 1 {
				b.handleUpdate(context.Background(), nil, businessCommandFrom(customer, 45+i, "/whoami"))
			}
		}, []int{45 + commandsPerMinute}},
		{"a form no one may use in a Business chat", func(b *Bot) {
			b.handleUpdate(context.Background(), nil, businessCommandFrom(customer, 50, "/clear_hard 9999"))
		}, []int{50}},
		{"a command for another bot", func(b *Bot) {
			u := businessCommandFrom(customer, 50, "/start@OtherBot")
			u.BusinessMessage.Entities = []models.MessageEntity{{Type: "bot_command", Offset: 0, Length: len("/start@OtherBot")}}
			b.handleUpdate(context.Background(), nil, u)
		}, []int{50}},
		{"an album over the rate limit", func(b *Bot) {
			banFor(b, customer.ID, time.Hour)
			for _, id := range []int{50, 51} {
				b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: id, From: customer,
					Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, BusinessConnectionID: "bc1",
					MediaGroupID: "album", Photo: []models.PhotoSize{{FileID: fmt.Sprintf("p%d", id), Width: 1, Height: 1}}}})
			}
		}, []int{50, 51}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t, answerStream(reply)))
			b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
			postedButLost(b, false)
			b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "When does order 77 ship?"))
			waitAllIdle(t, b)
			require.True(t, rowByText(t, b, reply).PossiblyDelivered)

			c.refused(b)
			waitAllIdle(t, b)
			stopPendingTimers(b)
			for _, id := range c.ids {
				b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, id))
			}
			waitAllIdle(t, b)
			assert.True(t, storedAnywhere(t, b, reply), "the deletion of a refused message takes no reply")

			advance(b, tombstoneTTL)
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, c.ids[0]))
			waitAllIdle(t, b)
			assert.False(t, storedAnywhere(t, b, reply), "past a tombstone's life it is forgotten")
		})
	}
}

// The messages refused unstored are kept apart from the bot's own, the
// newest ownMessagesPerChat a chat: a flood of them never pushes the bot's
// own out, and an old one is forgotten.
func TestBusiness_RefusedMessagesAreKeptBounded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	to := replyTarget{chatID: customer.ID, businessConnectionID: "bc1"}
	b.noteOwnMessages(to, 7)
	for id := 100; id < 100+2*ownMessagesPerChat; id++ {
		b.noteRefused(to, id)
	}
	k := to.conv()
	assert.Empty(t, b.notOwn(k, []int{7}), "the bot's own stays")
	assert.Equal(t, []int{100, 100 + ownMessagesPerChat - 1}, b.notOwn(k, []int{100, 100 + ownMessagesPerChat - 1}), "the oldest refused are forgotten")
	assert.Empty(t, b.notOwn(k, []int{100 + ownMessagesPerChat, 100 + 2*ownMessagesPerChat - 1}), "the newest are kept")
	b.noteRefused(replyTarget{chatID: customer.ID}, 5) // outside a Business chat: nothing
	assert.Equal(t, []int{5}, b.notOwn(convKey{chatID: customer.ID}, []int{5}))
}

// HC2-72 F2: a Business turn whose part went out as 2001 is stopped by the
// customer's own /clear, which takes the question it answers, before the
// turn files its reply: nothing of the reply is stored, but 2001 is noted
// as the bot's own message (noteOwnMessages). A later deletion of 2001 is
// then the bot's own, and takes no possibly delivered reply. At fdd197a it
// named a message no row stood for, and took one answering an older
// message.
func TestBusiness_ADeletionOfAReplyAClearStoppedTakesNoUncertainReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const stopped, uncertain = "REPLY: order 78 ships Tuesday", "Order 77 ships Monday."
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	joinedQuestion(t, b, shopChat, customer, 5, "When does order 78 ship?")
	req := turnRequest{ctx: context.Background(), chatID: customer.ID, businessConnectionID: "bc1", userID: customer.ID}
	turn, _, ok := b.beginTextTurn(req, b.newestAnswerableSeqInChat(shopChat))
	require.True(t, ok)
	b.snapshotForTurn(turn, b.getOrCreateChatMemory(shopChat))
	require.NoError(t, b.claimReply(turn, replyPart))
	b.noteSent(turn, delivered{text: stopped, ids: []int{2001}})
	b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 10, customer, "/clear"))
	b.recordDelivered(turn, shopChat)
	b.finishTurn(turn)
	require.False(t, storedAnywhere(t, b, stopped), "the clear stopped it: nothing of it is stored")
	maybeRow(t, b, shopChat, uncertain, 1)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2001))
	assert.True(t, storedAnywhere(t, b, uncertain), "2001 is the bot's own: the uncertain reply stays")
	assert.Contains(t, memoryIn(b, shopChat), uncertain)
}
