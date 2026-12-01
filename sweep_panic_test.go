package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// panickingClock panics on every read: every sweep that reads the bot's
// clock panics.
type panickingClock struct{}

func (panickingClock) Now() time.Time { panic("the clock") }

// Q6 (H-B2 r5, blind r4 #7): a tidy tick whose sweeps panic leaves no lock
// held: each releases its locks by defer, so a panic in one (recovered by
// its maintenanceStep) holds up none of the others, nor the payments, nor
// the bot's next lock.
func TestTidy_ASweepTickThatPanicsHoldsNoLock(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	storeUserText(t, b, 8502, "hello")
	b.hold(chatKey(8502))() // a release for the idle sweep's listing to note
	b.owe(chatKey(8501), owedDelete, rowIDs(1, 3), owedWrite{})
	b.clock = panickingClock{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		assert.NotPanics(t, b.sweepState)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the tick did not end: a lock left held")
	}
	assert.Zero(t, owedTotal(b), "the payments ran")
	for name, mu := range map[string]interface {
		TryLock() bool
		Unlock()
	}{
		"chatMemoriesMu": &b.chatMemoriesMu, "holdsMu": &b.holdsMu, "turnsMu": &b.turnsMu,
		"intakeBuffersMu": &b.intakeBuffersMu, "userLimitersMu": &b.userLimitersMu, "restartsMu": &b.restartsMu,
	} {
		if assert.True(t, mu.TryLock(), "%s is free", name) {
			mu.Unlock()
		}
	}
}
