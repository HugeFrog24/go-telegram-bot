package main

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// M10 (H-B2 r2, blind #7): an album whose first row's store panics still
// flushes, and lets its conversation go; a stop's wait for the deferred
// reruns that gives up leaves no goroutine behind.

// An album's first row's store panics: its flush, which waits for the
// store, still runs, and the album's hold goes.
func TestAlbum_AFirstRowStoreThatPanicsBlocksNoFlush(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 1000, 1000
	name := "test:panic_album_store"
	require.NoError(t, b.db.Callback().Create().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if m, ok := tx.Statement.Dest.(*Message); ok && m.Text == "PANIC-ALBUM" {
			panic("the store panics")
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Create().Remove(name) })
	msg := &models.Message{ID: 1, Chat: models.Chat{ID: 9004, Type: models.ChatTypePrivate}, From: &models.User{ID: 9004},
		MediaGroupID: "g-panic", Caption: "PANIC-ALBUM", Photo: []models.PhotoSize{{FileID: "f", Width: 1, Height: 1}}}
	k := targetFor(msg, "").conv()
	assert.Panics(t, func() {
		b.bufferAlbumItem(context.Background(), msg, targetFor(msg, ""), msg.From.ID, "", "", "", false, "", 0)
	})
	held := func() bool {
		b.holdsMu.Lock()
		defer b.holdsMu.Unlock()
		return b.holds[k] > 0
	}
	require.Eventually(t, func() bool { return !held() }, albumFlushWindow+5*time.Second, 10*time.Millisecond,
		"the album's window flushed it, and its hold went")
	b.albumBuffersMu.Lock()
	assert.Empty(t, b.albumBuffers, "nothing left buffered")
	b.albumBuffersMu.Unlock()
}

// A stop whose wait for a running deferred rerun gives up leaves no
// goroutine waiting behind it, however many times it gives up: no stack of
// the process's goroutines holds waitWithin once twenty waits gave up (I-12:
// the process's whole goroutine count, which other tests' goroutines move,
// is not counted).
func TestRestart_AWaitThatGivesUpLeavesNoGoroutine(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	b.deferredRuns.Add(1) // a rerun running, past the stop's deadline
	for range 20 {
		assert.False(t, waitWithin(&b.deferredRuns, time.Millisecond))
	}
	time.Sleep(50 * time.Millisecond)
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	assert.Equal(t, 0, strings.Count(string(buf), "waitWithin"), "no goroutine of a wait is left")
	b.deferredRuns.Done()
	assert.True(t, waitWithin(&b.deferredRuns, time.Second), "done: the wait returns at once")
}
