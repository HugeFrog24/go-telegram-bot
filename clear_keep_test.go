package main

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// M4 (H-B2 r2, scoped F3; ruling 9.5): an admin's /clear <user_id> raises
// the kept cutoff of each topic of the user's private chat whose memory is
// unloaded, and a failed delete keeps that cutoff for the process's life,
// as it keeps a loaded topic's.

// unloadedTopicWithClearState is user's private chat's topic thread, with
// an earlier clear's state, its memory unloaded, and a row stored since
// that clear, text, which a later clear of the chat must reach.
func unloadedTopicWithClearState(t *testing.T, b *Bot, user int64, thread int, text string) convKey {
	t.Helper()
	topic := convKey{chatID: user, threadID: thread}
	b.getOrCreateChatMemory(topic)
	old := b.createMessage(topic, user, "tester", "user", "TOPIC OLD", true)
	require.NoError(t, b.storeMessage(&old))
	_, _, err := b.clearChat(context.Background(), false, topic, clearMark{}) // the topic keeps clear state
	require.NoError(t, err)
	require.Positive(t, idleAll(b))
	require.False(t, loaded(b, topic))
	b.chatMemoriesMu.RLock()
	require.NotNil(t, b.keptClears[topic], "the topic's clear state is kept while unloaded")
	b.chatMemoriesMu.RUnlock()
	row := b.createMessage(topic, user, "tester", "user", text, true)
	row.Aside = false
	require.NoError(t, b.storeMessage(&row))
	return topic
}

// failAllDeletes fails every delete of messages while armed.
func failAllDeletes(t *testing.T, db *gorm.DB) *atomic.Bool {
	t.Helper()
	arm := new(atomic.Bool)
	name := "test:fail_all_deletes"
	require.NoError(t, db.Callback().Delete().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if arm.Load() {
			_ = tx.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Delete().Remove(name) })
	return arm
}

// Scoped P3, inverted, and SR-L1d: the row the failed clear meant to
// delete stays out of the unloaded topic's memory as it loads, and a day
// on, and for good.
func TestClearKeep_AFailedAdminClearKeepsAnUnloadedTopicsCutoffForGood(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	const user = 555
	topic := unloadedTopicWithClearState(t, b, user, 7, "TOPIC SECRET")
	arm := failAllDeletes(t, b.db)
	arm.Store(true)
	_, _, err := b.clearDirectChat(context.Background(), false, user)
	arm.Store(false)
	require.Error(t, err, "the admin's clear's delete failed")
	require.True(t, storedAnywhere(t, b, "TOPIC SECRET"))
	b.chatMemoriesMu.RLock()
	kept := *b.keptClears[topic]
	b.chatMemoriesMu.RUnlock()
	assert.True(t, kept.failed, "kept for the process's life")

	assert.NotContains(t, memoryIn(b, topic), "TOPIC SECRET", "the clear's cutoff reaches the topic as it loads")
	dropTopic := func() {
		b.chatMemoriesMu.Lock()
		defer b.chatMemoriesMu.Unlock()
		b.unloadLocked(topic, b.chatMemories[topic], b.monotonic())
	}
	dropTopic()
	advance(b, clearKeep+time.Minute)
	b.sweepClears()
	assert.NotContains(t, memoryIn(b, topic), "TOPIC SECRET", "a day on too (ruling 9.5)")
}

// The controller's G1 round 2 c21: a ninth clear of a user's messages held
// for one chat merges the oldest two (maxHeldClears, heldClears.with), and
// the merged clear is failed when either was. The admin's /clear 7001
// <group>, sent privately, deletes; the member's M97 is stored in the
// group after it; the same form, sent privately again, fails its delete,
// its cutoff above M97; seven more, sent in the group as 11 to 17, before
// M97 there, leave M97. The two sent privately merge into a failed clear,
// held for the process's life: a day on, M97, still in the database, stays
// out of the group's memory as it loads. (The form for every chat clears
// the target's private chat with the bot first, whose failed delete stops
// it before its clear is held: this one names the group.)
func TestClearKeep_AFailedHeldClearMergedWithAnotherStaysFailed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const kept = "M97: its clear's delete failed"
	form := fmt.Sprintf("/clear 7001 %d", groupChatID)
	b, _, admin, member := adminClearBot(t, 1)
	logs := captureInfo(t)
	_ = captureErrors(t)
	k := chatKey(groupChatID)
	b.handleUpdate(context.Background(), nil, privateCommand(admin, 1, form))
	waitAllIdle(t, b)
	joinedQuestion(t, b, k, member, 97, kept)
	dropMemory(b, k)
	arm := failAllDeletes(t, b.db)
	arm.Store(true)
	b.handleUpdate(context.Background(), nil, privateCommand(admin, 2, form))
	waitAllIdle(t, b)
	arm.Store(false)
	require.True(t, liveRow(t, b, kept), "the failed delete left it")
	for id := 11; id <= 17; id++ {
		b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, id, admin, form))
		waitAllIdle(t, b)
	}
	require.Contains(t, logs.String(), "two merged into one", "nine held: the oldest two merged")
	require.True(t, liveRow(t, b, kept), "sent after the seven in the group: they leave it")

	advance(b, clearKeep+time.Minute)
	b.sweepClears()
	b.chatMemoriesMu.RLock()
	held := len(b.chatCutoffs[chatUser{chatID: groupChatID, userID: member.ID}])
	b.chatMemoriesMu.RUnlock()
	assert.Equal(t, 1, held, "a day on, the merged clear alone is held: failed")
	dropMemory(b, k)
	assert.NotContains(t, memoryIn(b, k), kept, "and keeps it out as the memory loads")
}
