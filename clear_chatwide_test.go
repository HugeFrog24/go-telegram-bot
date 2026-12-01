package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// M5 (H-B2 r2, scoped F4, blind #6; ruling 9.7 re-ruled): an admin's
// /clear <user_id> of a user's private chat records its cutoff for the
// whole chat, every topic of it, loaded, unloaded or never loaded, for a
// day (for good once its delete failed): no load of a topic, mid-clear or
// after, brings back a row it cleared.

// chatCutoffOf is the whole-chat cutoff recorded for chat through
// connection conn, if any.
func chatCutoffOf(b *Bot, conn string, chat int64) (heldCutoff, bool) {
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	c, ok := b.chatClears[chatConn{conn: conn, chatID: chat}]
	return c, ok
}

// loadMidDelete loads topic's memory as the first delete of messages
// starts: a message of the topic arriving while a clear deletes its rows.
func loadMidDelete(t *testing.T, b *Bot, topic convKey) {
	t.Helper()
	var once atomic.Bool
	name := "test:load_mid_delete"
	require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register(name, func(*gorm.DB) {
		if once.CompareAndSwap(false, true) {
			b.getOrCreateChatMemory(topic)
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Delete().Remove(name) })
}

// Scoped P6, inverted: a topic loaded once, then unloaded idle with no
// clear state, loads as the admin's clear deletes its rows: none of them
// stays in its memory.
func TestChatClear_AnAdminsClearReachesAnIdleTopicLoadedMidDelete(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	const user = 555
	topic := convKey{chatID: user, threadID: 9}
	b.getOrCreateChatMemory(topic)
	m := b.createMessage(topic, user, "tester", "user", "TOPIC CLEARED BY THE ADMIN", true)
	require.NoError(t, b.storeMessage(&m))
	_, ok := b.joinConversation(m)
	require.True(t, ok)
	require.Positive(t, idleAll(b))
	require.False(t, loaded(b, topic))
	loadMidDelete(t, b, topic)
	_, _, err := b.clearDirectChat(context.Background(), false, user)
	require.NoError(t, err)
	assert.NotContains(t, memoryIn(b, topic), "TOPIC CLEARED BY THE ADMIN")
}

// The carry closed: a topic never loaded, with no kept state, loads as the
// admin's clear deletes its rows, and keeps none of them.
func TestChatClear_AnAdminsClearReachesATopicNeverLoaded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	const user = 556
	topic := convKey{chatID: user, threadID: 4}
	m := b.createMessage(topic, user, "tester", "user", "NEVER LOADED, CLEARED", true)
	m.Aside = false
	require.NoError(t, b.storeMessage(&m)) // stored before a restart, say: no memory has seen it
	require.False(t, loaded(b, topic))
	loadMidDelete(t, b, topic)
	_, _, err := b.clearDirectChat(context.Background(), false, user)
	require.NoError(t, err)
	assert.NotContains(t, memoryIn(b, topic), "NEVER LOADED, CLEARED")
}

// Blind #6, inverted: the admin's clear step by step, a message in the
// unloaded topic loading it between the clear's first step and its delete:
// the bot's reply it cleared is not in the topic's memory after.
func TestChatClear_ATopicLoadedBetweenTheStepsKeepsNoClearedReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	const user = int64(7201)
	topic := convKey{chatID: user, threadID: 5}
	b.getOrCreateChatMemory(topic)
	q := b.createMessage(topic, user, "u", "user", "TOPIC-SECRET question", true)
	require.NoError(t, b.storeMessage(&q))
	_, ok := b.joinConversation(q)
	require.True(t, ok)
	answerIn(t, b, topic, "BOT-ECHO of the topic secret")
	require.Positive(t, idleAll(b))
	require.False(t, loaded(b, topic))

	inChat := func(k convKey) bool { return k.businessConnectionID == "" && k.chatID == user }
	cutoff, release, err := b.beginClearHolding(inChat, convKey{chatID: user}, clearMark{})
	require.NoError(t, err)
	b.getOrCreateChatMemory(topic) // an update in the topic loads it now
	_, err = b.deleteClearedRows(context.Background(), false, clearReach{through: cutoff},
		"bot_id = ? AND business_connection_id = ? AND chat_id = ?", b.botID, "", user)
	release(err == nil)
	require.NoError(t, err)
	_, _, err = b.clearUserMessages(context.Background(), false, userClear{userID: user})
	require.NoError(t, err)
	assert.Empty(t, memoryIn(b, topic), "neither the question nor the bot's echo of it")
}

// The whole-chat cutoff lasts a day after its clear, and for the
// process's life once its delete failed (ruling 9.5).
func TestChatClear_TheChatsCutoffLastsADayOrForGoodOnceItsDeleteFailed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	const done, failed = int64(557), int64(558)
	_, _, err := b.clearDirectChat(context.Background(), false, done)
	require.NoError(t, err)
	got, ok := chatCutoffOf(b, "", done)
	require.True(t, ok, "recorded")
	assert.False(t, got.failed)

	topic := convKey{chatID: failed, threadID: 3}
	m := b.createMessage(topic, failed, "tester", "user", "UNDELETED, CLEARED", true)
	m.Aside = false
	require.NoError(t, b.storeMessage(&m))
	arm := failAllDeletes(t, b.db)
	arm.Store(true)
	_, _, err = b.clearDirectChat(context.Background(), false, failed)
	arm.Store(false)
	require.Error(t, err)
	got, ok = chatCutoffOf(b, "", failed)
	require.True(t, ok)
	assert.True(t, got.failed, "its delete failed: kept for good")

	advance(b, clearKeep+time.Minute)
	b.sweepClears()
	_, ok = chatCutoffOf(b, "", done)
	assert.False(t, ok, "a day on, a clear whose delete went through decides nothing")
	_, ok = chatCutoffOf(b, "", failed)
	assert.True(t, ok, "one whose delete failed stays")
	assert.NotContains(t, memoryIn(b, topic), "UNDELETED, CLEARED", "the row its delete missed never loads")
}

// M5S-b: the whole-chat cutoff of an admin's clear of a user's private chat
// is its connection's (""): the Business chat with that user as the
// customer, of the same chat ID, keeps its rows, the bot's replies and the
// customer's message alike, on every load.
func TestChatClear_TheChatsCutoffSparesItsBusinessChats(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	storeTgIn(t, b, shopChat, 41, "CUSTOMER IN THE SHOP")
	answerIn(t, b, shopChat, "THE SHOP'S REPLY")
	_, _, err := b.clearDirectChat(context.Background(), false, customer.ID)
	require.NoError(t, err)
	_, ok := chatCutoffOf(b, "", customer.ID)
	require.True(t, ok)
	require.Positive(t, idleAll(b))
	assert.Equal(t, []string{"CUSTOMER IN THE SHOP", "THE SHOP'S REPLY"}, memoryIn(b, shopChat), "the Business chat reloads whole")
}
