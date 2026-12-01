package main

import (
	"sync"
	"time"
)

// MockClock is a Clock tests set and move. Its methods may be called from
// any goroutine: the bot reads its clock on its own goroutines (the
// monotonic reading notes each memory's use, L1) while a test moves it.
type MockClock struct {
	mu          sync.Mutex
	currentTime time.Time
	mono        time.Duration
}

func (mc *MockClock) Now() time.Time {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	return mc.currentTime
}

// Advance moves the clock on by d, as time passing does: its wall time and
// its monotonic reading alike.
func (mc *MockClock) Advance(d time.Duration) {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	mc.currentTime = mc.currentTime.Add(d)
	mc.mono += d
}

// Set sets the wall time to t, as setting the clock does; the monotonic
// reading stays.
func (mc *MockClock) Set(t time.Time) {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	mc.currentTime = t
}

// Jump moves only the wall time on by d, as setting the clock does.
func (mc *MockClock) Jump(d time.Duration) {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	mc.currentTime = mc.currentTime.Add(d)
}

// Monotonic is the clock's monotonic reading: what Advance moved it by.
func (mc *MockClock) Monotonic() time.Duration {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	return mc.mono
}
