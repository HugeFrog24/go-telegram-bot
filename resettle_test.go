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
	reply := replySettleOwed(t, b)
	writes := countSettles(t, b, func(n int32, tx *gorm.DB) {
		switch n {
		case 1:
			b.owe(shopChat, owedDelete, []uint{reply.ID}, owedWrite{})
		case 2:
			if failFollowUp {
				_ = tx.AddError(errors.New("disk I/O error"))
			}
		}
	})
	return reply, writes
}

// replySettleOwed files a reply in shopChat, sent as 901, whose settle is
// owed live (its settling write failed), and returns it.
func replySettleOwed(t *testing.T, b *Bot) Message {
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
	return reply
}

// countSettles counts the reply rows' settling writes from now on, and
// has during (when given) see the nth as it goes to the database.
func countSettles(t *testing.T, b *Bot, during func(n int32, tx *gorm.DB)) *atomic.Int32 {
	t.Helper()
	writes := new(atomic.Int32)
	name := "test:count_settles"
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if set, ok := tx.Statement.Dest.(map[string]any); ok {
			if _, settling := set["answers_telegram_id"]; settling {
				n := writes.Add(1)
				if during != nil {
					during(n, tx)
				}
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
	return writes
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

// HC2-52: the follow-up that fits the tick's cap exactly (62 deletes, the
// retry and it: 64) is made in the same tick, and nothing after it: the
// cap is a bound it may reach. A cap checked with >= (the round-5 survivor)
// leaves it to the next tick.
func TestDebtPay_AResettleThatFitsTheCapExactlyIsMadeInTheSameTick(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	reply, writes := settleRetryOwingDelete(t, b, false)
	for c := range debtTickStatements - 2 { // paid before shopChat's settle
		b.owe(chatKey(int64(60000+c)), owedDelete, []uint{uint(900000 + c)}, owedWrite{})
	}
	after := otherDeletes(b, "bc9", 1) // after it in the tick's order
	b.payDebts()
	assert.Equal(t, int32(2), writes.Load(), "the retry and its follow-up, the cap reached exactly")
	assert.False(t, owesOnto(b, shopChat, reply.ID, owedSettle), "the follow-up paid: its record taken off")
	assert.True(t, owes(b, after[0]), "the cap spent: nothing after it")
}

// HC2-52's fresh pass (asideCoveredSettles, resettled): what puts a settle
// aside, and what follows a payment up, touches settles alone.

// A settle already aside, whose reply an unread deletion owed as it is paid
// covers, is not put aside again (a record of its own that its payment
// could not take off, and that the same tick would write once more): it is
// written once, and taken off.
func TestSettleDebt_ASettleAsideIsNotPutAsideAgainAsItIsPaid(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	reply := replySettleOwed(t, b)
	b.owe(shopChat, owedDelete, []uint{reply.ID}, owedWrite{}) // puts the settle aside (P2)
	require.True(t, owedRecord(t, b, shopChat, reply.ID, owedSettle).aside)
	writes := countSettles(t, b, func(n int32, _ *gorm.DB) {
		if n == 1 { // the customer deletes the reply, its rows unread, as it is written
			b.oweUnread(shopChat, map[int]bool{901: true}, nil, 0)
		}
	})
	b.payDebts()
	assert.Equal(t, int32(1), writes.Load(), "written once")
	assert.False(t, owesOnto(b, shopChat, reply.ID, owedSettle), "paid: taken off")
}

// A delete whose payment an unread deletion owed in its conversation meets
// is taken off as paid: putting settles aside leaves every other record as
// it is.
func TestDebtPay_ADeletePaidAsAnUnreadDeletionIsOwedIsTakenOff(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	k := chatKey(8602)
	b.owe(k, owedDelete, []uint{7}, owedWrite{})
	var once atomic.Bool
	name := "test:unread_owed_as_paid"
	require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == "messages" && once.CompareAndSwap(false, true) {
			b.oweUnread(k, map[int]bool{70: true}, nil, 0)
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Delete().Remove(name) })
	assert.Equal(t, 1, b.payDebts())
	assert.False(t, owesOnto(b, k, 7, owedDelete), "paid: taken off")
}

// A row's delete, paid before the settle owed aside of the same row (by
// op), makes no follow-up (resettled follows up a settle's payment alone):
// one there would be a payment of nothing, its place the delete's, that
// spends the tick's cap. With the tick filled to exactly 64 by them, the
// settle is still paid in it, and written once.
func TestDebtPay_ARowsDeleteMakesNoFollowUpOfItsSettle(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	reply := replySettleOwed(t, b)
	b.owe(shopChat, owedDelete, []uint{reply.ID}, owedWrite{}) // puts the settle aside (P2)
	require.True(t, owedRecord(t, b, shopChat, reply.ID, owedSettle).aside)
	for c := range debtTickStatements - 2 { // paid before shopChat's delete and settle
		b.owe(chatKey(int64(60000+c)), owedDelete, []uint{uint(900000 + c)}, owedWrite{})
	}
	writes := countSettles(t, b, nil)
	assert.Equal(t, debtTickStatements, b.payDebts(), "every payment, the cap reached exactly")
	assert.Equal(t, int32(1), writes.Load(), "the settle written once")
	assert.False(t, owes(b, shopChat))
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
