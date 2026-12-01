package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// N2 (H-B2 r3, blind r2 #2): an owed settle's payment decides again, under
// the memory lock, from the state at payment time: a reply owed a delete or
// a purge since, or hidden by the conversation's clear state now, stays
// aside; the answered marks are written all the same. Whatever order the
// payments come in, the reply is out of every load after a restart.

// failSettles fails, while armed, every write of a reply's settling (the
// update of what it answers).
func failSettles(t *testing.T, db *gorm.DB) *atomic.Bool {
	t.Helper()
	arm := new(atomic.Bool)
	arm.Store(true)
	name := "test:fail_settles"
	require.NoError(t, db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if set, ok := tx.Statement.Dest.(map[string]any); ok && arm.Load() {
			if _, settling := set["answers_telegram_id"]; settling {
				_ = tx.AddError(errors.New("disk I/O error"))
			}
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Update().Remove(name) })
	return arm
}

// settleOwedReply files a reply in shopChat, sent as message 901, whose
// settle fails: it is owed, its row aside. The customer then deletes it
// while every delete fails: its delete and purge are owed too. It returns
// the reply, the question, and the arms of the settles' and the deletes'
// failures.
func settleOwedReply(t *testing.T, b *Bot) (reply, question Message, settles, deletes *atomic.Bool) {
	t.Helper()
	question = storeTgIn(t, b, shopChat, 31, "QUESTION")
	turn := filingTurn(t, b, shopChat)
	b.noteSent(turn, delivered{text: "REPLY-DELETED-BY-CUSTOMER", ids: []int{901}})
	settles = failSettles(t, b.db)
	reply, err := b.recordTurnReply(turn, shopChat, "REPLY-DELETED-BY-CUSTOMER")
	require.NoError(t, err)
	b.finishTurn(turn)
	require.True(t, albumRow(t, b, reply.ID).Aside, "settle failed: aside")
	deletes = failMessageDeletes(t, b.db, true, true)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 901))
	waitAllIdle(t, b)
	return reply, question, settles, deletes
}

// owedRecord is the write conversation k owes onto row id, op.
func owedRecord(t *testing.T, b *Bot, k convKey, id uint, op owedOp) *owedWrite {
	t.Helper()
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	w := b.owed[k][owedKey{id: id, op: op}]
	require.NotNil(t, w, "owed %v onto %d", op, id)
	return w
}

// Blind r2 probe 3, inverted, in both orders of payment: the settle's
// retry never makes the deleted reply live, the question it answered stays
// answered, and after a restart the reply loads nowhere.
func TestSettleDebt_AReplyOwedADeleteStaysAsideWhateverTheOrder(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, order := range []string{"settle first", "deletes first"} {
		for _, deletesFail := range []bool{true, false} {
			t.Run(order+map[bool]string{true: ", deletes still failing", false: ", deletes going through"}[deletesFail], func(t *testing.T) {
				b, _ := historyTestBot(t, nil)
				_ = captureInfo(t)
				_ = captureErrors(t)
				reply, question, settles, deletes := settleOwedReply(t, b)
				settles.Store(false)
				deletes.Store(deletesFail)
				settle := owedRecord(t, b, shopChat, reply.ID, owedSettle)
				del := owedRecord(t, b, shopChat, reply.ID, owedDelete)
				purge := owedRecord(t, b, shopChat, reply.ID, owedPurge)
				pay := func(op owedOp, w *owedWrite) { // as a tick pays it: the payment, then its settling
					u := debtUnit{pos: debtPos{k: shopChat, op: op, id: reply.ID}, w: w}
					if op != owedSettle {
						u = debtUnit{pos: u.pos, ids: []uint{reply.ID}, ws: []*owedWrite{w}}
					}
					if b.payUnit(context.Background(), u) {
						b.settleUnit(u)
					}
				}
				if order == "settle first" {
					pay(owedSettle, settle)
					pay(owedDelete, del)
					pay(owedPurge, purge)
				} else {
					pay(owedDelete, del)
					pay(owedPurge, purge)
					pay(owedSettle, settle)
				}
				row := albumRow(t, b, reply.ID)
				assert.True(t, row.ID == 0 || row.Aside || row.DeletedAt.Valid, "never live")
				assert.NotNil(t, answeredOn(t, b, question.ID), "the question it answered stays answered (I3)")
				deletes.Store(false)
				assert.NotContains(t, memoryIn(restarted(t, b), shopChat), "REPLY-DELETED-BY-CUSTOMER", "a restart loads it nowhere")
			})
		}
	}
}

// Blind r2 probe 4, inverted: a whole /clear whose delete fails after the
// reply's settle failed: the settle's retry leaves the reply aside, and a
// restart loads it nowhere.
func TestSettleDebt_AReplyAFailedClearHidesStaysAside(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	q := storeUserText(t, b, 7401, "Q-CLEARED")
	turn := filingTurn(t, b, chatKey(7401))
	settles := failSettles(t, b.db)
	reply, err := b.recordTurnReply(turn, chatKey(7401), "REPLY-CLEARED")
	require.NoError(t, err)
	b.finishTurn(turn)
	arm := failAllDeletes(t, b.db)
	arm.Store(true)
	_, _, err = b.clearChat(context.Background(), false, chatKey(7401), clearMark{})
	require.Error(t, err)
	settles.Store(false)
	b.payDebts()
	assert.False(t, owes(b, chatKey(7401)), "the settle is paid")
	assert.True(t, albumRow(t, b, reply.ID).Aside, "aside: the failed clear hides it")
	assert.NotNil(t, answeredOn(t, b, q.ID), "its question marked answered all the same")
	assert.Empty(t, memoryTexts(b, 7401))
	assert.NotContains(t, memoryIn(restarted(t, b), chatKey(7401)), "REPLY-CLEARED", "a restart loads it nowhere")
	arm.Store(false)
}

// The control: a settle owed for no other reason makes the reply live on
// its retry.
func TestSettleDebt_AReplyNothingWantsGoneGoesLiveOnTheRetry(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	storeUserText(t, b, 7402, "Q-PLAIN")
	turn := filingTurn(t, b, chatKey(7402))
	settles := failSettles(t, b.db)
	reply, err := b.recordTurnReply(turn, chatKey(7402), "REPLY-PLAIN")
	require.NoError(t, err)
	b.finishTurn(turn)
	settles.Store(false)
	b.payDebts()
	assert.False(t, albumRow(t, b, reply.ID).Aside, "live")
	assert.Equal(t, []string{"Q-PLAIN", "REPLY-PLAIN"}, memoryIn(restarted(t, b), chatKey(7402)))
}

// A reply kept aside by its settle's payment still marks what its second
// step found it answered: here a photo that waited for the chat and joined
// between the filing's steps, below what the reply covers.
func TestSettleDebt_AReplyKeptAsideStillMarksWhatItAnswered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	mem := b.getOrCreateChatMemory(shopChat)
	b.chatMemoriesMu.Lock()
	b.memorySeq++
	ticket := b.memorySeq
	b.chatMemoriesMu.Unlock()
	storeTgIn(t, b, shopChat, 31, "QUESTION")
	turn := filingTurn(t, b, shopChat)
	b.noteSent(turn, delivered{text: "REPLY", ids: []int{901}})
	photo := b.createMessage(shopChat, customer.ID, customer.Username, "user", "PHOTO THAT WAITED", true)
	require.NoError(t, b.storeMessage(&photo))
	hook := func(*chatTurn) {
		b.chatMemoriesMu.Lock()
		defer b.chatMemoriesMu.Unlock()
		b.placeLocked(mem, photo, 0, ticket)
	}
	b.afterFileWrite.Store(&hook)
	settles := failSettles(t, b.db)
	reply, err := b.recordTurnReply(turn, shopChat, "REPLY")
	require.NoError(t, err)
	b.afterFileWrite.Store(nil)
	b.finishTurn(turn)
	require.Nil(t, answeredOn(t, b, photo.ID), "the settle failed: not marked yet")
	deletes := failMessageDeletes(t, b.db, true, true)
	defer deletes.Store(false)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 901))
	waitAllIdle(t, b)
	settles.Store(false)
	b.payOwed(context.Background(), shopChat, owedKey{id: reply.ID, op: owedSettle}, owedRecord(t, b, shopChat, reply.ID, owedSettle))
	assert.True(t, albumRow(t, b, reply.ID).Aside, "kept aside: deleted")
	assert.NotNil(t, answeredOn(t, b, photo.ID), "what it answered is marked all the same")
}

// P2 (H-B2 r4, blind r3 #2, scoped SR3-1): a deletion of the reply owed
// while its settle's retry writes it live replaces the settle owed with an
// aside copy, which the same tick writes: after the tick the reply is
// aside, and a restart, before the delete is paid, loads it nowhere.
// Scoped RP1 and blind r3 BP2, inverted.
func TestSettleDebt_ADeletionOwedDuringTheRetrysWriteLeavesTheReplyAside(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	storeTgIn(t, b, shopChat, 31, "QUESTION")
	turn := filingTurn(t, b, shopChat)
	b.noteSent(turn, delivered{text: "REPLY-DELETED-IN-THE-WINDOW", ids: []int{901}})
	settles := failSettles(t, b.db)
	reply, err := b.recordTurnReply(turn, shopChat, "REPLY-DELETED-IN-THE-WINDOW")
	require.NoError(t, err)
	b.finishTurn(turn)
	settles.Store(false)
	var once sync.Once
	name := "test:owe_mid_settle"
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if set, ok := tx.Statement.Dest.(map[string]any); ok {
			if _, settling := set["answers_telegram_id"]; settling {
				once.Do(func() { // the deletion, its writes failing, lands after the decision
					b.deleteFromMemory(shopChat, map[int]bool{901: true}, []uint{reply.ID})
					b.owe(shopChat, owedDelete, []uint{reply.ID}, owedWrite{})
					b.owe(shopChat, owedPurge, []uint{reply.ID}, owedWrite{})
				})
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
	deletes := failMessageDeletes(t, b.db, true, true)
	b.payDebts()
	assert.True(t, albumRow(t, b, reply.ID).Aside, "aside after the tick")
	assert.True(t, owes(b, shopChat), "its delete still owed")
	assert.NotContains(t, memoryIn(b, shopChat), "REPLY-DELETED-IN-THE-WINDOW")
	deletes.Store(false)
	assert.NotContains(t, memoryIn(restarted(t, b), shopChat), "REPLY-DELETED-IN-THE-WINDOW", "a restart loads it nowhere")
}

// P8: an owed settle keeps of its reply only what its payment's decision
// reads (its ids, its conversation, what it answers), not its text.
func TestSettleDebt_AnOwedSettleKeepsNoTextOfItsReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	storeTgIn(t, b, shopChat, 31, "QUESTION")
	turn := filingTurn(t, b, shopChat)
	b.noteSent(turn, delivered{text: "REPLY-WITH-SECRET-TEXT", ids: []int{901}})
	failSettles(t, b.db)
	reply, err := b.recordTurnReply(turn, shopChat, "REPLY-WITH-SECRET-TEXT")
	require.NoError(t, err)
	b.finishTurn(turn)
	kept := owedRecord(t, b, shopChat, reply.ID, owedSettle).reply
	assert.Empty(t, kept.Text, "no text")
	assert.Equal(t, shopChat, kept.conv())
	assert.Equal(t, 31, kept.AnswersTelegramID)
	assert.Equal(t, []int{901}, kept.TelegramMessageIDs)
}
