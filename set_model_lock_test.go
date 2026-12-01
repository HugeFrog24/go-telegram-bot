package main

// Video Task 6 r3, M: the lock that makes a /set_model's change in memory
// and its save one step (setModelMu), held by the test as another
// /set_model's step under way.

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// M: a /set_model sent while another holds the step does not change the
// model in memory until it has its turn; then memory and the file both
// hold its model.
func TestSetModel_ItsChangeInMemoryWaitsForTheStepInProgress(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureErrors(t)
	_ = captureInfo(t)
	path, _ := setModelConfig(t, false)
	b.config.ConfigFilePath = path
	before := b.model()
	b.setModelMu.Lock() // another /set_model's step, under way
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.setModel("/set_model claude-waiting", 123, func(string) {})
	}()
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, before, b.model(), "memory waits for its turn")
	b.setModelMu.Unlock()
	await(t, done, "the waiting /set_model")
	assert.Equal(t, "claude-waiting", b.model())
	assert.Equal(t, "claude-waiting", savedModel(t, path))
}
