package main

import (
	"context"
	"sync"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Scoped H-A r2 F1: a turn its connection's disable stopped still files what
// it delivered (ruling R-a), so a deletion of the bot's message handled in
// between, while the connection is no longer served, lays its tombstones all
// the same: the row the turn files later finds them, and the reply the chat
// deleted is not kept (R1, D4).

// disabledTurnWithQuestion begins and snapshots a text turn in shopChat for
// the customer's "When does order 77 ship?", and claims its reply.
func disabledTurnWithQuestion(t *testing.T, b *Bot) *chatTurn {
	t.Helper()
	joinedQuestion(t, b, shopChat, customer, 1, "When does order 77 ship?")
	req := turnRequest{ctx: context.Background(), chatID: customer.ID, businessConnectionID: "bc1", userID: customer.ID}
	turn, _, ok := b.beginTextTurn(req, b.newestAnswerableSeqInChat(shopChat))
	require.True(t, ok)
	b.snapshotForTurn(turn, b.getOrCreateChatMemory(shopChat))
	require.NoError(t, b.claimReply(turn, replyPart))
	return turn
}

// Probe Q4 inverted: the reply went out as 2001, the connection is disabled,
// and the bot's 2001 is deleted before the turn files it.
func TestBusiness_ADeletedReplyOfADisabledTurnIsNotKept(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	turn := disabledTurnWithQuestion(t, b)
	b.noteSent(turn, delivered{text: "REPLY: ships Monday", ids: []int{2001}})
	disableBC1(b)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2001))
	b.recordDelivered(turn, shopChat)
	b.finishTurn(turn)

	assert.NotContains(t, memoryIn(b, shopChat), "REPLY: ships Monday", "the deleted reply is not in the conversation")
	assert.False(t, storedAnywhere(t, b, "REPLY: ships Monday"), "nor in the database")
}

// The deletion lands before the turn notes the message it sent (noteSent
// runs once the send returns): its tombstone does not wait for the turn to
// know the message.
func TestBusiness_ADeletionBeforeTheDisabledTurnNotesItsMessageTakesIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	turn := disabledTurnWithQuestion(t, b)
	disableBC1(b)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2001))
	b.noteSent(turn, delivered{text: "REPLY: ships Monday", ids: []int{2001}})
	b.recordDelivered(turn, shopChat)
	b.finishTurn(turn)

	assert.NotContains(t, memoryIn(b, shopChat), "REPLY: ships Monday", "the deleted reply is not in the conversation")
	assert.False(t, storedAnywhere(t, b, "REPLY: ships Monday"), "nor in the database")
}

// The tombstones of a connection no longer served stay bounded: without a
// running turn there, a deletion lays none (S1).
func TestBusiness_ADeletionOnADisabledConnectionWithNoTurnLaysNoTombstone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	joinedQuestion(t, b, shopChat, customer, 1, "When does order 77 ship?")
	disableBC1(b)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2001))

	assert.False(t, b.buried(shopChat, 2001), "no turn there could still file the message")
}

// Probe Q4b inverted, end to end: the reply goes out as a real message;
// before the turn files it, the business disables the bot and the bot's
// message is deleted.
func TestBusiness_AReplyDeletedAfterADisableIsNotFiled(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t, answerStream("REPLY: ships Monday")))
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	sends := installSends(b.tgBot.(*MockTelegramClient), nil)
	inner := b.tgBot.(*MockTelegramClient).SendMessageFunc
	var once sync.Once
	b.tgBot.(*MockTelegramClient).SendMessageFunc = func(ctx context.Context, p *bot.SendMessageParams) (*models.Message, error) {
		m, err := inner(ctx, p)
		if err == nil {
			once.Do(func() {
				disableBC1(b)
				b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, m.ID))
			})
		}
		return m, err
	}

	b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "When does order 77 ship?"))
	waitAllIdle(t, b)

	_, sent := sends.snapshot()
	require.Equal(t, []string{"REPLY: ships Monday"}, sent, "the reply reached the customer")
	assert.NotContains(t, memoryIn(b, shopChat), "REPLY: ships Monday", "the deleted reply is not in the conversation")
	assert.False(t, storedAnywhere(t, b, "REPLY: ships Monday"), "nor in the database")
	assert.True(t, answeredRow(t, b, "When does order 77 ship?"), "what it answered stays answered")
}

// Probe Q4c: the same deletion through a connection the bot still serves.
func TestBusiness_ADeletedReplyOfAServedTurnIsNotKept(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	turn := disabledTurnWithQuestion(t, b)
	b.noteSent(turn, delivered{text: "REPLY: ships Monday", ids: []int{2001}})

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2001))
	b.recordDelivered(turn, shopChat)
	b.finishTurn(turn)

	assert.NotContains(t, memoryIn(b, shopChat), "REPLY: ships Monday")
	assert.False(t, storedAnywhere(t, b, "REPLY: ships Monday"))
}
