package main

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// M6 (H-B2 r2, scoped F5): an update being handled, a deletion and an
// edit hold their conversation in flight (L1), so an eviction mid-handler
// never splits what the handler changes in memory from what it writes; a
// deferred rerun holds its conversation until it runs, and does not run
// once its update's context ended. The stand-down loads the memory it
// changes, so it is never lost to an eviction.

// evictMidWrite runs, once, as the first update of messages whose values
// match starts, mid-handler: every memory not in flight unloads, its idle
// time passed, and conversation k loads again, as an update of it arriving
// then would load it.
func evictMidWrite(t *testing.T, b *Bot, k convKey, match func(map[string]any) bool) *atomic.Bool {
	t.Helper()
	b.memoryIdle = time.Millisecond
	var fired atomic.Bool
	name := "test:evict_mid_write"
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		set, ok := tx.Statement.Dest.(map[string]any)
		if !ok || tx.Statement.Table != "messages" || !match(set) || !fired.CompareAndSwap(false, true) {
			return
		}
		advance(b, time.Second)
		b.sweepIdleMemories()
		b.getOrCreateChatMemory(k)
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
	return &fired
}

// memoryMessage is the copy in conversation k's memory of the message with
// text.
func memoryMessage(t *testing.T, b *Bot, k convKey, text string) Message {
	t.Helper()
	mem := b.getOrCreateChatMemory(k)
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	i := slices.IndexFunc(mem.Messages, func(m Message) bool { return m.Text == text })
	require.GreaterOrEqual(t, i, 0, "%q in memory", text)
	return mem.Messages[i]
}

// The stand-down loads the memory it changes: called on a conversation
// whose memory is not loaded, it stands the customer's message down there.
func TestHold_AStandDownOfAnUnloadedConversationIsNotLost(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	storeTgIn(t, b, shopChat, 41, "CUSTOMER: price?")
	require.Positive(t, idleAll(b))
	stood, ok := b.standDown(shopChat, 42)
	require.True(t, ok)
	assert.Len(t, stood, 1)
	assert.Equal(t, 42, memoryMessage(t, b, shopChat, "CUSTOMER: price?").StoodDownBy, "stood down in memory")
}

// SR-L1a: the owner's hand reply, its update held, stands the customer's
// message down in memory and in its row; an eviction between the two
// leaves the memory as it is.
func TestHold_AnUpdateHoldsItsMemoryBetweenTheStandDownAndItsMark(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	storeTgIn(t, b, shopChat, 41, "CUSTOMER: price?")
	fired := evictMidWrite(t, b, shopChat, func(set map[string]any) bool { return set["stood_down_by"] == 42 })
	b.handleUpdate(context.Background(), nil, ownerText(42, "OWNER: 10 euros"))
	waitAllIdle(t, b)
	require.True(t, fired.Load())
	assert.Equal(t, 42, memoryMessage(t, b, shopChat, "CUSTOMER: price?").StoodDownBy, "the stand-down stays")
}

// SR-L1b: the deletion of the owner's hand reply, held, brings the
// customer's message back in memory and in its row, and the bot answers
// it; an eviction between the two leaves the memory as it is.
func TestHold_ADeletionHoldsItsMemoryBetweenTheRestoreAndItsMark(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	storeTgIn(t, b, shopChat, 41, "CUSTOMER: price?")
	b.handleUpdate(context.Background(), nil, ownerText(42, "OWNER: wrong chat, sorry"))
	waitAllIdle(t, b)
	require.Equal(t, 42, memoryMessage(t, b, shopChat, "CUSTOMER: price?").StoodDownBy)
	fired := evictMidWrite(t, b, shopChat, func(set map[string]any) bool {
		by, ok := set["stood_down_by"]
		return ok && by == 0
	})
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 42))
	settle(t, b)
	require.True(t, fired.Load())
	assert.Zero(t, memoryMessage(t, b, shopChat, "CUSTOMER: price?").StoodDownBy, "unanswered again in memory")
	assert.Len(t, stub.requestBetas(), 1, "and answered")
}

// SR-L1c: an edit, held, corrects the message in memory and in its row; an
// eviction between the two leaves the memory as it is.
func TestHold_AnEditHoldsItsMemoryBetweenTheMemoryAndTheRow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	const chat = int64(123)
	storeUserMessage(t, b, chat, 41, "How much is one?")
	answerInTurn(t, b, chat, "Ten.")
	fired := evictMidWrite(t, b, chatKey(chat), func(set map[string]any) bool { return set["text"] == "How much are two?" })
	b.handleUpdate(context.Background(), nil, editUpdate(chat, 41, "How much are two?"))
	waitAllIdle(t, b)
	require.True(t, fired.Load())
	assert.Equal(t, []string{"How much are two?", "Ten."}, memoryTexts(b, chat), "the edit stays in memory")
}

// SR-L5a: a deferred rerun holds its conversation in flight until it runs.
func TestHold_ADeferredRerunHoldsItsConversation(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	storeTgIn(t, b, shopChat, 41, "CUSTOMER: price?")
	b.deferRestart(shopChat, turnRequest{ctx: context.Background()}.to(replyTarget{chatID: customer.ID, businessConnectionID: "bc1"}), time.Hour)
	defer b.stopDeferredRestarts(time.Second)
	idleAll(b)
	assert.True(t, loaded(b, shopChat), "in flight: kept")
}

// SR-L5b: a deferred rerun whose update's context ended runs nothing.
func TestHold_ADeferredRerunOfAnEndedUpdateRunsNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	_ = captureInfo(t)
	storeTgIn(t, b, shopChat, 41, "CUSTOMER: price?")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b.deferRestart(shopChat, turnRequest{ctx: ctx}.to(replyTarget{chatID: customer.ID, businessConnectionID: "bc1"}), time.Millisecond)
	require.True(t, waitWithin(&b.deferredRuns, 5*time.Second))
	waitAllIdle(t, b)
	b.turnsMu.Lock()
	seq := b.turnSeq
	b.turnsMu.Unlock()
	assert.Zero(t, seq, "no turn began")
	assert.Empty(t, stub.requestBetas(), "no model call")
	assert.Empty(t, tg.sent(), "nothing sent")
}
