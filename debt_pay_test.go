package main

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// N3 (H-B2 r3, blind r2 #3, scoped SR2-2): a tidy tick's debt payments are
// bounded. They run after the in-memory sweeps; they stop at the first
// write that fails (debtTickFailures), so a failing database costs a tick
// one statement whatever the debt; the next tick starts after the write
// that failed, so none starves the others; owed deletes and purges go in
// batches of deletionChunk rows, at most debtTickStatements statements a
// tick; and they end with the context of the tick, the bot's.

// countDeletes counts, from now on, the deletes of messages, failing them
// while fail says so, in a callback before their transactions.
func countDeletes(t *testing.T, db *gorm.DB, fail func(tx *gorm.DB) bool) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	name := "test:count_deletes"
	require.NoError(t, db.Callback().Delete().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table != "messages" {
			return
		}
		n.Add(1)
		if fail(tx) {
			_ = tx.AddError(errors.New("database is locked"))
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Delete().Remove(name) })
	return &n
}

// owedTotal is how many writes b owes in all.
func owedTotal(b *Bot) int {
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	total := 0
	for _, debt := range b.owed {
		total += len(debt)
	}
	return total
}

// rowIDs is n row ids from first on.
func rowIDs(first, n int) []uint {
	ids := make([]uint, n)
	for i := range ids {
		ids[i] = uint(first + i)
	}
	return ids
}

// A failing database costs a tick one statement, however much is owed.
func TestDebtPay_AFailingDatabaseCostsATickOneStatement(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	for chat := int64(1); chat <= 20; chat++ {
		b.owe(chatKey(7800+chat), owedDelete, rowIDs(int(chat)*1000, 10), owedWrite{})
	}
	statements := countDeletes(t, b.db, func(*gorm.DB) bool { return true })
	b.payDebts()
	assert.EqualValues(t, 1, statements.Load(), "the first failure ends the tick's payments")
	assert.Equal(t, 200, owedTotal(b), "nothing paid")
}

// A write that always fails starves no other: each tick starts after the
// write that failed last.
func TestDebtPay_AWriteThatAlwaysFailsStarvesNoOther(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.owe(chatKey(7901), owedSettle, []uint{500000}, owedWrite{fix: true, marks: []uint{1}}) // first in the order
	for chat := int64(7902); chat <= 7905; chat++ {
		b.owe(chatKey(chat), owedDelete, rowIDs(int(chat)*10, 3), owedWrite{})
	}
	failSettles(t, b.db) // the settle always fails
	for range 2 {
		b.payDebts()
	}
	assert.Equal(t, 1, owedTotal(b), "everything else paid")
	assert.True(t, owes(b, chatKey(7901)), "the failing write is still owed")
}

// Owed deletes and purges go in batches of deletionChunk rows, one
// statement each, at most debtTickStatements a tick: a debt of 10,000 rows
// owed a delete and a purge each is paid in one tick of 40 statements.
func TestDebtPay_DeletesAndPurgesGoInBatches(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	ids := rowIDs(1, 10000)
	b.owe(chatKey(8001), owedDelete, ids, owedWrite{})
	b.owe(chatKey(8001), owedPurge, ids, owedWrite{})
	statements := countDeletes(t, b.db, func(*gorm.DB) bool { return false })
	b.payDebts()
	assert.EqualValues(t, 40, statements.Load(), "20 batches of deletes, 20 of purges")
	assert.Zero(t, owedTotal(b), "paid in one tick")

	// Past the cap, the rest waits for the next tick.
	b.owe(chatKey(8002), owedDelete, rowIDs(20001, deletionChunk*(debtTickStatements+6)), owedWrite{})
	statements.Store(0)
	b.payDebts()
	assert.EqualValues(t, debtTickStatements, statements.Load(), "a tick makes at most its cap")
	assert.Equal(t, 6*deletionChunk, owedTotal(b))
	b.payDebts()
	assert.Zero(t, owedTotal(b), "the next tick pays the rest")
}

// A batched purge marks the database erased; a batch that fails settles
// nothing.
func TestDebtPay_ABatchedPurgeMarksTheDatabaseErasedAndAFailedBatchSettlesNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	b.owe(chatKey(8101), owedPurge, rowIDs(1, 3), owedWrite{})
	fail := new(atomic.Bool)
	fail.Store(true)
	countDeletes(t, b.db, func(*gorm.DB) bool { return fail.Load() })
	b.walErased().Store(false)
	b.payDebts()
	assert.Equal(t, 3, owedTotal(b), "a failed batch settles none of its rows")
	assert.False(t, b.walErased().Load())
	fail.Store(false)
	b.payDebts()
	assert.Zero(t, owedTotal(b), "a batch that goes through settles each of its rows")
	assert.True(t, b.walErased().Load(), "a paid purge marks the database erased")
}

// The payments end with their context: a tick whose context ended (the bot
// stopping) makes no statement, and one whose context ends during a
// statement makes none after it.
func TestDebtPay_PaymentsEndWithTheirContext(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	b.owe(chatKey(8201), owedDelete, rowIDs(1, 3), owedWrite{})
	b.owe(chatKey(8202), owedDelete, rowIDs(10, 3), owedWrite{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	statements := countDeletes(t, b.db, func(*gorm.DB) bool { return false })
	b.payDebtsIn(ctx)
	assert.Zero(t, statements.Load(), "an ended context: no statement")

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register("test:stop_mid_tick", func(*gorm.DB) { cancel() }))
	t.Cleanup(func() { _ = b.db.Callback().Delete().Remove("test:stop_mid_tick") })
	b.payDebtsIn(ctx)
	assert.EqualValues(t, 1, statements.Load(), "the bot stops during the first statement: none after it")
	assert.Equal(t, 6, owedTotal(b), "the statement it ended fails, and stays owed")
}

// The in-memory sweeps run before the payments: a database that answers
// each statement only after a wait delays none of them.
func TestDebtPay_TheInMemorySweepsRunBeforeThePayments(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	storeUserText(t, b, 8301, "hello")
	b.owe(chatKey(8302), owedDelete, rowIDs(1, 3), owedWrite{})
	advance(b, 2*memoryIdle)
	var loadedAtPayment atomic.Bool
	countDeletes(t, b.db, func(*gorm.DB) bool {
		if loaded(b, chatKey(8301)) {
			loadedAtPayment.Store(true) // any payment that ran before the idle sweep
		}
		time.Sleep(20 * time.Millisecond)
		return true
	})
	b.sweepState()
	assert.False(t, loadedAtPayment.Load(), "the idle memory was unloaded before the payments ran")
}

// M2S-d: a payment takes off only the record it paid: a trim owed again
// during its payment, merged with another message, stays owed, and the tick
// counts no write paid, as its record is still owed (settleUnit; scoped E1
// L4).
func TestDebtPay_AWriteOwedAgainDuringItsPaymentStaysOwed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, album := albumOwedIn(t)
	b.owe(shopChat, owedTrim, []uint{album.ID}, owedWrite{gone: map[int]bool{11: true}})
	var once sync.Once
	name := "test:owe_again_mid_trim"
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == "messages" && slices.Contains(tx.Statement.Selects, "TelegramMessageIDs") {
			once.Do(func() { b.owe(shopChat, owedTrim, []uint{album.ID}, owedWrite{gone: map[int]bool{12: true}}) })
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
	paid := b.payDebts()
	w := owedRecord(t, b, shopChat, album.ID, owedTrim)
	assert.True(t, w.gone[12], "the message owed again is still owed")
	assert.Zero(t, paid, "the tick counts no write paid")
}

// P6 (H-B2 r4, scoped SR3-2): a settle's statements take the tick's
// context: a stop during its statement ends it, and nothing is paid.
// Scoped RP3, inverted.
func TestDebtPay_ASettlesStatementsEndWithTheTick(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	k := chatKey(7451)
	storeUserText(t, b, 7451, "Q-CTX")
	turn := filingTurn(t, b, k)
	settles := failSettles(t, b.db)
	_, err := b.recordTurnReply(turn, k, "REPLY-CTX")
	require.NoError(t, err)
	b.finishTurn(turn)
	settles.Store(false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var fired atomic.Bool
	name := "test:stop_mid_settle"
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if set, ok := tx.Statement.Dest.(map[string]any); ok {
			if _, settling := set["answers_telegram_id"]; settling && fired.CompareAndSwap(false, true) {
				cancel() // the bot stops during the settle's statement
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
	assert.Zero(t, b.payDebtsIn(ctx), "the settle ends with the tick's context")
	assert.True(t, owes(b, k), "still owed")
}

// P6: the tidy loop's ticks pay with the bot's context: a stop during a
// tick's first payment makes no other.
func TestDebtPay_TheTidyTicksPayWithTheBotsContext(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	for chat := int64(8401); chat <= 8403; chat++ {
		b.owe(chatKey(chat), owedDelete, rowIDs(int(chat)*10, 3), owedWrite{})
	}
	b.jobs.tidy = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var statements atomic.Int32
	name := "test:stop_after_first_payment"
	require.NoError(t, b.db.Callback().Delete().After("gorm:commit_or_rollback_transaction").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == "messages" && statements.Add(1) == 1 {
			cancel() // the bot stops as the first payment goes through
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Delete().Remove(name) })
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.tidy(ctx)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("tidy did not stop")
	}
	assert.EqualValues(t, 1, statements.Load(), "no payment after the stop")
	assert.Equal(t, 6, owedTotal(b))
}

// P8 (scoped SR3-7): each sweep of the tick runs on its own: one that
// panics skips none of the others, nor the payments.
func TestDebtPay_ASweepThatPanicsSkipsNothingElse(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.userLimitersMu.Lock()
	b.userLimiters[424242] = nil // the limiter sweep panics on it
	b.userLimitersMu.Unlock()
	b.owe(chatKey(8501), owedDelete, rowIDs(1, 3), owedWrite{})
	storeUserText(t, b, 8502, "hello")
	advance(b, 2*memoryIdle)
	assert.NotPanics(t, b.sweepState)
	assert.Zero(t, owedTotal(b), "the payments ran")
	assert.False(t, loaded(b, chatKey(8502)), "and the idle sweep")
	require.True(t, b.userLimitersMu.TryLock(), "the sweep that panicked holds no lock")
	delete(b.userLimiters, 424242)
	b.userLimitersMu.Unlock()
}
