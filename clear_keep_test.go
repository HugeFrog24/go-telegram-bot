package main

import (
	"context"
	"errors"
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
