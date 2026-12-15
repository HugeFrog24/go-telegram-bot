package main

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// M3 (H-B2 r2, scoped F2, blind #2): a reply is written aside, with the
// answered marks of what it covers as its filing's first step read them,
// and goes live only in the second step, with the final marks, once no
// clear or deletion wants it gone or aside. No failure or crash between
// the two brings back a reply a clear wanted gone, and none gets a
// delivered reply's question answered twice.

// crashAt stops the process, a panic standing in for its death, at a
// point of a reply's filing (M3's table): right after its row's write
// ("after the write"), or as its second step's write starts ("at the
// settle"), its decision under the memory lock made.
func crashAt(t *testing.T, b *Bot, point string) {
	t.Helper()
	if point == "after the write" {
		hook := func(*chatTurn) { panic("the process dies after the reply's row is written") }
		b.afterFileWrite.Store(&hook)
		return
	}
	armed := new(atomic.Bool)
	hook := func(*chatTurn) { armed.Store(true) }
	b.afterFileWrite.Store(&hook)
	die := func(tx *gorm.DB) {
		if armed.Load() && tx.Statement.Table == "messages" {
			panic("the process dies as the reply's second step writes")
		}
	}
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:crash_update", die))
	require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register("test:crash_delete", die))
	t.Cleanup(func() {
		_ = b.db.Callback().Update().Remove("test:crash_update")
		_ = b.db.Callback().Delete().Remove("test:crash_delete")
	})
}

// restarted is a new bot on b's database, as after a restart: nothing of
// b's memory, its clears or its debts.
func restarted(t *testing.T, b *Bot) *Bot {
	t.Helper()
	again, err := NewBot(context.Background(), b.db, b.config, b.clock, &MockTelegramClient{})
	require.NoError(t, err)
	return again
}

// answeredAfterReload reports, for a bot just restarted, whether the user
// message with text counts as answered in conversation k: a reload's
// answered state, which the next turn goes by.
func answeredAfterReload(t *testing.T, b *Bot, k convKey, text string) bool {
	t.Helper()
	mem := b.getOrCreateChatMemory(k)
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	for _, m := range mem.Messages {
		if m.Text == text {
			return m.Seq <= mem.answeredThrough.Load()
		}
	}
	t.Fatalf("%q is not in the reloaded memory", text)
	return false
}

// Scoped P2 and blind #2, inverted: a whole clear lands between the
// filing's decision and its row's write, and the drop of the reply's row
// fails: the row is aside, so no reload brings it back, idle or after a
// restart; the conversation owes its delete, which the tidy tick writes.
func TestFileReply_AFailedDropOfAReplyAfterAClearNeverReloads(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	errs := captureErrors(t)
	storeUserText(t, b, 7101, "SECRET: my card number is 1234")
	turn := filingTurn(t, b, chatKey(7101))
	arm := failMessageDeletes(t, b.db, false, true)
	arm.Store(false)
	atFileWrite(b, func(*chatTurn) {
		_, _, err := b.clearChat(context.Background(), false, chatKey(7101), clearMark{})
		require.NoError(t, err)
		arm.Store(true) // the clear's delete went through; the reply's drop fails
	})
	_, err := b.recordTurnReply(turn, chatKey(7101), "REPLY: your card 1234 is noted")
	assert.ErrorIs(t, err, errStaleReply)
	b.beforeFileWrite.Store(nil)
	b.finishTurn(turn)
	var row Message
	require.NoError(t, b.db.Where("text = ?", "REPLY: your card 1234 is noted").Take(&row).Error)
	assert.True(t, row.Aside, "its row stays aside")
	assert.Contains(t, errs.String(), fmt.Sprintf("reply row %d ", row.ID), "the failure names the row")
	assert.True(t, owes(b, chatKey(7101)), "its delete is owed")

	assert.Positive(t, idleAll(b), "a row owed only its delete for good loads anyway: no pin")
	assert.Empty(t, memoryTexts(b, 7101), "an idle reload leaves it out")
	assert.Empty(t, memoryIn(restarted(t, b), chatKey(7101)), "so does a restart's")

	arm.Store(false)
	b.sweepState()
	assert.False(t, owes(b, chatKey(7101)))
	assert.False(t, storedAnywhere(t, b, "REPLY: your card 1234 is noted"), "deleted for good once the write goes through")
}

// The crash points of a filing (M3's table): the process dies at each, and
// a new bot opens the same database. No reply a clear wanted gone or aside
// is in its history, and every question a delivered reply answered counts
// as answered. Before the row's write, the reply is not filed and its
// question not answered: delivered but not filed, as at 27d736c.
func TestFileReply_ACrashAtAnyPointLeavesNoClearedReplyAndNoQuestionAnsweredTwice(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, point := range []string{"after the write", "at the settle"} {
		t.Run(point+", a whole clear between (scoped P2b)", func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureInfo(t)
			storeUserText(t, b, 7102, "SECRET QUESTION 2")
			turn := filingTurn(t, b, chatKey(7102))
			atFileWrite(b, func(*chatTurn) {
				_, _, err := b.clearChat(context.Background(), false, chatKey(7102), clearMark{})
				require.NoError(t, err)
			})
			crashAt(t, b, point)
			assert.Panics(t, func() { _, _ = b.recordTurnReply(turn, chatKey(7102), "REPLY 2") })
			assert.Empty(t, memoryIn(restarted(t, b), chatKey(7102)), "neither the question nor the reply")
		})
		t.Run(point, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureInfo(t)
			storeUserText(t, b, 7103, "QUESTION 3")
			turn := filingTurn(t, b, chatKey(7103))
			crashAt(t, b, point)
			assert.Panics(t, func() { _, _ = b.recordTurnReply(turn, chatKey(7103), "REPLY 3") })
			again := restarted(t, b)
			assert.Equal(t, []string{"QUESTION 3"}, memoryIn(again, chatKey(7103)), "the reply is not filed (delivered, not filed)")
			assert.True(t, answeredAfterReload(t, again, chatKey(7103), "QUESTION 3"), "its question is answered: never again")
		})
		t.Run(point+", a sender's clear between", func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureInfo(t)
			k := chatKey(groupChatID)
			alice := &models.User{ID: 8101, Username: "alice"}
			bob := &models.User{ID: 8102, Username: "bob"}
			storeTextIn(t, b, k, alice, "alice asks")
			storeTextIn(t, b, k, bob, "bob asks")
			turn := filingTurn(t, b, k)
			atFileWrite(b, func(*chatTurn) {
				_, _, err := b.clearUserMessages(context.Background(), false, userClear{userID: alice.ID, conv: &k})
				require.NoError(t, err)
			})
			crashAt(t, b, point)
			assert.Panics(t, func() { _, _ = b.recordTurnReply(turn, k, "REPLY-READ-ALICE") })
			again := restarted(t, b)
			assert.Equal(t, []string{"bob asks"}, memoryIn(again, k), "the reply a clear wanted aside is not back")
			assert.True(t, answeredAfterReload(t, again, k, "bob asks"), "bob's question is answered")
		})
	}
	t.Run("before the write", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		_ = captureInfo(t)
		storeUserText(t, b, 7105, "QUESTION 5")
		turn := filingTurn(t, b, chatKey(7105))
		atFileWrite(b, func(*chatTurn) { panic("the process dies before the reply's row is written") })
		assert.Panics(t, func() { _, _ = b.recordTurnReply(turn, chatKey(7105), "REPLY 5") })
		again := restarted(t, b)
		assert.Equal(t, []string{"QUESTION 5"}, memoryIn(again, chatKey(7105)))
		assert.False(t, answeredAfterReload(t, again, chatKey(7105), "QUESTION 5"), "delivered but not filed: answered again, as at 27d736c")
	})
	t.Run("after the second step's write", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		_ = captureInfo(t)
		storeUserText(t, b, 7104, "QUESTION 4")
		turn := filingTurn(t, b, chatKey(7104))
		_, err := b.recordTurnReply(turn, chatKey(7104), "REPLY 4")
		require.NoError(t, err)
		again := restarted(t, b) // nothing of the filing is left to write
		assert.Equal(t, []string{"QUESTION 4", "REPLY 4"}, memoryIn(again, chatKey(7104)))
		assert.True(t, answeredAfterReload(t, again, chatKey(7104), "QUESTION 4"))
		b.finishTurn(turn)
	})
}

// SR-L3a: a message the reply answers deleted between the filing's steps
// changes what it answers, and its row records the new one.
func TestFileReply_WhatTheReplyAnswersIsWrittenAsTheSecondStepFindsIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	storeTgIn(t, b, shopChat, 31, "first question")
	q2 := storeTgIn(t, b, shopChat, 32, "second question")
	turn := filingTurn(t, b, shopChat)
	defer b.finishTurn(turn)
	atFileWrite(b, func(*chatTurn) {
		b.deleteFromMemory(shopChat, map[int]bool{32: true}, []uint{q2.ID}) // the newest question leaves
	})
	reply, err := b.recordTurnReply(turn, shopChat, "REPLY TO BOTH")
	require.NoError(t, err)
	require.NotZero(t, reply.ID)
	var row Message
	require.NoError(t, b.db.Where("id = ?", reply.ID).Take(&row).Error)
	assert.Equal(t, 31, row.AnswersTelegramID, "it answers the first question now")
}

// A media message that waited for the chat joins between the filing's
// steps with its ticket's sequence, below what the reply covers: the second
// step's write marks it answered too, as the second step reads it.
func TestFileReply_TheSecondStepsWriteMarksWhatItFoundCovered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	k := chatKey(7106)
	mem := b.getOrCreateChatMemory(k)
	b.chatMemoriesMu.Lock()
	b.memorySeq++
	ticket := b.memorySeq // a photo's, taken before the question
	b.chatMemoriesMu.Unlock()
	storeUserText(t, b, 7106, "QUESTION 6")
	turn := filingTurn(t, b, k)
	defer b.finishTurn(turn)
	photo := b.createMessage(k, 555, "tester", "user", "PHOTO THAT WAITED", true)
	require.NoError(t, b.storeMessage(&photo))
	hook := func(*chatTurn) {
		b.chatMemoriesMu.Lock()
		defer b.chatMemoriesMu.Unlock()
		b.placeLocked(mem, photo, 0, ticket)
	}
	b.afterFileWrite.Store(&hook)
	_, err := b.recordTurnReply(turn, k, "REPLY 6")
	require.NoError(t, err)
	assert.NotNil(t, answeredOn(t, b, photo.ID), "marked answered by the second step's write")
}

// The second step's write fails: the reply stays aside in its row, and in
// memory, which stays loaded while the conversation owes the write; the
// tidy tick writes it, and the conversation reloads with the reply.
func TestFileReply_AFailedSecondStepIsOwedAndWrittenByTheTidyTick(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	storeUserText(t, b, 7107, "QUESTION 7")
	turn := filingTurn(t, b, chatKey(7107))
	arm := new(atomic.Bool)
	arm.Store(true)
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:fail_settle", func(tx *gorm.DB) {
		if set, ok := tx.Statement.Dest.(map[string]any); ok && arm.Load() {
			if _, settling := set["answers_telegram_id"]; settling {
				_ = tx.AddError(errors.New("disk I/O error"))
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:fail_settle") })
	reply, err := b.recordTurnReply(turn, chatKey(7107), "REPLY 7")
	require.NoError(t, err)
	b.finishTurn(turn)
	var row Message
	require.NoError(t, b.db.Where("id = ?", reply.ID).Take(&row).Error)
	assert.True(t, row.Aside, "its row stays aside")
	assert.Equal(t, []string{"QUESTION 7", "REPLY 7"}, memoryTexts(b, 7107))
	assert.True(t, owes(b, chatKey(7107)))
	idleAll(b)
	assert.True(t, loaded(b, chatKey(7107)), "owing the write: kept")

	arm.Store(false)
	b.sweepState()
	assert.False(t, owes(b, chatKey(7107)))
	idleAll(b)
	assert.False(t, loaded(b, chatKey(7107)))
	assert.Equal(t, []string{"QUESTION 7", "REPLY 7"}, memoryTexts(b, 7107), "live once written")
}

// P3 (H-B2 r4, blind r3 #3): a deletion of the reply owed between its aside
// row's write and its second step (no tombstone to catch it after): the
// second step files it nowhere in memory and keeps it aside; its question
// is answered all the same; the tick deletes it for good. Blind r3 BP8,
// inverted.
func TestFileReply_ADeletionOfTheReplyOwedAsItIsFiledKeepsItOut(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	q := storeTgIn(t, b, shopChat, 31, "QUESTION")
	turn := filingTurn(t, b, shopChat)
	b.noteSent(turn, delivered{text: "REPLY-OWED-AS-FILED", ids: []int{901}})
	hook := func(*chatTurn) {
		var row Message
		require.NoError(t, b.db.Unscoped().Where("text = ?", "REPLY-OWED-AS-FILED").Take(&row).Error)
		b.owe(shopChat, owedDelete, []uint{row.ID}, owedWrite{})
		b.owe(shopChat, owedPurge, []uint{row.ID}, owedWrite{})
	}
	b.afterFileWrite.Store(&hook)
	reply, err := b.recordTurnReply(turn, shopChat, "REPLY-OWED-AS-FILED")
	require.NoError(t, err)
	b.afterFileWrite.Store(nil)
	b.finishTurn(turn)
	assert.NotContains(t, memoryIn(b, shopChat), "REPLY-OWED-AS-FILED", "not filed into memory")
	assert.True(t, albumRow(t, b, reply.ID).Aside, "kept aside")
	assert.NotNil(t, answeredOn(t, b, q.ID), "its question answered all the same (I3)")
	b.payDebts()
	assert.False(t, owes(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "REPLY-OWED-AS-FILED"), "deleted for good")
	assert.NotContains(t, memoryIn(restarted(t, b), shopChat), "REPLY-OWED-AS-FILED")
}

// P3: the first settle decides as its retry does (settleNow): a deletion of
// the reply owed between the second step and its row's write keeps the row
// aside.
func TestFileReply_TheFirstSettleDecidesAsItsRetryDoes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	q := storeTgIn(t, b, shopChat, 31, "QUESTION")
	turn := filingTurn(t, b, shopChat)
	b.noteSent(turn, delivered{text: "REPLY-OWED-AT-SETTLE", ids: []int{902}})
	hook := func(*chatTurn) {
		var row Message
		require.NoError(t, b.db.Unscoped().Where("text = ?", "REPLY-OWED-AT-SETTLE").Take(&row).Error)
		b.owe(shopChat, owedDelete, []uint{row.ID}, owedWrite{})
	}
	b.beforeSettle.Store(&hook)
	reply, err := b.recordTurnReply(turn, shopChat, "REPLY-OWED-AT-SETTLE")
	require.NoError(t, err)
	b.beforeSettle.Store(nil)
	b.finishTurn(turn)
	assert.True(t, albumRow(t, b, reply.ID).Aside, "kept aside")
	assert.NotNil(t, answeredOn(t, b, q.ID), "its question answered all the same")
}
