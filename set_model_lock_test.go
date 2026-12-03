package main

// HC2-2: the locks of a /set_model. Its store and the read of the bot's
// model after it are one step, one /set_model at a time (setModelMu), and
// the read of the bot's row is made under the model's own lock (modelMu),
// each held by the test as another step, or a turn's read of the model,
// under way.

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// A /set_model sent while another holds the step neither stores its choice
// nor changes the model in memory until it has its turn; then both hold
// its model.
func TestSetModel_ItWaitsForTheStepInProgress(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureErrors(t)
	_ = captureInfo(t)
	dir, _ := modelConfigDir(t, "claude-haiku-4-5")
	b := modelBot(t, modelDB(t), dir)
	b.setModelMu.Lock() // another /set_model's step, under way
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.setModel("/set_model claude-waiting", 123, func(string) {})
	}()
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, "claude-haiku-4-5", b.model(), "memory waits for its turn")
	assert.Empty(t, storedModel(t, b), "and so does the row")
	b.setModelMu.Unlock()
	await(t, done, "the waiting /set_model")
	assert.Equal(t, "claude-waiting", b.model())
	assert.Equal(t, "claude-waiting", storedModel(t, b))
}

// The read of the bot's row after the store is made under modelMu: while a
// turn reads the model (the test holds modelMu's read lock), the choice is
// stored, but the row is not read, nor the model changed, until the
// turn's read is done.
func TestSetModel_TheRowIsReadUnderTheModelsLock(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureErrors(t)
	_ = captureInfo(t)
	dir, _ := modelConfigDir(t, "claude-haiku-4-5")
	db := modelDB(t)
	b := modelBot(t, db, dir)
	var reads atomic.Int32 // the reads of bot_models made since the test began counting
	var counting atomic.Bool
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("hc2a:count", func(tx *gorm.DB) {
		if counting.Load() && tx.Statement.Table == "bot_models" {
			reads.Add(1)
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Query().Remove("hc2a:count") })

	b.modelMu.RLock() // a turn reading the model
	counting.Store(true)
	replied := make(chan string, 1)
	go func() {
		b.setModel("/set_model claude-read-under-the-lock", 123, func(s string) { replied <- s })
	}()
	require.Eventually(t, func() bool { return storedModel(t, b) == "claude-read-under-the-lock" }, 5*time.Second, 5*time.Millisecond,
		"the store is not held up by the read lock")
	time.Sleep(150 * time.Millisecond)
	assert.Zero(t, reads.Load(), "the row is not read while a turn reads the model")
	select {
	case r := <-replied:
		t.Fatalf("the /set_model answered while a turn read the model: %s", r)
	default:
	}
	b.modelMu.RUnlock()
	select {
	case r := <-replied:
		assert.Contains(t, r, "stored for this bot")
	case <-time.After(5 * time.Second):
		t.Fatal("the /set_model never answered")
	}
	assert.Equal(t, int32(1), reads.Load(), "one read of the row, once the lock was free")
	assert.Equal(t, "claude-read-under-the-lock", b.model())
}
