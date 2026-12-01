package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Scoped r4 N1 and N1c: two deletions of the business owner's hand replies
// that overlap, or a new hand reply stored while a deletion restores, never
// lose a question (I4, D5) and never answer one a surviving hand reply
// answers (D1). A question already in memory that the conversation's boundary
// (the newest hand reply kept) answers stays there, stood down by it, rather
// than leaving memory at its rejoin; and a restore counts that boundary as a
// hand reply kept, though it was stored after the restore read them.

// rowByText is the row of a stored message by its text, soft-deleted
// included.
func rowByText(t *testing.T, b *Bot, text string) Message {
	t.Helper()
	var row Message
	require.NoError(t, b.db.Unscoped().Where("text = ?", text).Limit(1).Find(&row).Error)
	return row
}

// requestsEndingWith counts the requests to the model that ended with text.
func requestsEndingWith(t *testing.T, stub *anthropicStub, text string) int {
	t.Helper()
	n := 0
	for i := range stub.requestBetas() {
		if lastText(t, stub, i) == text {
			n++
		}
	}
	return n
}

// fourStreams is a stub that answers four requests.
func fourStreams(t *testing.T) *anthropicStub {
	return newAnthropicStub(t, candleFarmStream(), candleFarmStream(), candleFarmStream(), candleFarmStream())
}

// handAnsweredQ1 sets up Q1 (80) answered by the owner's H1 (81), and the
// bot's answer to Q2 (82), which read Q1 as answered by hand.
func handAnsweredQ1(t *testing.T, b *Bot, stub *anthropicStub) {
	t.Helper()
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "Q1: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER H1: it's $5"))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 82, customer, "Q2: delivery?"))
	settle(t, b)
	require.Len(t, stub.requestBetas(), 1, "the bot answers Q2, reading Q1 as answered by hand")
}

// Scoped r4 N1 (TestR4S_AgainQuestionRejoinRefusedByAReplyBeingDeleted): the
// deletion of H1 runs whole while the deletion of H2 has laid its tombstone
// but not yet restored. Q1's rejoin (strict D5) is refused by H2, still the
// boundary: Q1 stays in memory, stood down by H2, so H2's restore answers it.
func TestHandReply_ARejoinRefusedByAReplyBeingDeletedKeepsTheQuestion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := fourStreams(t)
	b, _ := historyTestBot(t, stub)
	handAnsweredQ1(t, b, stub)
	ctx := context.Background()
	b.handleUpdate(ctx, nil, businessText("bc1", 83, customer, "Q3: colours?"))
	b.handleUpdate(ctx, nil, ownerText(84, "OWNER H2: red and blue"))
	require.False(t, b.hasPendingIntake(shopChat), "Q3 stood down by H2")

	b.buryMessages(shopChat, []int{84}) // H2's deletion: its tombstone is down, its restore not run yet
	b.handleUpdate(ctx, nil, deletion("bc1", customer.ID, 81))
	assert.Contains(t, memoryIn(b, shopChat), "Q1: price?", "Q1 stays in the conversation, stood down by H2")
	b.handleUpdate(ctx, nil, deletion("bc1", customer.ID, 84))
	settle(t, b)
	time.Sleep(50 * time.Millisecond)
	settle(t, b)

	q1 := rowByText(t, b, "Q1: price?")
	assert.Contains(t, memoryIn(b, shopChat), "Q1: price?")
	inRequest := false
	for i := 1; i < len(stub.requestBetas()); i++ {
		inRequest = inRequest || strings.Contains(string(stub.body(t, i)), "Q1: price?")
	}
	assert.True(t, inRequest && q1.AnsweredOn != nil, "D5: with both hand replies gone, Q1 is answered")
	assert.Equal(t, 1, requestsEndingWith(t, stub, "Q1: price?")+requestsEndingWith(t, stub, "Q3: colours?"), "once")
}

// The control of N1: the two deletions handled one after the other.
func TestHandReply_TwoDeletionsInTurnAnswerTheQuestion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := fourStreams(t)
	b, _ := historyTestBot(t, stub)
	handAnsweredQ1(t, b, stub)
	ctx := context.Background()
	b.handleUpdate(ctx, nil, businessText("bc1", 83, customer, "Q3: colours?"))
	b.handleUpdate(ctx, nil, ownerText(84, "OWNER H2: red and blue"))
	b.handleUpdate(ctx, nil, deletion("bc1", customer.ID, 81))
	settle(t, b)
	b.handleUpdate(ctx, nil, deletion("bc1", customer.ID, 84))
	settle(t, b)
	assert.Contains(t, memoryIn(b, shopChat), "Q1: price?")
	assert.NotNil(t, rowByText(t, b, "Q1: price?").AnsweredOn)
}

// newHandReplyDuringRestore stores the owner's hand reply id once, when the
// restore of a deleted hand reply reads the rows it answered (after it read
// the hand replies kept).
func newHandReplyDuringRestore(t *testing.T, b *Bot, id int) *atomic.Bool {
	t.Helper()
	var fired atomic.Bool
	name := fmt.Sprintf("test:new_hand_reply_%d", id)
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register(name, func(db *gorm.DB) {
		if strings.Contains(fmt.Sprint(db.Statement.Clauses), "stood_down_by IN") && fired.CompareAndSwap(false, true) {
			b.handleUpdate(context.Background(), nil, ownerText(id, "OWNER H2: still $5"))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove(name) })
	return &fired
}

// Scoped r4 N1b (TestR4S_AgainQuestionRefusedByANewHandReplyThenThatReply
// Deleted): H2 lands while H1's deletion restores. Q1, which H2 answers too,
// stays in memory stood down by H2; once H2 is deleted in turn, Q1 is
// answered, once.
func TestHandReply_AQuestionANewHandReplyAnswersDuringARestoreIsKept(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := fourStreams(t)
	b, _ := historyTestBot(t, stub)
	handAnsweredQ1(t, b, stub)
	fired := newHandReplyDuringRestore(t, b, 85)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 81))
	settle(t, b)
	require.True(t, fired.Load(), "H2 landed during H1's restore")
	assert.True(t, slices.Contains(memoryIn(b, shopChat), "Q1: price?"), "Q1 stays in the conversation, answered by H2")
	assert.Equal(t, 85, rowByText(t, b, "Q1: price?").StoodDownBy)
	assert.Equal(t, 0, requestsEndingWith(t, stub, "Q1: price?"), "D1: H2 answers it")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 85))
	settle(t, b)
	assert.Equal(t, 1, requestsEndingWith(t, stub, "Q1: price?"), "D5: with both hand replies gone, Q1 is answered, once")
}

// Scoped r4 N1c (TestR4S_ARestoreIgnoresAHandReplyStoredDuringIt): H2,
// stored while the deletion of H1 restores, answers Q1, sent before it: the
// bot does not answer Q1 (D1).
func TestHandReply_ARestoreCountsAHandReplyStoredDuringIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream(), candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "Q1: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER H1: it's $5"))
	fired := newHandReplyDuringRestore(t, b, 85)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 81))
	settle(t, b)
	require.True(t, fired.Load())
	assert.Empty(t, stub.requestBetas(), "D1: H2, sent after Q1 and still there, answers it")
	assert.Equal(t, 85, rowByText(t, b, "Q1: price?").StoodDownBy)
}

// Scoped r4 N1, unsimulated (TestR4S_TwoHandReplyDeletionsHandledTogether
// LoseAQuestion): the deletion of H1 is handled while the deletion of H2
// deletes H2's row (a gorm hook before the default transaction): Q1 is
// answered, once.
func TestHandReply_TwoDeletionsHandledTogetherAnswerTheQuestionOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := fourStreams(t)
	b, _ := historyTestBot(t, stub)
	handAnsweredQ1(t, b, stub)
	ctx := context.Background()
	b.handleUpdate(ctx, nil, businessText("bc1", 83, customer, "Q3: colours?"))
	b.handleUpdate(ctx, nil, ownerText(84, "OWNER H2: red and blue"))

	var fired atomic.Bool
	require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register("test:h1_during_h2", func(db *gorm.DB) {
		if b.buried(shopChat, 84) && fired.CompareAndSwap(false, true) {
			b.handleUpdate(ctx, nil, deletion("bc1", customer.ID, 81)) // handled while H2's deletion runs
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Delete().Remove("test:h1_during_h2") })
	b.handleUpdate(ctx, nil, deletion("bc1", customer.ID, 84))
	settle(t, b)
	time.Sleep(50 * time.Millisecond)
	settle(t, b)
	require.True(t, fired.Load())
	assert.True(t, slices.Contains(memoryIn(b, shopChat), "Q1: price?"), "Q1 stays in the conversation")
	assert.Equal(t, 1, requestsEndingWith(t, stub, "Q1: price?"), "D5: with both hand replies gone, Q1 is answered, once")
}

// Stress finding (the r4s variation at -cpu 2, seed 114): the restore of a
// deleted hand reply marks a question another hand reply still answers as
// answered by that one, its cover. When the cover's own deletion has read
// the rows it answered before that mark, the question stands down for good
// by a deleted reply and is never answered (I4, D5). The restore checks each
// cover again after marking by it, as a stand-down's mark does.
func TestHandReply_ACoverDeletedWhileARestoreMarksByItStillAnswers(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream(), candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	ctx := context.Background()
	b.handleUpdate(ctx, nil, ownerText(81, "OWNER H1: it's $5"))
	b.handleUpdate(ctx, nil, businessText("bc1", 80, customer, "Q1: price?")) // handled after H1: refused at its join, aside
	require.Equal(t, 81, rowByText(t, b, "Q1: price?").StoodDownBy)
	b.handleUpdate(ctx, nil, ownerText(84, "OWNER H2: still $5"))

	var fired atomic.Bool
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:cover_deleted", func(db *gorm.DB) {
		if stoodDownWrite(db, 84) && fired.CompareAndSwap(false, true) {
			b.handleUpdate(ctx, nil, deletion("bc1", customer.ID, 84)) // the cover's deletion, handled meanwhile
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:cover_deleted") })
	b.handleUpdate(ctx, nil, deletion("bc1", customer.ID, 81))
	settle(t, b)
	require.True(t, fired.Load(), "the cover's deletion ran as the restore marked by it")

	assert.Zero(t, rowByText(t, b, "Q1: price?").StoodDownBy, "no question stands down by a deleted hand reply")
	assert.Equal(t, 1, requestsEndingWith(t, stub, "Q1: price?"), "D5: with both hand replies gone, Q1 is answered, once")
}
