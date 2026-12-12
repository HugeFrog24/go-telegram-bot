package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// HC2-57's pins: the retry of a restoration whose read failed
// (handReplyRetries, retryHandReplies) answers nothing twice, reads the
// hand replies kept again, starts no turn once the bot stops, and tries a
// few conversations a tick, in turn. The red is
// TestHandReply_ARestorationWhoseReadFailedIsTriedAgainByTheTick
// (business_handreply_deleted_test.go).

// retriesPending is how many conversations' restorations b keeps to try
// again.
func retriesPending(b *Bot) int {
	b.handReplyRetries.mu.Lock()
	defer b.handReplyRetries.mu.Unlock()
	return len(b.handReplyRetries.ids)
}

// A read that fails keeps the conversation for a retry, and the retry,
// done, keeps nothing.
func TestHandReply_ARetryIsKeptUntilItIsDone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	logged := captureErrorsLocked(t)
	standDownByHand(t, b)
	deleteHandReplyWhileAReadFails(t, b, logged, "stood_down_by IN", "reading the messages the owner's deleted hand reply answered")
	require.Equal(t, 1, retriesPending(b), "kept for a retry")
	tidyTick(t, b)
	require.Len(t, stub.requestBetas(), 1)
	assert.Zero(t, retriesPending(b), "done")
}

// A retry run again, after one that restored the question, answers
// nothing twice: its row no longer stands down by the deleted reply.
func TestHandReply_ARetryRunTwiceAnswersNothingTwice(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	_ = captureInfo(t)
	logged := captureErrorsLocked(t)
	standDownByHand(t, b)
	deleteHandReplyWhileAReadFails(t, b, logged, "hand_reply = ?", "reading the owner's hand replies in chat")
	tidyTick(t, b)
	require.Len(t, stub.requestBetas(), 1)
	b.handReplyRetries.add(shopChat, []int{81})
	tidyTick(t, b)
	assert.Len(t, stub.requestBetas(), 1, "nothing answered twice")
	assert.Len(t, tg.sent(), 1)
	assert.Zero(t, storedRow(t, b, customer.ID, "CUSTOMER: price?").StoodDownBy)
	assert.Zero(t, retriesPending(b))
}

// Hand replies the owner sends before the retry answer the question too:
// the retry reads the hand replies kept again, and the question stays
// answered, by the first of them sent after it, 82. Memory knows only the
// newest, 84 (its boundary, which restoreStoodDown adds to what it read):
// a retry that read none again would have 84 answer it.
func TestHandReply_ARetryReadsTheHandRepliesSentSince(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	logged := captureErrorsLocked(t)
	standDownByHand(t, b)
	deleteHandReplyWhileAReadFails(t, b, logged, "stood_down_by IN", "reading the messages the owner's deleted hand reply answered")
	b.handleUpdate(context.Background(), nil, ownerText(82, "OWNER: it's $5"))
	b.handleUpdate(context.Background(), nil, ownerText(84, "OWNER: anything else?"))
	settle(t, b)
	tidyTick(t, b)
	assert.Empty(t, stub.requestBetas(), "the replies sent since answer it")
	assert.Equal(t, 82, storedRow(t, b, customer.ID, "CUSTOMER: price?").StoodDownBy, "by the first of them, as read again")
	assert.Zero(t, retriesPending(b))
}

// A tick whose context has ended (the bot stopping) tries none; a retry the
// bot stops during (here while its lookup waits for the cache's lock, held
// by the test until the retry holds the conversation) restores the
// question and starts no turn, as a payment's restoration (HC2-51).
func TestHandReply_ARetryOnceTheBotStopsStartsNoTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t, candleFarmStream()))
	_ = captureInfo(t)
	logged := captureErrorsLocked(t)
	standDownByHand(t, b)
	deleteHandReplyWhileAReadFails(t, b, logged, "hand_reply = ?", "reading the owner's hand replies in chat")
	ended, end := context.WithCancel(context.Background())
	end()
	b.retryHandReplies(ended)
	b.maintaining.Wait()
	require.Equal(t, 1, retriesPending(b), "a tick whose context ended tries none")
	require.Equal(t, 81, storedRow(t, b, customer.ID, "CUSTOMER: price?").StoodDownBy)

	holds := func() int {
		b.holdsMu.Lock()
		defer b.holdsMu.Unlock()
		return b.holds[shopChat]
	}
	require.Zero(t, holds())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.businessConnsMu.Lock() // the retry's lookup waits for it
	locked := true
	defer func() {
		if locked {
			b.businessConnsMu.Unlock()
		}
	}()
	b.retryHandReplies(ctx)
	require.Eventually(t, func() bool { return holds() > 0 }, 5*time.Second, time.Millisecond, "the retry holds the conversation, its lookup waiting")
	cancel() // the bot stops during the lookup
	b.businessConnsMu.Unlock()
	locked = false
	b.maintaining.Wait()
	assert.False(t, b.hasPendingIntake(shopChat), "no turn once the bot stops")
	assert.Zero(t, storedRow(t, b, customer.ID, "CUSTOMER: price?").StoodDownBy, "restored all the same")
	assert.Zero(t, retriesPending(b), "done")
	settle(t, b)
}

// A tick tries handReplyRetriesPerTick conversations at most, going on from
// the one after the last it tried: with one more than that whose reads keep
// failing, the first tick tries that many, each kept again, and the second
// the one left first.
func TestHandReply_ATickTriesAFewRetriesInTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	logged := captureErrorsLocked(t)
	failReads(t, b, "hand_reply = ?", -1)
	var convs []convKey
	for c := range handReplyRetriesPerTick + 1 {
		k := convKey{businessConnectionID: "bc1", chatID: int64(40000 + c)}
		convs = append(convs, k)
		b.handReplyRetries.add(k, []int{90})
	}
	tried := func(k convKey) int {
		return strings.Count(logged.String(), fmt.Sprintf("reading the owner's hand replies in chat %v:", k))
	}
	b.retryHandReplies(context.Background())
	b.maintaining.Wait()
	n := 0
	for _, k := range convs {
		n += tried(k)
	}
	assert.Equal(t, handReplyRetriesPerTick, n, "a tick's worth")
	assert.Zero(t, tried(convs[len(convs)-1]), "the last waits")
	assert.Equal(t, len(convs), retriesPending(b), "each kept again")
	b.retryHandReplies(context.Background())
	b.maintaining.Wait()
	assert.Equal(t, 1, tried(convs[len(convs)-1]), "the one left, first")
	for _, k := range convs {
		assert.Positive(t, tried(k), "%v tried", k)
	}
}
