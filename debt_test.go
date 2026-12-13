package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// M2 (H-B2 r2, blind #1): a Business deletion whose database writes fail
// leaves memory at once, and the conversation owes the writes (its debt):
// no load brings back what it took out, its memory is not unloaded while it
// owes them, and the tidy tick writes them again until they go through.

// failMessageDeletes fails, while armed, every soft delete (soft) and every
// permanent delete (hard) of messages, in a callback before its transaction.
func failMessageDeletes(t *testing.T, db *gorm.DB, soft, hard bool) *atomic.Bool {
	t.Helper()
	arm := new(atomic.Bool)
	arm.Store(true)
	name := "test:fail_message_deletes"
	require.NoError(t, db.Callback().Delete().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if arm.Load() && tx.Statement.Table == "messages" && (tx.Statement.Unscoped && hard || !tx.Statement.Unscoped && soft) {
			_ = tx.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Delete().Remove(name) })
	return arm
}

// failTrims fails, while armed, every write of an album row's photos and
// messages (trimAlbumRow's), in a callback before its transaction.
func failTrims(t *testing.T, db *gorm.DB) *atomic.Bool {
	t.Helper()
	arm := new(atomic.Bool)
	arm.Store(true)
	name := "test:fail_trims"
	require.NoError(t, db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if arm.Load() && tx.Statement.Table == "messages" && slices.Contains(tx.Statement.Selects, "TelegramMessageIDs") {
			_ = tx.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Update().Remove(name) })
	return arm
}

// owes reports whether conversation k owes any write.
func owes(b *Bot, k convKey) bool {
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	return len(b.owed[k]) > 0
}

// Blind #1, inverted: every delete of the deletion fails. The message is
// out of memory, which is then not unloaded, idle or over the cap; once the
// tidy tick's write goes through, the conversation unloads and reloads
// without it.
func TestDebt_AFailedBusinessDeletionNeverComesBack(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	storeTgIn(t, b, shopChat, 21, "CUSTOMER-SECRET: delete me")
	answerIn(t, b, shopChat, "BOT: noted")
	arm := failMessageDeletes(t, b.db, true, true)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
	waitAllIdle(t, b)
	assert.NotContains(t, memoryIn(b, shopChat), "CUSTOMER-SECRET: delete me")
	assert.True(t, owes(b, shopChat))

	idleAll(b)
	assert.True(t, loaded(b, shopChat), "owing a write: not unloaded idle")
	b.memoryCap, b.memoryLowWater = 1, 1
	b.getOrCreateChatMemory(chatKey(1)) // over the cap
	assert.True(t, loaded(b, shopChat), "nor over the cap")
	b.memoryCap, b.memoryLowWater = 0, 0
	b.sweepState() // the tidy tick, its write failing again
	assert.True(t, owes(b, shopChat), "owed until a write goes through")
	assert.NotContains(t, memoryIn(b, shopChat), "CUSTOMER-SECRET: delete me")

	arm.Store(false)
	b.sweepState()
	assert.False(t, owes(b, shopChat), "paid")
	assert.False(t, storedAnywhere(t, b, "CUSTOMER-SECRET: delete me"), "deleted for good")
	idleAll(b)
	assert.False(t, loaded(b, shopChat), "unloaded once paid")
	assert.Equal(t, []string{"BOT: noted"}, memoryIn(b, shopChat), "and reloaded without it")
}

// The same deletion of a conversation whose memory is not loaded: the next
// load leaves the message out.
func TestDebt_AFailedDeletionOfAnUnloadedConversationLoadsWithoutIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	storeTgIn(t, b, shopChat, 21, "CUSTOMER-SECRET: delete me")
	answerIn(t, b, shopChat, "BOT: noted")
	idleAll(b)
	require.False(t, loaded(b, shopChat))
	arm := failMessageDeletes(t, b.db, true, true)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
	waitAllIdle(t, b)
	assert.Equal(t, []string{"BOT: noted"}, memoryIn(b, shopChat), "loaded without it")
	arm.Store(false)
	b.sweepState()
	assert.False(t, owes(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "CUSTOMER-SECRET: delete me"))
}

// A deleted photo whose upload's delete fails and whose soft delete failed:
// the row is kept for its upload, blanked but live with its file id. It
// loads into no memory, and the tidy tick soft-deletes it.
func TestDebt_AKeptRowWhoseSoftDeleteFailedNeverLoads(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	stub.failDeletes = true
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.getOrCreateChatMemory(shopChat)
	photo := b.createMessage(shopChat, customer.ID, customer.Username, "user", "PHOTO-SECRET: my passport", true)
	photo.ImageFileIDs, photo.TelegramMessageIDs, photo.TelegramMessageID = []string{"f31"}, []int{31}, 31
	require.NoError(t, b.storeMessage(&photo))
	_, ok := b.joinConversation(photo)
	require.True(t, ok)
	answerIn(t, b, shopChat, "BOT: nice photo")
	idleAll(b)
	arm := failMessageDeletes(t, b.db, true, false)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 31))
	waitAllIdle(t, b)
	kept := albumRow(t, b, photo.ID)
	require.Equal(t, photo.ID, kept.ID)
	require.False(t, kept.DeletedAt.Valid, "live: its soft delete failed")
	require.Equal(t, []string{"f31"}, kept.ImageFileIDs, "kept for its upload")
	assert.Empty(t, memoryImages(b, shopChat), "its photo loads into no memory")

	arm.Store(false)
	b.sweepState()
	assert.False(t, owes(b, shopChat))
	assert.True(t, albumRow(t, b, photo.ID).DeletedAt.Valid, "soft-deleted, kept for its upload")
	idleAll(b)
	assert.Empty(t, memoryImages(b, shopChat))
}

// albumOwedIn is a bot whose Business conversation holds an answered album
// of photos 10 (captioned), 11 and 12, uploaded as f10, f11 and f12.
func albumOwedIn(t *testing.T) (*Bot, Message) {
	t.Helper()
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.getOrCreateChatMemory(shopChat)
	album := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ALBUM", true)
	album.ImageFileIDs, album.TelegramMessageIDs, album.TelegramMessageID = []string{"f10", "f11", "f12"}, []int{10, 11, 12}, 10
	require.NoError(t, b.storeMessage(&album))
	_, ok := b.joinConversation(album)
	require.True(t, ok)
	answerIn(t, b, shopChat, "BOT: three photos")
	return b, album
}

// Two deletions of one album whose trims fail, the first's tombstone gone
// by the second: the album owes both, and loads without either photo.
func TestDebt_TwoFailedTrimsOfOneAlbumOweBoth(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, album := albumOwedIn(t)
	arm := failTrims(t, b.db)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 11))
	advance(b, tombstoneTTL+time.Minute) // the tombstone of 11 expires
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 12))
	waitAllIdle(t, b)
	b.chatMemoriesMu.Lock()
	delete(b.chatMemories, shopChat) // as an unload would, the debt kept
	b.chatMemoriesMu.Unlock()
	assert.Equal(t, [][]string{{"f10"}}, memoryImages(b, shopChat), "neither deleted photo loads")
	arm.Store(false)
	b.sweepState()
	assert.Equal(t, []int{10}, albumRow(t, b, album.ID).TelegramMessageIDs, "both trimmed")
}

// An album whose trim fails twice: the photo deleted stays out of every
// load of its conversation, and the tidy tick trims the row, handing the
// photo's upload to the cleanup job.
func TestDebt_AnAlbumWhoseTrimFailsTwiceLoadsTrimmed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, album := albumOwedIn(t)
	arm := failTrims(t, b.db)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 11))
	waitAllIdle(t, b)
	require.Equal(t, []int{10, 11, 12}, albumRow(t, b, album.ID).TelegramMessageIDs, "both trims failed")
	assert.Equal(t, [][]string{{"f10", "f12"}}, memoryImages(b, shopChat))
	idleAll(b)
	assert.True(t, loaded(b, shopChat), "owing the trim: kept")
	dropUnowedMemory := func() { // as an unload would, the debt kept
		b.chatMemoriesMu.Lock()
		delete(b.chatMemories, shopChat)
		b.chatMemoriesMu.Unlock()
	}
	dropUnowedMemory()
	assert.Equal(t, [][]string{{"f10", "f12"}}, memoryImages(b, shopChat), "a load leaves the deleted photo out")

	// Another photo's deletion goes through: it pays no trim of the first.
	arm.Store(false)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 12))
	waitAllIdle(t, b)
	assert.True(t, owes(b, shopChat), "the first photo's trim is still owed")
	dropUnowedMemory()
	assert.Equal(t, [][]string{{"f10"}}, memoryImages(b, shopChat))

	b.sweepState()
	assert.False(t, owes(b, shopChat))
	row := albumRow(t, b, album.ID)
	assert.Equal(t, []int{10}, row.TelegramMessageIDs, "trimmed")
	assert.Equal(t, []string{"f10"}, row.ImageFileIDs)
	var cleanups []FileCleanup
	require.NoError(t, b.db.Where("file_id = ?", "f11").Find(&cleanups).Error)
	assert.Len(t, cleanups, 1, "the deleted photo's upload is the cleanup job's")
	idleAll(b)
	assert.False(t, loaded(b, shopChat))
	assert.Equal(t, [][]string{{"f10"}}, memoryImages(b, shopChat))
}

// A message sent before a /clear but handled after it, whose delete
// fails, is owed as a deletion's is.
func TestDebt_AClearedSiblingWhoseDeleteFailedIsOwed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	user := &models.User{ID: 8601, Username: "sibling"}
	b.handleUpdate(context.Background(), nil, privateCommand(user, 20, "/clear"))
	arm := failMessageDeletes(t, b.db, true, false)
	b.handleUpdate(context.Background(), nil, directText(19, user, "OLDER: sent before the clear"))
	waitAllIdle(t, b)
	assert.True(t, owes(b, chatKey(user.ID)))
	arm.Store(false)
	b.sweepState()
	assert.False(t, owes(b, chatKey(user.ID)))
	var row Message
	require.NoError(t, b.db.Unscoped().Where("text = ?", "OLDER: sent before the clear").Take(&row).Error)
	assert.True(t, row.DeletedAt.Valid, "deleted once the write went through")
}

// Each row's owed write is a record of its own, and a trim owed again with
// no messages of its own keeps those owed before.
func TestDebt_EachOwedWriteIsItsOwnRecord(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	b.owe(shopChat, owedDelete, []uint{1, 2}, owedWrite{})
	b.owe(shopChat, owedTrim, []uint{3}, owedWrite{gone: map[int]bool{11: true}})
	require.NotPanics(t, func() { b.owe(shopChat, owedTrim, []uint{3}, owedWrite{}) })
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	debt := b.owed[shopChat]
	assert.NotSame(t, debt[owedKey{id: 1, op: owedDelete}], debt[owedKey{id: 2, op: owedDelete}])
	assert.Equal(t, map[int]bool{11: true}, debt[owedKey{id: 3, op: owedTrim}].gone)
}

// N4 (blind r2 #4): an owed trim owes only the album's own messages. One
// deletion names a photo of an album and another message; the album's trim
// fails once, and the deletion's second pass trims it: the debt clears at
// once, and the conversation unloads at the idle sweep.
func TestDebt_AnOwedTrimOwesOnlyItsAlbumsMessages(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, album := albumOwedIn(t)
	other := storeTgIn(t, b, shopChat, 99, "ANOTHER MESSAGE")
	var failed atomic.Bool
	name := "test:fail_first_trim"
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == "messages" && slices.Contains(tx.Statement.Selects, "TelegramMessageIDs") && failed.CompareAndSwap(false, true) {
			_ = tx.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 11, 99))
	waitAllIdle(t, b)
	require.True(t, failed.Load(), "the first trim failed")
	assert.Equal(t, []int{10, 12}, albumRow(t, b, album.ID).TelegramMessageIDs, "the second pass trimmed it")
	assert.False(t, storedAnywhere(t, b, other.Text), "the other message went")
	assert.False(t, owes(b, shopChat), "nothing owed")
	idleAll(b)
	assert.False(t, loaded(b, shopChat), "unloaded at the idle sweep")
}

// N5 (scoped SR2-1): a message sent before a /clear_hard but handled after
// it, whose soft delete fails, owes its delete for good too: once the
// database takes deletes again, the tidy tick deletes it for good. Scoped
// SR2-P1, inverted, with its control.
func TestDebt_AHardSiblingWhoseDeleteFailedIsDeletedForGood(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "control: no failure", true: "its soft delete fails once"}[fail], func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			b, _ := historyTestBot(t, stub)
			_ = captureInfo(t)
			_ = captureErrors(t)
			b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
			user := &models.User{ID: 8611, Username: "hardsibling"}
			b.handleUpdate(context.Background(), nil, privateCommand(user, 20, "/clear_hard"))
			arm := failMessageDeletes(t, b.db, true, false)
			arm.Store(fail)
			b.handleUpdate(context.Background(), nil, directText(19, user, "HARD-SECRET: sent before the clear_hard"))
			waitAllIdle(t, b)
			assert.Equal(t, fail, owes(b, chatKey(user.ID)))
			arm.Store(false)
			b.sweepState()
			assert.False(t, owes(b, chatKey(user.ID)), "the debt is paid")
			assert.False(t, storedAnywhere(t, b, "HARD-SECRET: sent before the clear_hard"), "deleted for good, its text with it")
		})
	}
}

// N5: a /clear_hard sibling with an upload, whose soft delete fails: once
// paid, its upload is handed to the cleanup job (no Files API call from the
// tidy tick), and its row is kept for it, blanked, soft-deleted.
func TestDebt_AHardSiblingsUploadGoesToTheCleanupJob(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	k := chatKey(8612)
	photo := b.createMessage(k, 8612, "u", "user", "HARD-PHOTO-SECRET", true)
	photo.ImageFileIDs, photo.TelegramMessageIDs, photo.TelegramMessageID = []string{"f-hard"}, []int{19}, 19
	require.NoError(t, b.storeMessage(&photo))
	arm := failMessageDeletes(t, b.db, true, false)
	b.deleteSibling(photo, clearMark{msgID: 20, hard: true})
	require.True(t, owes(b, k))
	arm.Store(false)
	b.sweepState()
	assert.False(t, owes(b, k))
	assert.Empty(t, stub.deletedFiles(), "no Files API call from the tidy tick")
	row := albumRow(t, b, photo.ID)
	assert.True(t, row.DeletedAt.Valid, "soft-deleted")
	assert.Empty(t, row.Text, "blanked")
	var cleanups []FileCleanup
	require.NoError(t, b.db.Where("file_id = ? AND kept_row", "f-hard").Find(&cleanups).Error)
	assert.Len(t, cleanups, 1, "its upload is the cleanup job's, which then deletes the row")
}

// N5: a hard part whose read fails fails its batch: the delete stays owed,
// for good too, and the next tick deletes the row for good.
func TestDebt_AHardPartThatCannotReadItsRowsStaysOwed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	k := chatKey(8613)
	row := b.createMessage(k, 8613, "u", "user", "HARD-READ-SECRET", true)
	require.NoError(t, b.storeMessage(&row))
	b.owe(k, owedDelete, []uint{row.ID}, owedWrite{hard: true})
	reads := new(atomic.Bool)
	reads.Store(true)
	name := "test:fail_hard_read"
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		if reads.Load() && tx.Statement.Table == "messages" && tx.Statement.Unscoped {
			_ = tx.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove(name) })
	b.payDebts()
	assert.True(t, owes(b, k), "still owed")
	reads.Store(false)
	b.payDebts()
	assert.False(t, owes(b, k))
	assert.False(t, storedAnywhere(t, b, "HARD-READ-SECRET"), "deleted for good")
}

// N5: a delete owed for good stays so when the same row's delete is owed
// again, softly (a later deletion of it failing too).
func TestDebt_ADeleteOwedForGoodStaysSo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	b.owe(shopChat, owedDelete, []uint{5}, owedWrite{hard: true})
	b.owe(shopChat, owedDelete, []uint{5}, owedWrite{})
	assert.True(t, owedRecord(t, b, shopChat, 5, owedDelete).hard)
}

// failCleanupWrites fails, while armed, every write of a cleanup record.
func failCleanupWrites(t *testing.T, db *gorm.DB) *atomic.Bool {
	t.Helper()
	arm := new(atomic.Bool)
	arm.Store(true)
	name := "test:fail_cleanup_records"
	require.NoError(t, db.Callback().Create().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if arm.Load() && tx.Statement.Table == "file_cleanups" {
			_ = tx.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Create().Remove(name) })
	return arm
}

// P5 (H-B2 r4, blind r3 #5): a hard part whose uploads' cleanup records
// cannot be stored is not paid: the delete stays owed, for good, and the
// next tick, the records going through, records each upload once, and
// keeps the row for it until the cleanup job deletes it. Blind r3 BP5,
// inverted.
func TestDebt_AHardPartWhoseCleanupRecordFailsStaysOwed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	k := chatKey(8712)
	photo := b.createMessage(k, 8712, "u", "user", "HARD-PHOTO-LOST", true)
	photo.ImageFileIDs, photo.TelegramMessageIDs, photo.TelegramMessageID = []string{"f-lost"}, []int{19}, 19
	require.NoError(t, b.storeMessage(&photo))
	deletes := failMessageDeletes(t, b.db, true, false)
	b.deleteSibling(photo, clearMark{msgID: 20, hard: true})
	deletes.Store(false)
	records := failCleanupWrites(t, b.db)
	b.sweepState()
	assert.True(t, owes(b, k), "its upload unrecorded: still owed")
	assert.True(t, owedRecord(t, b, k, photo.ID, owedDelete).hard, "for good")
	records.Store(false)
	b.sweepState()
	b.sweepState()
	assert.False(t, owes(b, k), "paid once recorded")
	var cleanups []FileCleanup
	require.NoError(t, b.db.Where("file_id = ?", "f-lost").Find(&cleanups).Error)
	assert.Len(t, cleanups, 1, "one record, however many tries")
	row := albumRow(t, b, photo.ID)
	assert.Equal(t, photo.ID, row.ID, "kept for its upload, not deleted for good before it is recorded")
	assert.Empty(t, row.Text)
	assert.Empty(t, stub.deletedFiles(), "no Files API call")
}

// P5: a failing hard part ends the tick: with 64 rows owed for good whose
// cleanup records all fail, a tick makes one hard part only.
func TestDebt_AFailingHardPartEndsTheTick(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	_ = captureInfo(t)
	_ = captureErrors(t)
	for c := 0; c < 64; c++ {
		k := chatKey(int64(20000 + c))
		m := b.createMessage(k, k.chatID, "u", "user", fmt.Sprintf("HARD-%d", c), true)
		m.ImageFileIDs, m.TelegramMessageIDs, m.TelegramMessageID = []string{fmt.Sprintf("f-%d", c)}, []int{19}, 19
		require.NoError(t, b.storeMessage(&m))
		b.owe(k, owedDelete, []uint{m.ID}, owedWrite{hard: true})
	}
	failCleanupWrites(t, b.db)
	var softDeletes atomic.Int32
	name := "test:count_soft_deletes"
	require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == "messages" && !tx.Statement.Unscoped {
			softDeletes.Add(1)
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Delete().Remove(name) })
	assert.Zero(t, b.payDebts(), "nothing paid")
	assert.EqualValues(t, 1, softDeletes.Load(), "one hard part, then the tick ends")
}

// P5: a hard part whose blanking of a kept row fails, or whose purge of a
// row with no upload fails, is not paid either: the delete stays owed.
func TestDebt_AHardPartWhoseBlankingOrPurgeFailsStaysOwed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, step := range []string{"blanking", "purge"} {
		t.Run(step, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t))
			_ = captureInfo(t)
			_ = captureErrors(t)
			k := chatKey(8714)
			m := b.createMessage(k, 8714, "u", "user", "HARD-STEP-FAILS", true)
			if step == "blanking" {
				m.ImageFileIDs, m.TelegramMessageIDs, m.TelegramMessageID = []string{"f-step"}, []int{19}, 19
			}
			require.NoError(t, b.storeMessage(&m))
			b.owe(k, owedDelete, []uint{m.ID}, owedWrite{hard: true})
			name := "test:fail_hard_step"
			if step == "blanking" {
				require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
					if set, ok := tx.Statement.Dest.(map[string]any); ok && tx.Statement.Unscoped {
						if _, blank := set["sticker_png_file"]; blank {
							_ = tx.AddError(errors.New("disk I/O error"))
						}
					}
				}))
				t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
			} else {
				failMessageDeletes(t, b.db, false, true)
			}
			b.payDebts()
			assert.True(t, owedRecord(t, b, k, m.ID, owedDelete).hard, "its delete for good still owed")
		})
	}
}

// HC2-38: an album's trim of item 11 owed, then a strip of all three
// uploads, their messages with them: no deleted message is on the row any
// more, so the trim is paid with no write, and the row stays live with its
// caption. A deletion of the captioned item, 10, still cuts the caption
// (goneOf counts the row's own message): the row, left nothing, goes. A
// trim of items 11 and 12 owed, then a strip of 11's upload alone: 12 is
// still on the row, so the payment trims it, its upload with it (scoped E1
// L1: settling once any owed message is off the row would keep it).
func TestDebt_AnOwedTrimOfARowAStripEmptiedPaysWithNoWrite(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name  string
		gone  []int           // the messages deleted, their trim owed
		strip map[string]bool // the uploads the strip then takes
		left  int             // the uploads it leaves
	}{
		{"item 11", []int{11}, map[string]bool{"f10": true, "f11": true, "f12": true}, 0},
		{"item 10", []int{10}, map[string]bool{"f10": true, "f11": true, "f12": true}, 0},
		{"items 11 and 12, a strip of 11 alone", []int{11, 12}, map[string]bool{"f11": true}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, album := albumOwedIn(t)
			arm := failTrims(t, b.db)
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, c.gone...))
			waitAllIdle(t, b)
			require.True(t, owes(b, shopChat), "the trim is owed")
			arm.Store(false)
			left, err := b.stripUploads(album.ID, c.strip)
			require.NoError(t, err)
			require.Equal(t, c.left, left)

			b.payDebts()

			assert.False(t, owes(b, shopChat), "the trim is paid")
			row := albumRow(t, b, album.ID)
			if slices.Contains(c.gone, 10) {
				assert.True(t, row.ID == 0 || row.DeletedAt.Valid, "the caption goes with the deleted item, and the row with it")
				return
			}
			require.NotZero(t, row.ID)
			assert.False(t, row.DeletedAt.Valid, "the row stays live")
			assert.Equal(t, "ALBUM", row.Text, "its caption with it")
			assert.Equal(t, 10, row.TelegramMessageID)
			if c.left > 0 {
				assert.Equal(t, []int{10}, row.TelegramMessageIDs, "12, deleted, is trimmed")
				assert.Equal(t, []string{"f10"}, row.ImageFileIDs, "its upload with it")
			}
		})
	}
}

// HC2-35: an owed trim paid by the debt counts as one owed write paid,
// though its payment takes its record off itself (paidTrim).
func TestDebt_APaidOwedTrimCountsOne(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, album := albumOwedIn(t)
	arm := failTrims(t, b.db)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 11))
	waitAllIdle(t, b)
	require.True(t, owes(b, shopChat), "the trim is owed")
	arm.Store(false)
	info := captureInfo(t)

	assert.Equal(t, 1, b.payDebts(), "one owed write paid")

	assert.False(t, owes(b, shopChat))
	assert.Equal(t, []int{10, 12}, albumRow(t, b, album.ID).TelegramMessageIDs, "the trim is written")
	assert.Contains(t, info.String(), "[test_bot] 1 owed database write(s) went through")
}

// HC2-55: a row deleted for good that keeps an upload whose cleanup record
// could not be stored (three tries: undeleted.lost) is owed a delete for
// good by every path that deletes it so, as the debt's payment owes it
// (payUnread): the Business deletion's handler (applyDeletion) and its
// second pass over an album whose trim failed (reapplyTombstones), an owed
// trim's payment (payOwed), a /clear's sibling (deleteSibling), which
// shares its delete for good with a join a /clear_hard refused
// (deleteAsCleared, deleteCleared, HC2-59), and /clear_hard
// (hardDeleteScope, clear_pending_test.go). The next tick, the
// records going through, records the upload for the cleanup job. At
// 742b9e3 nothing was owed, and nothing retried it.

// photoRowIn stores, in conversation k, a photo row standing for Telegram
// messages items (the first its own) holding the uploads files.
func photoRowIn(t *testing.T, b *Bot, k convKey, text string, items []int, files ...string) Message {
	t.Helper()
	b.getOrCreateChatMemory(k)
	m := b.createMessage(k, customer.ID, customer.Username, "user", text, true)
	m.ImageFileIDs, m.TelegramMessageIDs, m.TelegramMessageID = files, items, items[0]
	require.NoError(t, b.storeMessage(&m))
	return m
}

// owesOnto reports whether conversation k owes op onto row id.
func owesOnto(b *Bot, k convKey, id uint, op owedOp) bool {
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	return b.owed[k][owedKey{id: id, op: op}] != nil
}

// assertLostThenRecorded asserts that conversation k owes row a delete for
// good, and that one tick, the records going through, pays it, recording
// each of files for the cleanup job once.
func assertLostThenRecorded(t *testing.T, b *Bot, k convKey, row uint, files ...string) {
	t.Helper()
	assert.True(t, owedRecord(t, b, k, row, owedDelete).hard, "its delete owed for good")
	b.payDebts()
	assert.False(t, owes(b, k), "paid")
	for _, fid := range files {
		var cleanups []FileCleanup
		require.NoError(t, b.db.Where("file_id = ?", fid).Find(&cleanups).Error)
		assert.Len(t, cleanups, 1, "%s recorded for the cleanup job", fid)
	}
}

func TestDebt_ABusinessDeletionOwesARowWhoseCleanupRecordWasLost(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	stub.failDeletes = true
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	row := photoRowIn(t, b, shopChat, "PHOTO 40", []int{40}, "f-40")
	failCleanupRecords(t, b, recordCleanupAttempts)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 40))
	waitAllIdle(t, b)
	assertLostThenRecorded(t, b, shopChat, row.ID, "f-40")
}

// Item 41's tombstone is laid and not applied yet (its deletion owed, say):
// 40's deletion trims the album, the trim fails, and the second pass
// (reapplyTombstones) applies both tombstones, taking the row whole.
func TestDebt_ATombstonesSecondPassOwesARowWhoseCleanupRecordWasLost(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	stub.failDeletes = true
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	album := photoRowIn(t, b, shopChat, "ALBUM", []int{40, 41}, "f-40", "f-41")
	b.buryMessages(shopChat, []int{41})
	failTrims(t, b.db)
	failCleanupRecords(t, b, recordCleanupAttempts)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 40))
	waitAllIdle(t, b)
	require.True(t, albumRow(t, b, album.ID).DeletedAt.Valid, "the second pass took the row whole")
	assertLostThenRecorded(t, b, shopChat, album.ID, "f-40", "f-41")
}

// A trim owed onto a row of one item: its payment takes the row whole.
func TestDebt_AnOwedTrimOwesARowWhoseCleanupRecordWasLost(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	_ = captureInfo(t)
	_ = captureErrors(t)
	row := photoRowIn(t, b, shopChat, "PHOTO 40", []int{40}, "f-40")
	b.owe(shopChat, owedTrim, []uint{row.ID}, owedWrite{gone: map[int]bool{40: true}})
	failCleanupRecords(t, b, recordCleanupAttempts)
	assert.Zero(t, b.payDebts(), "its upload unrecorded: the payment fails")
	assert.False(t, owesOnto(b, shopChat, row.ID, owedTrim), "the trim itself went through: it is not paid twice")
	assertLostThenRecorded(t, b, shopChat, row.ID, "f-40")
}

func TestDebt_ASiblingsDeleteForGoodOwesARowWhoseCleanupRecordWasLost(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	stub.failDeletes = true
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	k := chatKey(8713)
	photo := photoRowIn(t, b, k, "HARD-SIBLING", []int{19}, "f-sibling")
	failCleanupRecords(t, b, recordCleanupAttempts)
	b.deleteSibling(photo, clearMark{msgID: 20, hard: true})
	assertLostThenRecorded(t, b, k, photo.ID, "f-sibling")
}

// HC2-55 with HC2-53 (ruling Q7): an owed trim that takes its row whole,
// paid while reads work and every write fails (a full disk), is a failed
// payment: the tick ends after it, and its row's delete is owed for good.
// At 742b9e3 it reported success: the tick went on to the next payment,
// and the delete was owed only soft.
func TestDebt_AnOwedTrimWhoseWritesFailEndsTheTick(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	_ = captureInfo(t)
	_ = captureErrors(t)
	const n = 5
	rows := make(map[convKey]uint, n)
	for c := range n {
		k := convKey{businessConnectionID: "bc1", chatID: int64(31000 + c)}
		m := b.createMessage(k, k.chatID, "u", "user", fmt.Sprintf("TRIMMED-PHOTO-%d", c), true)
		m.ImageFileIDs, m.TelegramMessageIDs, m.TelegramMessageID = []string{fmt.Sprintf("ft-%d", c)}, []int{19}, 19
		require.NoError(t, b.storeMessage(&m))
		rows[k] = m.ID
		b.owe(k, owedTrim, []uint{m.ID}, owedWrite{gone: map[int]bool{19: true}})
	}
	stmts, lift := diskFull(t, b)
	assert.Zero(t, b.payDebts())
	t.Logf("one tick: %d statements", stmts.Load())
	first := convKey{businessConnectionID: "bc1", chatID: 31000}
	assert.True(t, owedRecord(t, b, first, rows[first], owedDelete).hard, "its row's delete owed for good: its upload has no cleanup record")
	trims := 0
	for k := range rows {
		if owesOnto(b, k, rows[k], owedTrim) {
			trims++
		}
	}
	assert.Equal(t, n-1, trims, "the tick ended after the first: the others wait")
	lift()
	for range 4 {
		b.payDebts()
	}
	assert.Zero(t, owedTotal(b), "all paid once writes work")
}

// Scoped F1b T1 (its P1): an owed trim that takes its row whole, whose soft
// delete fails while its cleanup records are stored, fails its payment too
// (ruling 3: not only a lost record fails it), and the tick ends after it,
// the next conversation's trim waiting. Its row's delete is owed soft only.
// A pin, green at c7dbda1: a trim failing only when a record is lost
// (sc_trim_fails_only_on_lost) fails it.
func TestDebt_AnOwedTrimWhoseSoftDeleteFailsEndsTheTick(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	_ = captureInfo(t)
	_ = captureErrors(t)
	first, next := convKey{businessConnectionID: "bc1", chatID: 34000}, convKey{businessConnectionID: "bc1", chatID: 34001}
	rows := make(map[convKey]uint, 2)
	for _, k := range []convKey{first, next} {
		row := photoRowIn(t, b, k, fmt.Sprintf("TRIMMED-%d", k.chatID), []int{19}, fmt.Sprintf("fp1-%d", k.chatID))
		b.owe(k, owedTrim, []uint{row.ID}, owedWrite{gone: map[int]bool{19: true}})
		rows[k] = row.ID
	}
	failMessageDeletes(t, b.db, true, false)
	assert.Zero(t, b.payDebts(), "its soft delete failed: the payment fails")
	assert.True(t, owesOnto(b, first, rows[first], owedDelete), "its soft delete owed")
	assert.False(t, owedRecord(t, b, first, rows[first], owedDelete).hard, "its records stored: owed soft only")
	assert.True(t, owesOnto(b, next, rows[next], owedTrim), "the tick ended after the first: the next waits")
}
