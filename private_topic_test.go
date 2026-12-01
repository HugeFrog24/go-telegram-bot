package main

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// R13 (user decision D2): each topic of a private chat with the bot (a bot
// with forum topic mode) is a conversation of its own, as a forum
// supergroup's topics are: its own memory, batch, turn and rows. Replies,
// drafts and Stop go by the topic.

var topicUser = &models.User{ID: 8301, Username: "topicuser"}

// inPrivateTopic is a text message topicUser sends in topic thread of their
// private chat with the bot.
func inPrivateTopic(id, thread int, text string) *models.Update {
	u := directText(id, topicUser, text)
	u.Message.IsTopicMessage, u.Message.MessageThreadID = true, thread
	return u
}

// privateTopic is the conversation of topic thread of topicUser's private chat.
func privateTopic(thread int) convKey { return convKey{chatID: topicUser.ID, threadID: thread} }

// RV1-6 inverted: two topics' messages in one quiet window are two batches
// and two turns, each answered in its own topic, each request holding only
// its own topic's text.
func TestPrivateTopic_TwoTopicsAreTwoTurns(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)

	b.handleUpdate(context.Background(), nil, inPrivateTopic(1, 11, "TOPIC-A: plan my trip"))
	b.handleUpdate(context.Background(), nil, inPrivateTopic(2, 22, "TOPIC-B: fix my code"))
	flushAllPending(t, b)
	waitAllIdle(t, b)

	require.Len(t, stub.requestBetas(), 2, "one turn per topic")
	assert.ElementsMatch(t, []int{11, 22}, threadsOf(tg.sent), "each answered in its own topic")
	for i := 0; i < 2; i++ {
		body := string(stub.body(t, i))
		assert.False(t, strings.Contains(body, "TOPIC-A") && strings.Contains(body, "TOPIC-B"), "request %d reads both topics", i)
	}
}

// R13: two topics have two memories, and a reload of one loads only its rows.
func TestPrivateTopic_TwoTopicsHaveTwoMemories(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)

	b.handleUpdate(context.Background(), nil, inPrivateTopic(1, 11, "TOPIC-A: plan my trip"))
	b.handleUpdate(context.Background(), nil, inPrivateTopic(2, 22, "TOPIC-B: fix my code"))
	waitAllIdle(t, b)

	assert.Equal(t, []string{"TOPIC-A: plan my trip", "Open the Farm tab."}, memoryIn(b, privateTopic(11)))
	assert.Equal(t, []string{"TOPIC-B: fix my code", "Open the Farm tab."}, memoryIn(b, privateTopic(22)))
	assert.Empty(t, memoryIn(b, chatKey(topicUser.ID)), "the chat outside topics holds neither")
	dropMemory(b, privateTopic(22))
	assert.Equal(t, []string{"TOPIC-B: fix my code", "Open the Farm tab."}, memoryIn(b, privateTopic(22)))
}

// R13: a /clear in one topic clears that topic, and leaves the other.
func TestPrivateTopic_AClearInOneTopicLeavesTheOther(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.handleUpdate(context.Background(), nil, inPrivateTopic(1, 11, "TOPIC-A: plan my trip"))
	b.handleUpdate(context.Background(), nil, inPrivateTopic(2, 22, "TOPIC-B: fix my code"))
	waitAllIdle(t, b)

	clearTopic := commandUpdate(topicUser.ID, 3, topicUser, "/clear")
	clearTopic.Message.Chat.Type = models.ChatTypePrivate
	clearTopic.Message.IsTopicMessage, clearTopic.Message.MessageThreadID = true, 11
	b.handleUpdate(context.Background(), nil, clearTopic)

	assert.Empty(t, memoryIn(b, privateTopic(11)))
	for _, text := range liveIn(t, b, privateTopic(11)) {
		assert.NotContains(t, text, "TOPIC-A", "the cleared topic's rows went")
	}
	assert.Equal(t, []string{"TOPIC-B: fix my code", "Open the Farm tab."}, memoryIn(b, privateTopic(22)))
	assert.Contains(t, liveIn(t, b, privateTopic(22)), "TOPIC-B: fix my code")
	sent := tg.sent()
	assert.Equal(t, 11, sent[len(sent)-1].MessageThreadID, "the confirmation goes to the topic")
}

// R13: Stop under a draft in one topic stops that topic's turn only: the
// update names the topic (message_thread_id), and the turn is found by it.
func TestPrivateTopic_StopInOneTopic(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	reqIn := func(thread int) turnRequest {
		return turnRequest{ctx: context.Background(), chatID: topicUser.ID, userID: topicUser.ID, threadID: thread, forum: true}
	}
	a, ctxA, ok := b.beginTextTurn(reqIn(11), 1)
	require.True(t, ok)
	other, ctxB, ok := b.beginTextTurn(reqIn(22), 2)
	require.True(t, ok)
	b.setTurnDraft(a, a.draftIDString(), nil)
	b.setTurnDraft(other, other.draftIDString(), nil)

	b.handleUpdate(context.Background(), nil, &models.Update{StoppedMessageGeneration: &models.MessageGenerationStopped{
		Chat: models.Chat{ID: topicUser.ID, Type: models.ChatTypePrivate}, MessageThreadID: 11, DraftID: int(a.seq)}})

	assert.ErrorIs(t, ctxA.Err(), context.Canceled)
	assert.Equal(t, cancelStop, b.turnReason(a))
	assert.NoError(t, ctxB.Err(), "the other topic's turn goes on")
	b.finishTurn(a)
	b.finishTurn(other)
}

// R13: a draft and the final message of a turn in a private topic go to it.
func TestPrivateTopic_DraftsGoToTheTopic(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, mockTg := setupBotForTest(t, 123)
	useAnthropicStub(b, stub)
	b.config.StreamDrafts = true
	sent := recordSends(mockTg)
	rec := &draftRecorder{}
	mockTg.SendMessageDraftFunc = rec.send

	b.handleUpdate(context.Background(), nil, inPrivateTopic(1, 11, "TOPIC-A: plan my trip"))
	waitAllIdle(t, b)

	rec.mu.Lock()
	for _, call := range rec.calls {
		assert.Equal(t, 11, call.MessageThreadID)
	}
	rec.mu.Unlock()
	require.NotEmpty(t, sent())
	assert.Equal(t, 11, sent()[0].MessageThreadID)
	assert.Equal(t, []string{"TOPIC-A: plan my trip", "Open the Farm tab."}, memoryIn(b, privateTopic(11)))
}

// R13 with the B3 addendum: an admin's /clear <user_id> clears the user's
// private chat with the bot whole, every topic of it, the bot's replies
// there included.
func TestPrivateTopic_AnAdminsClearOfTheUserClearsEveryTopic(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	owner := &models.User{ID: 123, Username: "owner"}
	b.handleUpdate(context.Background(), nil, inPrivateTopic(1, 11, "TOPIC-A: plan my trip"))
	b.handleUpdate(context.Background(), nil, inPrivateTopic(2, 22, "TOPIC-B: fix my code"))
	waitAllIdle(t, b)
	dropMemory(b, privateTopic(22)) // one topic's memory not loaded

	b.handleUpdate(context.Background(), nil, commandUpdate(owner.ID, 3, owner, "/clear "+strconv.FormatInt(topicUser.ID, 10)))

	for _, k := range []convKey{privateTopic(11), privateTopic(22)} {
		assert.Empty(t, memoryIn(b, k), "topic %v", k)
		assert.Empty(t, liveIn(t, b, k), "topic %v: the user's rows and the bot's replies", k)
	}
}
