package main

import (
	"context"
	"regexp"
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
// goroutine waiting behind it, however many times it gives up. Every
// goroutine's stack is dumped before twenty waits give up and again after,
// 50 ms on: no goroutine is new in the second (by its id) that either the
// test's own goroutine started (a wait's go statement, waitWithin's own or
// a helper's in any file) or that has a frame in restarts.go. A timer's
// func a wait armed is started by time.AfterFunc, not by the test, so the
// check sees it only when the func is written in restarts.go and has
// started by the second dump: one written in another file (its goroutine
// created by time.goFunc, with no frame in restarts.go) escapes it, and so
// does one whose timer fires after the 50 ms. The rule stays as it is:
// counting every new goroutine of time.goFunc would trip on the bot's own
// timers. Other tests' goroutines do not count: none of them was started by
// this test's goroutine, and none new in the window has a frame in
// restarts.go. The only goroutine restarts.go starts is a deferred rerun's
// (deferRestart's func), which this test's bot never arms; and a goroutine
// new in the window that is in takeRestart, sweepRestartBudgets or
// stopDeferredRestarts at the dump would be another bot's turn, tidy loop
// or stop, while no test runs in parallel with this one, and this test's
// bot runs no turn. So, unlike the process's whole goroutine count, which
// other tests' goroutines move (I-12), only a wait's leak trips the check,
// and a leak through a helper, whose stack names no waitWithin, still does,
// as does one through a timer's func of restarts.go's that has started
// (R2-2: the scoped I3 review's F-1, the blind review's #2).
func TestRestart_AWaitThatGivesUpLeavesNoGoroutine(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	b.deferredRuns.Add(1) // a rerun running, past the stop's deadline
	before, self := goroutineStacks()
	for range 20 {
		assert.False(t, waitWithin(&b.deferredRuns, time.Millisecond))
	}
	time.Sleep(50 * time.Millisecond) // a timer's func a wait armed has started by now
	after, _ := goroutineStacks()
	var left []string
	for id, stack := range after {
		if _, there := before[id]; there {
			continue
		}
		if startedBy(stack, self) || (framesIn(stack, "restarts.go") && !strings.Contains(stack, ".deferRestart.func")) {
			left = append(left, stack)
		}
	}
	assert.Empty(t, left, "no goroutine of a wait is left")
	b.deferredRuns.Done()
	assert.True(t, waitWithin(&b.deferredRuns, time.Second), "done: the wait returns at once")
}

// goroutineStacks is the stack of every goroutine of the process, by the
// goroutine's id, and the id of the calling goroutine, whose stack
// runtime.Stack writes first.
func goroutineStacks() (stacks map[string]string, self string) {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	stacks = map[string]string{}
	for _, g := range strings.Split(string(buf), "\n\n") {
		f := strings.Fields(g)
		if len(f) < 2 || f[0] != "goroutine" {
			continue
		}
		if self == "" {
			self = f[1]
		}
		stacks[f[1]] = g
	}
	return stacks, self
}

// startedBy reports whether stack is that of a goroutine that goroutine id
// started (its "created by ... in goroutine id" line).
func startedBy(stack, id string) bool {
	return regexp.MustCompile(`(?m)^created by \S+ in goroutine ` + regexp.QuoteMeta(id) + `$`).MatchString(stack)
}

// framesIn reports whether a frame of stack, or the line that started it,
// is in file.
func framesIn(stack, file string) bool {
	return regexp.MustCompile(`[/\\]` + regexp.QuoteMeta(file) + `:\d+`).MatchString(stack)
}
