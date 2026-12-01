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

// Scoped r5 F5: memory and the database agree on the messages a reply of
// the bot's went out as, however late they are recorded.

// joinedQuestion stores and joins from's text in conversation k, sent as
// Telegram message id.
func joinedQuestion(t *testing.T, b *Bot, k convKey, from *models.User, id int, text string) Message {
	t.Helper()
	b.getOrCreateChatMemory(k)
	m := b.createMessage(k, from.ID, from.Username, "user", text, true)
	m.TelegramMessageID = id
	require.NoError(t, b.storeMessage(&m))
	joined, ok := b.joinConversation(m)
	require.True(t, ok)
	return joined
}

// readingTurn begins a text turn for from's private chat with the bot and
// has it read the chat's memory: it answers every question there no reply
// answered yet.
func readingTurn(t *testing.T, b *Bot, from *models.User) (*chatTurn, turnRequest) {
	t.Helper()
	k := chatKey(from.ID)
	req := turnRequest{ctx: context.Background(), chatID: from.ID, userID: from.ID, username: from.Username}
	turn, _, ok := b.beginTextTurn(req, b.newestAnswerableSeqInChat(k))
	require.True(t, ok)
	b.snapshotForTurn(turn, b.getOrCreateChatMemory(k))
	return turn, req
}

// sendsAs makes every send return the next of ids.
func sendsAs(mock *MockTelegramClient, ids ...int) {
	var mu sync.Mutex
	mock.SendMessageFunc = func(context.Context, *bot.SendMessageParams) (*models.Message, error) {
		mu.Lock()
		defer mu.Unlock()
		if len(ids) == 0 {
			return &models.Message{}, nil
		}
		id := ids[0]
		ids = ids[1:]
		return &models.Message{ID: id}, nil
	}
}

// Scoped r5 F5: a reply sent whole (sendTurnReply: stickers,
// the voice note's text fallback, error replies) has the message it went
// out as recorded on its copy in memory, as on its row.
func TestReply_TheMessagesAReplyWentOutAsAreInMemoryAsInTheDatabase(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	k := chatKey(customer.ID)
	joinedQuestion(t, b, k, customer, 100, "Q100: a question")
	sendsAs(b.tgBot.(*MockTelegramClient), 102)
	turn, req := readingTurn(t, b, customer)
	require.NoError(t, b.sendTurnReply(context.Background(), turn, req.target(), "R: the answer"))
	b.finishTurn(turn)

	row := rowByText(t, b, "R: the answer")
	require.Equal(t, []int{102}, row.TelegramMessageIDs)
	held := memoryCopy(t, b, customer.ID, row.ID)
	require.Len(t, held, 1)
	assert.Equal(t, row.TelegramMessageIDs, held[0].TelegramMessageIDs, "memory holds what the row holds")
	assert.Equal(t, 102, held[0].TelegramMessageID)
}

// Scoped r5 R5S-5: a sticker sent after a clear (14) is answered by a reply
// sent whole (sendTurnReply), which goes out as 15; the late /clear (10) runs
// in place. Memory and a reload agree on the reply after the clear: it stays
// in both, as it answers a message sent after the clear.
func TestClear_AReplyFiledBeforeItsSendIsKeptAlikeInMemoryAndTheDatabase(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, evStream(evTextBlock(0, "Nice sticker."), evMessageEnd("end_turn")))
	b, _ := historyTestBot(t, stub)
	next := numberSends(b.tgBot.(*MockTelegramClient))
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	k := chatKey(customer.ID)

	next.Store(14) // the sticker's reply goes out as 15
	b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: 14,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer,
		Sticker: &models.Sticker{FileID: "stk", Emoji: "😀"}}})
	waitAllIdle(t, b)
	require.True(t, liveRow(t, b, "Nice sticker."))
	next.Store(20)
	b.handleUpdate(context.Background(), nil, privateCommand(customer, 10, "/clear"))
	waitAllIdle(t, b)

	inMemory := memoryIn(b, k)
	dropMemory(b, k)
	assert.Equal(t, inMemory, memoryIn(b, k), "memory and a reload agree after the clear")
	assert.Contains(t, inMemory, "Nice sticker.", "the reply to the sticker sent after the clear stays")
}
