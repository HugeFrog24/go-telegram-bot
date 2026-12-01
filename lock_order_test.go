package main

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// M1 (H-B2 r2, scoped F1, blind #3): a hold's release is a leaf. It takes
// no lock but holdsMu, so it may run under any lock: a stop releasing a
// deferred rerun's hold under restartsMu never deadlocks with a deletion
// that takes restartsMu under the memory and turn locks to restart a turn.

// stuckIn is the stacks of the goroutines that are in any of funcs.
func stuckIn(funcs ...string) string {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	var stuck []string
	for _, g := range strings.Split(string(buf), "\n\n") {
		for _, f := range funcs {
			if strings.Contains(g, f) {
				stuck = append(stuck, g)
				break
			}
		}
	}
	return strings.Join(stuck, "\n\n")
}

// storeTgIn is storeTextIn from the customer, as their Telegram message tg.
func storeTgIn(t *testing.T, b *Bot, k convKey, tg int, text string) Message {
	t.Helper()
	b.getOrCreateChatMemory(k)
	m := b.createMessage(k, customer.ID, customer.Username, "user", text, true)
	m.TelegramMessageID = tg
	require.NoError(t, b.storeMessage(&m))
	joined, ok := b.joinConversation(m)
	require.True(t, ok)
	return joined
}

func TestLockOrder_AReleaseRunsUnderAnyLock(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	storeUserText(t, b, 1, "hello")
	locks := map[string]sync.Locker{
		"chatMemoriesMu": &b.chatMemoriesMu, "chatMemoriesMu.RLocker": b.chatMemoriesMu.RLocker(), "turnsMu": &b.turnsMu,
		"intakeBuffersMu": &b.intakeBuffersMu, "albumBuffersMu": &b.albumBuffersMu, "restartsMu": &b.restartsMu,
		"userLimitersMu": &b.userLimitersMu, "businessConnsMu": &b.businessConnsMu, "tombstonesMu": &b.tombstonesMu,
		"connWorkMu": &b.connWorkMu,
	}
	for name, mu := range locks {
		release := b.hold(chatKey(1))
		mu.Lock() // another goroutine holds it, as the sweep holds the memory lock
		done := make(chan struct{})
		go func() {
			defer close(done)
			release()
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Errorf("a release waits on %s:\n%s", name, stuckIn("eviction.go"))
		}
		mu.Unlock()
		<-done
	}
	b.holdsMu.Lock()
	assert.Empty(t, b.holds, "every hold released")
	b.holdsMu.Unlock()
}

// A memory held past its idle time counts as used when its hold is
// released: the sweep that follows keeps it, and only one an idle time
// later unloads it.
func TestLockOrder_AReleasedMemoryCountsAsUsedAsItIsReleased(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	storeUserText(t, b, 1, "hello")
	release := b.hold(chatKey(1))
	assert.Zero(t, idleAll(b), "held: kept")
	release()
	assert.Zero(t, b.sweepIdleMemories(), "used as it was released: kept")
	assert.True(t, loaded(b, chatKey(1)))
	assert.Equal(t, 1, idleAll(b), "idle an idle time after its release: unloaded")
	b.holdsMu.Lock()
	assert.Empty(t, b.released, "the release times are read and dropped by the sweep")
	b.holdsMu.Unlock()

	// The cap pass reads them too: loading a third memory over a cap of
	// two unloads the one used least recently, not the one released last.
	b.memoryCap, b.memoryLowWater = 2, 2
	storeUserText(t, b, 2, "hello")
	release = b.hold(chatKey(2))
	advance(b, time.Minute)
	storeUserText(t, b, 3, "hello") // used after 2 was
	advance(b, time.Minute)
	release() // 2 used last
	advance(b, time.Minute)
	b.getOrCreateChatMemory(chatKey(4)) // over the cap
	assert.True(t, loaded(b, chatKey(2)), "released last: kept")
	assert.False(t, loaded(b, chatKey(3)), "used before 2's release: unloaded")

	// With no memory loaded, the sweep still forgets the release times.
	idleAll(b)
	b.hold(chatKey(5))()
	b.sweepIdleMemories()
	b.holdsMu.Lock()
	assert.Empty(t, b.released, "nothing loaded: forgotten all the same")
	b.holdsMu.Unlock()

	// A release older than the memory's last use moves nothing back.
	storeUserText(t, b, 6, "hello")
	b.hold(chatKey(6))()
	advance(b, 2*memoryIdle)
	b.getOrCreateChatMemory(chatKey(6)) // used now
	assert.Zero(t, b.sweepIdleMemories(), "used since its release: kept")
}

// Scoped P1, inverted: the stop takes restartsMu first, and a deletion's
// restart of a running turn waits for it under the memory and turn locks;
// the stop releases the deferred rerun's hold, and both finish.
func TestLockOrder_AStopAndADeletionsRestartBothFinish(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	model := &holdingModel{}
	model.hold.Store(true)
	b := restartBot(t, model, []string{"bc1"}, 5)
	_ = captureInfo(t)
	other := convKey{businessConnectionID: "bc2", chatID: 4242}
	b.deferRestart(other, turnRequest{ctx: context.Background()}.to(replyTarget{chatID: 4242, businessConnectionID: "bc2"}), time.Hour)
	asked := make(chan struct{})
	go func() {
		b.handleUpdate(context.Background(), nil, businessText("bc1", 100, customer, "Q: the question"))
		close(asked)
	}()
	heldRequest(t, b, model, shopChat, 1)

	b.restartsMu.Lock()
	stopped := make(chan struct{})
	go func() { b.stop(time.Now().Add(shutdownGrace)); close(stopped) }()
	time.Sleep(100 * time.Millisecond) // the stop waits on restartsMu first
	deleted := make(chan struct{})
	go func() { b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 1)); close(deleted) }()
	require.Eventually(t, func() bool { // the deletion holds the memory lock, waiting on restartsMu
		if b.chatMemoriesMu.TryRLock() {
			b.chatMemoriesMu.RUnlock()
			return false
		}
		return true
	}, 5*time.Second, time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	b.restartsMu.Unlock()

	for name, done := range map[string]chan struct{}{"stop": stopped, "deletion": deleted} {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			model.open()
			t.Fatalf("the %s did not finish in 5 s: deadlock\n%s", name, stuckIn("stopDeferredRestarts", "takeRestart"))
		}
	}
	model.open()
	<-asked // its turn ends with the bot, and its rerun after it
	waitAllIdle(t, b)
}

// Blind #3, inverted: the stop pauses inside restartsMu at its release of
// a deferred rerun's hold, while a Business deletion of a message an
// uncommitted turn read takes the memory and turn locks and waits on
// restartsMu to restart that turn. Only production functions hold the locks.
func TestLockOrder_StopDeferredRestartsAgainstADeletionRestartingAnUncommittedTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	q1 := storeTgIn(t, b, shopChat, 11, "question one")
	storeTgIn(t, b, shopChat, 12, "question two")
	req := turnRequest{ctx: context.Background(), userID: customer.ID}.to(replyTarget{chatID: customer.ID, businessConnectionID: "bc1"})
	turn, _, ok := b.beginTextTurn(req, b.newestAnswerableSeqInChat(shopChat))
	require.True(t, ok)
	b.snapshotForTurn(turn, b.getOrCreateChatMemory(shopChat))
	other := convKey{businessConnectionID: "bc1", chatID: 99}
	b.deferRestart(other, turnRequest{ctx: context.Background()}, time.Hour)

	b.holdsMu.Lock() // the stop pauses inside restartsMu, at the hold's release
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		b.stopDeferredRestarts(2 * time.Second)
	}()
	require.Eventually(t, func() bool {
		if b.restartsMu.TryLock() {
			b.restartsMu.Unlock()
			return false
		}
		return true
	}, 2*time.Second, time.Millisecond, "the stop holds restartsMu")
	deleted := make(chan struct{})
	go func() {
		defer close(deleted)
		b.deleteFromMemory(shopChat, map[int]bool{q1.TelegramMessageID: true}, []uint{q1.ID})
	}()
	require.Eventually(t, func() bool {
		if b.chatMemoriesMu.TryLock() {
			b.chatMemoriesMu.Unlock()
			return false
		}
		return true
	}, 2*time.Second, time.Millisecond, "the deletion holds chatMemoriesMu")
	time.Sleep(100 * time.Millisecond) // the deletion on into takeRestart
	b.holdsMu.Unlock()

	for name, done := range map[string]chan struct{}{"stop": stopped, "deletion": deleted} {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("the %s did not finish in 5 s: deadlock\n%s", name, stuckIn("stopDeferredRestarts", "takeRestart"))
		}
	}
	assert.Equal(t, cancelRestart, b.turnReason(turn), "the deletion restarted the turn")
	b.finishTurn(turn)
}
