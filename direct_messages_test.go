package main

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// R14 (blind #10): a channel's direct-messages chat holds every user's
// direct messages to the channel, one topic (direct_messages_topic) per
// user. Each topic is a conversation of its own, and replies go to it with
// direct_messages_topic_id.

const channelDMChatID = int64(-1009001)

// channelDM is a message from in topic of the channel's direct-messages chat.
func channelDM(id int, from *models.User, topic int, text string) *models.Update {
	m := &models.Message{ID: id, Chat: models.Chat{ID: channelDMChatID, Type: models.ChatTypeSupergroup, IsDirectMessages: true},
		From: from, Text: text}
	if topic != 0 {
		m.DirectMessagesTopic = &models.DirectMessagesTopic{TopicID: topic, User: from}
	}
	return &models.Update{Message: m}
}

func TestDirectMessages_TwoUsersDMsToAChannelStayApart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	u1 := &models.User{ID: 8501, Username: "dm1"}
	u2 := &models.User{ID: 8502, Username: "dm2"}

	b.handleUpdate(context.Background(), nil, channelDM(1, u1, 71, "DM-ONE: my order number is 4471"))
	b.handleUpdate(context.Background(), nil, channelDM(2, u2, 72, "DM-TWO: where is my parcel?"))
	waitAllIdle(t, b)

	require.Len(t, stub.requestBetas(), 2, "one turn per user")
	for i := 0; i < 2; i++ {
		body := string(stub.body(t, i))
		assert.False(t, strings.Contains(body, "DM-ONE") && strings.Contains(body, "DM-TWO"), "request %d reads both users", i)
	}
	topics := map[int]bool{}
	for _, s := range tg.sent() {
		topics[s.DirectMessagesTopicID] = true
		assert.Zero(t, s.MessageThreadID, "a direct-messages topic is not a message thread")
	}
	assert.Equal(t, map[int]bool{71: true, 72: true}, topics, "each reply goes to its user's topic")
	assert.Equal(t, []string{"DM-ONE: my order number is 4471", "Open the Farm tab."},
		memoryIn(b, convKey{chatID: channelDMChatID, threadID: 71}))
	assert.Equal(t, []string{"DM-TWO: where is my parcel?", "Open the Farm tab."},
		memoryIn(b, convKey{chatID: channelDMChatID, threadID: 72}))
}

// R14: a message in a direct-messages chat that names no topic cannot be
// told apart from other users' messages there: it is logged and left
// unanswered, never merged into one shared conversation.
func TestDirectMessages_AMessageWithoutItsTopicIsLeft(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	logged := captureInfo(t)

	b.handleUpdate(context.Background(), nil, channelDM(1, &models.User{ID: 8503, Username: "dm3"}, 0, "DM: no topic"))
	waitAllIdle(t, b)

	assert.Empty(t, stub.requestBetas())
	assert.Empty(t, tg.sent())
	var n int64
	require.NoError(t, b.db.Model(&Message{}).Count(&n).Error)
	assert.Zero(t, n, "nothing is stored")
	assert.Contains(t, logged.String(), "direct-messages chat")
}

// S14 (scoped r2 mutation S14): the progress-note status line in a user's
// direct-messages topic goes to that topic, as the reply does.
func TestDirectMessages_TheStatusLineGoesToTheTopic(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, rec := setupNotesTurn(t, true, false)
	mock := b.tgBot.(*MockTelegramClient)
	var mu sync.Mutex
	topics := map[string]int{}
	inner := mock.SendMessageFunc
	mock.SendMessageFunc = func(ctx context.Context, p *bot.SendMessageParams) (*models.Message, error) {
		mu.Lock()
		topics[p.Text] = p.DirectMessagesTopicID
		mu.Unlock()
		return inner(ctx, p)
	}
	req := turnRequest{ctx: context.Background(), userID: 8501}.to(replyTarget{chatID: channelDMChatID, threadID: 71, shared: true, directTopic: true})
	turn, turnCtx := startNotesTurn(t, b, req, 1)

	b.runTurn(turn, turnCtx, req, func(_ context.Context, out replyOutput) (string, error) {
		out.onNote("Looking up your parcel.")
		rec.waitSend(t, "Looking up your parcel.")
		return "It ships on Monday.", out.onSegment("It ships on Monday.")
	})

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, map[string]int{"Looking up your parcel.": 71, "It ships on Monday.": 71}, topics, "the status line and the answer go to the topic")
}

// S11 (scoped r2 F6, RV2-E): a channel's direct-messages chat is keyed per
// user's topic, as a forum is per topic: an admin's whole /clear in one
// user's topic reaches only the clearer's own legacy rows of the chat, not
// another user's, which cannot be told by topic.
func TestDirectMessages_AWholeClearOfATopicLeavesOtherUsersLegacyRows(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	u1 := &models.User{ID: 8501, Username: "dm1"}
	u2 := &models.User{ID: 8502, Username: "dm2"}
	owner := &models.User{ID: 123, Username: "owner"}
	legacy := legacyRow(t, b, channelDMChatID, u2.ID, true, "LEGACY-DM2: my address")

	b.handleUpdate(context.Background(), nil, channelDM(1, u1, 71, "DM-ONE: hi"))
	waitAllIdle(t, b)
	clear := channelDM(2, owner, 71, "/clear")
	clear.Message.Entities = []models.MessageEntity{{Type: "bot_command", Offset: 0, Length: 6}}
	b.handleUpdate(context.Background(), nil, clear)
	waitAllIdle(t, b)

	stored, live := rowExists(t, b, legacy.ID)
	assert.True(t, stored && live, "user 2's legacy row stays")
	assert.Empty(t, memoryIn(b, convKey{chatID: channelDMChatID, threadID: 71}), "the topic is cleared")
}

// S11 (scoped r2 F9, RV2-Q): in its direct-messages chat, a message the
// channel itself sends (sender_chat is the channel, as an admin replies on
// its behalf) is the business side of that user's conversation, as a
// business owner's message is in a Business chat: kept as context, never
// answered.
func TestDirectMessages_TheChannelsOwnReplyIsContextNotAQuestion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	u1 := &models.User{ID: 8501, Username: "dm1"}
	admin := &models.User{ID: 8599, Username: "channel_admin"}
	topic := convKey{chatID: channelDMChatID, threadID: 71}
	b.handleUpdate(context.Background(), nil, channelDM(1, u1, 71, "DM-ONE: when do you ship?"))
	waitAllIdle(t, b)
	require.Len(t, stub.requestBetas(), 1)

	reply := channelDM(2, admin, 71, "CHANNEL: we ship on Mondays")
	reply.Message.SenderChat = &models.Chat{ID: -1009000, Type: models.ChatTypeChannel, Title: "The Channel"}
	b.handleUpdate(context.Background(), nil, reply)
	waitAllIdle(t, b)

	assert.Len(t, stub.requestBetas(), 1, "the channel's reply is not answered")
	assert.Len(t, tg.sent(), 1)
	assert.Equal(t, []string{"DM-ONE: when do you ship?", "Open the Farm tab.", "CHANNEL: we ship on Mondays"}, memoryIn(b, topic))
	row := storedRow(t, b, channelDMChatID, "CHANNEL: we ship on Mondays")
	assert.False(t, row.IsUser, "the business side of the conversation")
	assert.Nil(t, row.AnsweredOn)

	b.handleUpdate(context.Background(), nil, channelDM(3, u1, 71, "DM-ONE: and on holidays?"))
	waitAllIdle(t, b)
	require.Len(t, stub.requestBetas(), 2)
	msgs := requestMessages(t, stub.body(t, 1))
	require.Len(t, msgs, 4)
	assert.Equal(t, "assistant", msgs[2].Role, "the channel's reply is its side")
	assert.Equal(t, "CHANNEL: we ship on Mondays", msgs[2].Text)
	assert.Equal(t, "user", msgs[3].Role)
}
