package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Q2 (H-B2 r5, scoped SR4-2, blind r4 #4): an unread deletion's payment
// whose writes fail is a failed payment: it ends the tick, and every write
// that failed stays owed, an upload left with no cleanup record included
// (a delete for good of its row), while the deletion itself, its rows read
// and applied, is not paid twice.

// unreadRecords is how many unread deletions b's conversations owe.
func unreadRecords(b *Bot) int {
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	n := 0
	for _, debt := range b.owed {
		for key := range debt {
			if key.op == owedUnread {
				n++
			}
		}
	}
	return n
}

// Scoped SP8, inverted: 40 unread deletions, each of a photo with an
// upload, paid while reads work and every write fails (a full disk): the
// tick ends after the first payment, in a bounded number of statements,
// and what it could not write stays owed.
func TestDeletionDebt_AnUnreadPaymentWhoseWritesFailEndsTheTick(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	_ = captureInfo(t)
	_ = captureErrors(t)
	const n = 40
	rows := make(map[convKey]uint, n)
	for c := 0; c < n; c++ {
		k := convKey{businessConnectionID: "bc1", chatID: int64(30000 + c)}
		m := b.createMessage(k, k.chatID, "u", "user", fmt.Sprintf("UNREAD-PHOTO-%d", c), true)
		m.ImageFileIDs, m.TelegramMessageIDs, m.TelegramMessageID = []string{fmt.Sprintf("fu-%d", c)}, []int{19}, 19
		require.NoError(t, b.storeMessage(&m))
		rows[k] = m.ID
		b.owe(k, owedUnread, []uint{19}, owedWrite{gone: map[int]bool{19: true}})
	}
	var stmts, failing atomic.Int32
	fail := func(tx *gorm.DB) {
		stmts.Add(1)
		if tx.Statement.Table == "messages" || tx.Statement.Table == "file_cleanups" {
			failing.Add(1)
			_ = tx.AddError(errors.New("database or disk is full"))
		}
	}
	require.NoError(t, b.db.Callback().Create().Before("gorm:begin_transaction").Register("test:full_c", fail))
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:full_u", fail))
	require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register("test:full_d", fail))
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:count_q", func(*gorm.DB) { stmts.Add(1) }))
	full := true
	t.Cleanup(func() {
		if full {
			_ = b.db.Callback().Create().Remove("test:full_c")
			_ = b.db.Callback().Update().Remove("test:full_u")
			_ = b.db.Callback().Delete().Remove("test:full_d")
		}
		_ = b.db.Callback().Query().Remove("test:count_q")
	})
	assert.Zero(t, b.payDebts())
	t.Logf("one tick: %d statements, %d failing", stmts.Load(), failing.Load())
	assert.LessOrEqual(t, int(stmts.Load()), 7, "one payment's statements")
	assert.Equal(t, n-1, unreadRecords(b), "the first is applied, the rest wait")
	first := convKey{businessConnectionID: "bc1", chatID: 30000}
	assert.True(t, owedRecord(t, b, first, rows[first], owedDelete).hard, "its row's delete owed for good: its upload has no cleanup record")

	_ = b.db.Callback().Create().Remove("test:full_c")
	_ = b.db.Callback().Update().Remove("test:full_u")
	_ = b.db.Callback().Delete().Remove("test:full_d")
	full = false
	for range 4 {
		b.payDebts()
	}
	assert.Zero(t, owedTotal(b), "all paid once writes work")
	var cleanups []FileCleanup
	require.NoError(t, b.db.Find(&cleanups).Error)
	assert.Len(t, cleanups, n, "a cleanup record per upload, each once")
}

// Blind r4 #4 (BP5), inverted: an album deleted whole whose lookup failed,
// paid while its uploads' cleanup records cannot be stored: the payment
// fails, its row's delete stays owed for good, and once the records can be
// stored the next tick records them.
func TestDeletionDebt_AnUnreadPaymentLeavesNoUploadUnrecorded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	st := newAnthropicStub(t)
	b, _ := historyTestBot(t, st)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.getOrCreateChatMemory(shopChat)
	album := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ALBUM", true)
	album.ImageFileIDs, album.TelegramMessageIDs, album.TelegramMessageID = []string{"f10", "f11", "f12"}, []int{10, 11, 12}, 10
	require.NoError(t, b.storeMessage(&album))
	_, ok := b.joinConversation(album)
	require.True(t, ok)
	reads := failRowsRead(t, b.db, "json_each")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10, 11, 12))
	waitAllIdle(t, b)
	require.True(t, owes(b, shopChat))
	reads.Store(false)
	records := failCleanupWrites(t, b.db)
	assert.Zero(t, b.payDebts())
	assert.True(t, owes(b, shopChat), "its uploads stay owed")
	assert.True(t, owedRecord(t, b, shopChat, album.ID, owedDelete).hard)
	assert.Zero(t, unreadRecords(b), "the deletion itself was applied")
	records.Store(false)
	b.payDebts()
	assert.False(t, owes(b, shopChat))
	var cleanups []FileCleanup
	require.NoError(t, b.db.Find(&cleanups).Error)
	assert.Len(t, cleanups, 3, "each upload recorded for the cleanup job")
	assert.Empty(t, st.deletedFiles(), "no Files API call from the tick")
}

// failBlankings fails, while armed, every blanking of a row kept for its
// uploads (keepForFileCleanup's update).
func failBlankings(t *testing.T, db *gorm.DB) *atomic.Bool {
	t.Helper()
	arm := new(atomic.Bool)
	arm.Store(true)
	name := "test:fail_blankings"
	require.NoError(t, db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if set, ok := tx.Statement.Dest.(map[string]any); ok && arm.Load() {
			if _, blanking := set["sticker_png_file"]; blanking {
				_ = tx.AddError(errors.New("disk I/O error"))
			}
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Update().Remove(name) })
	return arm
}

// Each write of an unread payment failing on its own fails the payment: the
// tick pays nothing after it (another conversation's owed delete waits), and
// the next tick pays what it owed in its turn.
func TestDeletionDebt_AnyWriteOfAnUnreadPaymentFailingEndsTheTick(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, kind := range []string{"trim", "soft delete", "delete for good", "blanking"} {
		t.Run(kind, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t))
			_ = captureInfo(t)
			_ = captureErrors(t)
			b.getOrCreateChatMemory(shopChat)
			row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "DELETED", true)
			row.TelegramMessageID = 30
			gone := map[int]bool{30: true}
			switch kind {
			case "trim":
				row.ImageFileIDs, row.TelegramMessageIDs = []string{"f30", "f31"}, []int{30, 31}
			case "blanking":
				row.ImageFileIDs, row.TelegramMessageIDs = []string{"f30"}, []int{30}
			}
			require.NoError(t, b.storeMessage(&row))
			b.owe(shopChat, owedUnread, []uint{30}, owedWrite{gone: gone})
			other := convKey{businessConnectionID: "bc9", chatID: customer.ID}
			b.owe(other, owedDelete, []uint{row.ID + 1000}, owedWrite{})
			var arm *atomic.Bool
			switch kind {
			case "trim":
				arm = failTrims(t, b.db)
			case "soft delete":
				arm = failMessageDeletes(t, b.db, true, false)
			case "delete for good":
				arm = failMessageDeletes(t, b.db, false, true)
			case "blanking":
				arm = failBlankings(t, b.db)
			}
			assert.Zero(t, b.payDebts())
			assert.True(t, owes(b, other), "the tick ended at the failed payment")
			assert.Zero(t, unreadRecords(b), "the deletion itself was applied")
			if kind == "blanking" {
				assert.Contains(t, b.blankRetries().pending(), row.ID, "its blanking is tried again")
			}
			arm.Store(false)
			b.payDebts()
			b.payDebts()
			assert.Zero(t, owedTotal(b))
		})
	}
}

// diskFull fails every write of messages and file_cleanups, as a full disk
// would, until lift, and counts every statement from now on (stmts).
func diskFull(t *testing.T, b *Bot) (stmts *atomic.Int32, lift func()) {
	t.Helper()
	stmts = new(atomic.Int32)
	fail := func(tx *gorm.DB) {
		stmts.Add(1)
		if tx.Statement.Table == "messages" || tx.Statement.Table == "file_cleanups" {
			_ = tx.AddError(errors.New("database or disk is full"))
		}
	}
	require.NoError(t, b.db.Callback().Create().Before("gorm:begin_transaction").Register("test:disk_full_c", fail))
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:disk_full_u", fail))
	require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register("test:disk_full_d", fail))
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:disk_full_q", func(*gorm.DB) { stmts.Add(1) }))
	var once sync.Once
	lift = func() {
		once.Do(func() {
			_ = b.db.Callback().Create().Remove("test:disk_full_c")
			_ = b.db.Callback().Update().Remove("test:disk_full_u")
			_ = b.db.Callback().Delete().Remove("test:disk_full_d")
		})
	}
	t.Cleanup(func() {
		lift()
		_ = b.db.Callback().Query().Remove("test:disk_full_q")
	})
	return stmts, lift
}
