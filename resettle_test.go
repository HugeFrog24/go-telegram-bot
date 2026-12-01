package main

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Q4 (H-B2 r5, scoped SR4-4): P2's same-tick follow-up (resettled), the
// settle owed aside in place of one whose retry wrote the reply live as its
// deletion was owed, keeps the tick's bounds: its failure is the tick's,
// its cost counts against the cap before it runs, and the retry it
// replaces is not counted as paid.

// settleRetryOwingDelete files a reply in shopChat whose settle is owed
// live, and has its retry's write owe the reply's delete (the customer
// deleting it as it writes), the follow-up's write then failing when
// failFollowUp. It returns the reply and the count of settle writes.
func settleRetryOwingDelete(t *testing.T, b *Bot, failFollowUp bool) (Message, *atomic.Int32) {
	t.Helper()
	storeTgIn(t, b, shopChat, 31, "QUESTION")
	turn := filingTurn(t, b, shopChat)
	b.noteSent(turn, delivered{text: "REPLY", ids: []int{901}})
	settles := failSettles(t, b.db)
	reply, err := b.recordTurnReply(turn, shopChat, "REPLY")
	require.NoError(t, err)
	b.finishTurn(turn)
	require.True(t, owes(b, shopChat))
	settles.Store(false)
	writes := new(atomic.Int32)
	name := "test:retry_owes_delete"
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if set, ok := tx.Statement.Dest.(map[string]any); ok {
			if _, settling := set["answers_telegram_id"]; settling {
				switch writes.Add(1) {
				case 1:
					b.owe(shopChat, owedDelete, []uint{reply.ID}, owedWrite{})
				case 2:
					if failFollowUp {
						_ = tx.AddError(errors.New("disk I/O error"))
					}
				}
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
	return reply, writes
}

// otherDeletes owes, in n conversations of connection conn, a delete of a
// row that does not exist (paid in one statement), and returns them.
func otherDeletes(b *Bot, conn string, n int) []convKey {
	var keys []convKey
	for c := range n {
		k := convKey{businessConnectionID: conn, chatID: int64(70000 + c)}
		b.owe(k, owedDelete, []uint{uint(800000 + c)}, owedWrite{})
		keys = append(keys, k)
	}
	return keys
}

// Scoped SP3, inverted: the follow-up fails: the tick ends there, the next
// conversation's owed delete waits.
func TestDebtPay_AFailingResettleEndsTheTick(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	_, writes := settleRetryOwingDelete(t, b, true)
	next := otherDeletes(b, "bc9", 1)[0] // after shopChat in the tick's order
	b.payDebts()
	assert.Equal(t, int32(2), writes.Load(), "the retry and its follow-up ran")
	assert.True(t, owes(b, next), "the tick ended at the failed follow-up")
	b.payDebts()
	assert.False(t, owes(b, next))
}

// The follow-up does not fit in the tick's cap: it is not made; the next
// tick starts with it (and the reply's delete), whatever is owed after it.
func TestDebtPay_AResettleThatDoesNotFitStartsTheNextTick(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	reply, writes := settleRetryOwingDelete(t, b, false)
	for c := range debtTickStatements - 1 { // paid before shopChat's settle
		b.owe(chatKey(int64(60000+c)), owedDelete, []uint{uint(900000 + c)}, owedWrite{})
	}
	after := otherDeletes(b, "bc9", debtTickStatements) // a tick's worth after it
	b.payDebts()
	assert.Equal(t, int32(1), writes.Load(), "the retry only: its follow-up does not fit")
	assert.True(t, owes(b, after[0]), "nothing after it")
	b.payDebts()
	assert.Equal(t, int32(2), writes.Load(), "the next tick started with it")
	row := albumRow(t, b, reply.ID)
	assert.True(t, row.DeletedAt.Valid, "its delete paid first")
	assert.False(t, owes(b, shopChat))
	assert.Equal(t, []string{"QUESTION"}, memoryIn(restarted(t, b), shopChat))
}

// The retry whose record was replaced meanwhile (owed aside) is not
// counted as paid: only the follow-up that paid it is.
func TestDebtPay_ARetryWhoseRecordWasReplacedIsNotCountedAsPaid(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	_, writes := settleRetryOwingDelete(t, b, false)
	assert.Equal(t, 1, b.payDebts())
	assert.Equal(t, int32(2), writes.Load())
}

// A batch's record owed again as its payment writes (here: for good too)
// stays owed, and is not counted as paid; the next tick pays it.
func TestDebtPay_ABatchRecordOwedAgainMeanwhileIsNotCountedAsPaid(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	k := chatKey(8601)
	b.owe(k, owedDelete, rowIDs(1, 3), owedWrite{})
	var once atomic.Bool
	name := "test:owed_again_as_paid"
	require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == "messages" && once.CompareAndSwap(false, true) {
			b.owe(k, owedDelete, []uint{2}, owedWrite{hard: true})
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Delete().Remove(name) })
	assert.Equal(t, 2, b.payDebts())
	assert.True(t, owedRecord(t, b, k, 2, owedDelete).hard, "owed again: still owed")
	assert.Equal(t, 1, b.payDebts())
	assert.False(t, owes(b, k))
}
