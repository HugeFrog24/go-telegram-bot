package main

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Q3 (H-B2 r5, blind r4 #2, scoped SR4-3): an owed settle never writes live
// a reply an unread deletion covers: its decision (settleNow) reads the
// unread deletions as a load does, and an unread deletion owed as a retry
// writes (oweUnread) puts the settle owed aside, a record of its own, which
// the same tick writes (resettled, P2). Each through a restart.

// owedLiveSettle files, in shopChat, a reply sent as message 901 whose
// settle fails: owed live, its row aside. It returns the reply and the
// settles' failure's arm.
func owedLiveSettle(t *testing.T, b *Bot, text string) (Message, *atomic.Bool) {
	t.Helper()
	storeTgIn(t, b, shopChat, 31, "QUESTION")
	turn := filingTurn(t, b, shopChat)
	b.noteSent(turn, delivered{text: text, ids: []int{901}})
	settles := failSettles(t, b.db)
	reply, err := b.recordTurnReply(turn, shopChat, text)
	require.NoError(t, err)
	b.finishTurn(turn)
	require.False(t, owedRecord(t, b, shopChat, reply.ID, owedSettle).aside, "owed live")
	require.True(t, albumRow(t, b, reply.ID).Aside)
	return reply, settles
}

// Blind r4 BP2a and scoped SP4, inverted: the customer deletes the reply as
// its rows' read fails; writes recover, the read does not: the tick's settle
// writes it aside, and a restart before the deletion is paid loads nothing
// of it; once the read works, the tick deletes it.
func TestSettleDebt_AnUnreadDeletionOfAReplyOwedItsSettleKeepsItAside(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	reply, settles := owedLiveSettle(t, b, "REPLY DELETED, ITS ROWS UNREAD")
	reads := failRowsRead(t, b.db, "json_each")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 901))
	waitAllIdle(t, b)
	require.NotContains(t, memoryIn(b, shopChat), "REPLY DELETED, ITS ROWS UNREAD")
	settles.Store(false)
	b.payDebts()
	assert.True(t, albumRow(t, b, reply.ID).Aside, "written aside")
	assert.Equal(t, []string{"QUESTION"}, memoryIn(restarted(t, b), shopChat), "a restart loads nothing of it")
	reads.Store(false)
	b.payDebts()
	assert.False(t, owes(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "REPLY DELETED, ITS ROWS UNREAD"))
}

// Blind r4 BP2b, inverted: with a healthy database, the cap falls between
// the settle and the unread deletion's payment: the settle writes it aside,
// so a restart between the two ticks loads nothing of it.
func TestSettleDebt_ACapBetweenTheSettleAndItsUnreadDeletionKeepsItAside(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	reply, settles := owedLiveSettle(t, b, "REPLY DELETED, A CAP BETWEEN")
	reads := failRowsRead(t, b.db, "json_each")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 901))
	waitAllIdle(t, b)
	reads.Store(false)
	settles.Store(false)
	for c := range 63 { // 63 one-statement deletes in conversations paid before shopChat's
		b.owe(chatKey(int64(60000+c)), owedDelete, []uint{uint(900000 + c)}, owedWrite{})
	}
	assert.Equal(t, 64, b.payDebts())
	assert.True(t, albumRow(t, b, reply.ID).Aside, "written aside")
	assert.True(t, owes(b, shopChat), "its deletion waits for the next tick")
	assert.Equal(t, []string{"QUESTION"}, memoryIn(restarted(t, b), shopChat), "a restart between the ticks loads nothing of it")
	b.payDebts()
	assert.False(t, storedAnywhere(t, b, "REPLY DELETED, A CAP BETWEEN"))
}

// settleNow's part: an unread deletion of the reply owed after its filing
// decided it live (commitFiling) and before its first settle decides: that
// settle writes it aside.
func TestSettleDebt_AFirstSettleAfterAnUnreadDeletionWritesItAside(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	storeTgIn(t, b, shopChat, 31, "QUESTION")
	turn := filingTurn(t, b, shopChat)
	b.noteSent(turn, delivered{text: "REPLY DELETED BEFORE ITS SETTLE", ids: []int{901}})
	hook := func(*chatTurn) { b.oweUnread(shopChat, map[int]bool{901: true}, []int{901}, 901) } // its rows' read failed
	b.beforeSettle.Store(&hook)
	reads := failRowsRead(t, b.db, "json_each")
	reply, err := b.recordTurnReply(turn, shopChat, "REPLY DELETED BEFORE ITS SETTLE")
	b.beforeSettle.Store(nil)
	require.NoError(t, err)
	b.finishTurn(turn)
	assert.True(t, albumRow(t, b, reply.ID).Aside, "settled aside")
	assert.Equal(t, []string{"QUESTION"}, memoryIn(restarted(t, b), shopChat))
	reads.Store(false)
	b.payDebts()
	assert.False(t, storedAnywhere(t, b, "REPLY DELETED BEFORE ITS SETTLE"))
}

// oweUnread's part: the unread deletion is owed as the settle's retry
// writes the reply live (decided before): the settle owed is put aside, a
// record of its own the retry does not take off, and the same tick writes
// it aside, though the deletion's read still fails.
func TestSettleDebt_AnUnreadDeletionOwedAsARetryWritesPutsItBackAside(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	reply, settles := owedLiveSettle(t, b, "REPLY DELETED AS ITS RETRY WRITES")
	settles.Store(false)
	reads := failRowsRead(t, b.db, "json_each")
	var writes atomic.Int32
	name := "test:unread_as_retry_writes"
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if set, ok := tx.Statement.Dest.(map[string]any); ok {
			if _, settling := set["answers_telegram_id"]; settling && writes.Add(1) == 1 {
				b.oweUnread(shopChat, map[int]bool{901: true}, []int{901}, 901)
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
	b.payDebts()
	assert.Equal(t, int32(2), writes.Load(), "the retry, then the settle aside")
	assert.True(t, albumRow(t, b, reply.ID).Aside, "written aside in the same tick")
	assert.Equal(t, []string{"QUESTION"}, memoryIn(restarted(t, b), shopChat))
	reads.Store(false)
	b.payDebts()
	assert.False(t, storedAnywhere(t, b, "REPLY DELETED AS ITS RETRY WRITES"))
}

// A possibly delivered reply owed its settle, taken by an unread deletion
// of a message no row stands for (ruling R-f): the settle owed keeps what
// that decision reads (PossiblyDelivered, filedKey), and writes it aside.
func TestSettleDebt_APossiblyDeliveredReplyOwedItsSettleStaysAsideUnderAnUnreadDeletion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	storeTgIn(t, b, shopChat, 31, "QUESTION")
	turn := filingTurn(t, b, shopChat)
	b.noteSent(turn, delivered{text: "MAYBE REPLY OWED ITS SETTLE", maybe: true})
	settles := failSettles(t, b.db)
	reply, err := b.recordTurnReply(turn, shopChat, "MAYBE REPLY OWED ITS SETTLE")
	require.NoError(t, err)
	b.finishTurn(turn)
	reads := failRowsRead(t, b.db, "json_each")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 900))
	waitAllIdle(t, b)
	settles.Store(false)
	b.payDebts()
	assert.True(t, albumRow(t, b, reply.ID).Aside, "written aside")
	assert.Equal(t, []string{"QUESTION"}, memoryIn(restarted(t, b), shopChat))
	reads.Store(false)
	b.payDebts()
	assert.False(t, storedAnywhere(t, b, "MAYBE REPLY OWED ITS SETTLE"))
}
