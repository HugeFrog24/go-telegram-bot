package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
// would, until lift, and counts every statement from now on (stmts), raw
// ones and row reads included.
func diskFull(t *testing.T, b *Bot) (stmts *atomic.Int32, lift func()) {
	t.Helper()
	return failingWrites(t, b, "messages", "file_cleanups")
}

// failingWrites fails every write of the tables named, until lift, and
// counts every statement from now on (stmts), raw ones and row reads
// included.
func failingWrites(t *testing.T, b *Bot, tables ...string) (stmts *atomic.Int32, lift func()) {
	t.Helper()
	stmts = new(atomic.Int32)
	fail := func(tx *gorm.DB) {
		stmts.Add(1)
		if slices.Contains(tables, tx.Statement.Table) {
			_ = tx.AddError(errors.New("database or disk is full"))
		}
	}
	count := func(*gorm.DB) { stmts.Add(1) }
	require.NoError(t, b.db.Callback().Create().Before("gorm:begin_transaction").Register("test:disk_full_c", fail))
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:disk_full_u", fail))
	require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register("test:disk_full_d", fail))
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:disk_full_q", count))
	require.NoError(t, b.db.Callback().Raw().Before("gorm:raw").Register("test:disk_full_r", count))
	require.NoError(t, b.db.Callback().Row().Before("gorm:row").Register("test:disk_full_w", count))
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
		_ = b.db.Callback().Raw().Remove("test:disk_full_r")
		_ = b.db.Callback().Row().Remove("test:disk_full_w")
	})
	return stmts, lift
}

// HC2-53 with HC2-32's count: the bounds the debt's comment states (the
// bounds of a tidy tick's debt payments, debt.go; README) for a payment
// that fails, with videos on, its reads working: V, each read of a
// deletion's videos 1 statement and 2 more when it finds some.

// videosOn turns b's video on, its store in a temp directory.
func videosOn(t *testing.T, b *Bot) {
	t.Helper()
	b.videoRoot = t.TempDir()
	cfg := VideoConfig{}.withDefaults()
	b.video = &cfg
	require.True(t, b.mayHoldVideos())
}

// videoOfRow saves a video in conversation k, from Telegram message tgID,
// linked to row.
func videoOfRow(t *testing.T, b *Bot, k convKey, tgID int, row uint) {
	t.Helper()
	v := saveTestVideo(t, b, k, tgID, 64)
	require.NoError(t, b.linkVideoToMessage(v.ID, row))
}

// unreadAtItsBound owes, in conversation k, an unread deletion of an album
// row's item 11 (its other, 10, kept: a trim that takes an upload out), a
// photo row's 20 (taken whole, its upload with it), a text row's 21 (taken
// whole, no upload: its purge) and 30, which no row stands for (the
// possibly delivered read); the videos of 11 and 20 found by their
// messages, and one of no message (0) linked to 21's row by the row alone
// (a video's message is its row's, or 0: linkVideoToMessage).
func unreadAtItsBound(t *testing.T, b *Bot, k convKey) {
	t.Helper()
	album := photoRowIn(t, b, k, "ALBUM", []int{10, 11}, fmt.Sprintf("fa10-%d", k.chatID), fmt.Sprintf("fa11-%d", k.chatID))
	photo := photoRowIn(t, b, k, "PHOTO 20", []int{20}, fmt.Sprintf("f20-%d", k.chatID))
	text := photoRowIn(t, b, k, "TEXT 21", []int{21})
	videoOfRow(t, b, k, 11, album.ID)
	videoOfRow(t, b, k, 20, photo.ID)
	videoOfRow(t, b, k, 0, text.ID)
	b.owe(k, owedUnread, []uint{0}, owedWrite{gone: map[int]bool{11: true, 20: true, 21: true, 30: true}})
}

// An unread deletion that trims an album row (A = 1) and takes whole a row
// holding an upload: at most 11 + A, and 6 more for V, as the disk fills
// or as only its cleanup records are refused (its last writes failing:
// the bound itself); the tick ends there, the next conversation's waits.
func TestDeletionDebt_AFailingUnreadPaymentWithVideosKeepsItsStatedBound(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const bound = 11 + 1 + 6 // 11 + A, A = 1; V: 2 to 6
	for _, fixture := range []struct {
		name   string
		tables []string
	}{
		{"a full disk", []string{"messages", "file_cleanups"}},
		{"its cleanup records refused", []string{"file_cleanups"}},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t))
			_ = captureInfo(t)
			_ = captureErrors(t)
			videosOn(t, b)
			first, next := convKey{businessConnectionID: "bc1", chatID: 32000}, convKey{businessConnectionID: "bc1", chatID: 32001}
			unreadAtItsBound(t, b, first)
			unreadAtItsBound(t, b, next)
			stmts, _ := failingWrites(t, b, fixture.tables...)
			assert.Zero(t, b.payDebts(), "the payment fails")
			t.Logf("one tick: %d statements", stmts.Load())
			assert.LessOrEqual(t, int(stmts.Load()), bound, "one payment's statements, at most its bound")
			assert.Equal(t, 1, unreadRecords(b), "the tick ended after the first: the next waits")
		})
	}
}

// An owed trim that leaves its row nothing (it takes the row whole, its
// upload with it), paid as the disk fills: at most 6, and 6 more for V; the
// tick ends there, the next trim waits.
func TestDebt_AFailingOwedTrimWithVideosKeepsItsStatedBound(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const bound = 6 + 6 // V: 2 to 6
	b, _ := historyTestBot(t, newAnthropicStub(t))
	_ = captureInfo(t)
	_ = captureErrors(t)
	videosOn(t, b)
	rows := make(map[convKey]uint)
	for c := range 2 {
		k := convKey{businessConnectionID: "bc1", chatID: int64(33000 + c)}
		row := photoRowIn(t, b, k, "TRIMMED", []int{19}, fmt.Sprintf("ft19-%d", c))
		videoOfRow(t, b, k, 19, row.ID)
		videoOfRow(t, b, k, 0, row.ID) // of no message: found by its row alone
		b.owe(k, owedTrim, []uint{row.ID}, owedWrite{gone: map[int]bool{19: true}})
		rows[k] = row.ID
	}
	stmts, _ := diskFull(t, b)
	assert.Zero(t, b.payDebts(), "the payment fails")
	t.Logf("one tick: %d statements", stmts.Load())
	assert.LessOrEqual(t, int(stmts.Load()), bound, "one payment's statements, at most its bound")
	first, next := convKey{businessConnectionID: "bc1", chatID: 33000}, convKey{businessConnectionID: "bc1", chatID: 33001}
	assert.True(t, owedRecord(t, b, first, rows[first], owedDelete).hard, "its row's delete owed for good")
	assert.True(t, owesOnto(b, next, rows[next], owedTrim), "the tick ended after the first: the next waits")
}
