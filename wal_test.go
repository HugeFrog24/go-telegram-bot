package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// E5 (scoped H-B1 r2 F3, blind r2 #3): secure_delete zeroes what is deleted
// in the database file, but its write-ahead log keeps the frames written
// while the text was live. Whatever deletes rows for good or blanks them
// marks the database erased; within a minute the maintenance loop truncates
// the log (PRAGMA wal_checkpoint(TRUNCATE)), and the database is closed at
// shutdown.

// fileBot is a bot of b's on a database file of its own, as production
// opens it, and its path.
func fileBot(t *testing.T, b *Bot) (*gorm.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bot.db")
	fdb, err := openDB(path)
	require.NoError(t, err)
	t.Cleanup(func() { s, _ := fdb.DB(); _ = s.Close() })
	require.NoError(t, fdb.AutoMigrate(schemaModels()...))
	require.NoError(t, createDefaultRoles(fdb))
	require.NoError(t, fdb.Create(&BotModel{Model: gorm.Model{ID: b.botID}, Identifier: "file", Name: "file"}).Error)
	b.db = fdb
	return fdb, path
}

// holding reports which of the database's files hold canary.
func holding(t *testing.T, path, canary string) map[string]bool {
	t.Helper()
	report := map[string]bool{}
	for _, f := range []string{path, path + "-wal"} {
		data, err := os.ReadFile(f)
		if err != nil && !os.IsNotExist(err) {
			require.NoError(t, err)
		}
		report[filepath.Base(f)] = bytes.Contains(data, []byte(canary))
	}
	return report
}

// Scoped r2 F3 (TestRV2_ShowsSweptTextLingersInTheWAL) inverted: a swept
// row's text leaves the log too once the maintenance loop's checkpoint has
// run, with only the routine (PASSIVE) checkpoint after it.
func TestWAL_SweptTextLeavesTheLog(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	fdb, path := fileBot(t, b)
	canary := "WAL-CANARY-" + strings.Repeat("y", 40)
	rowAged(t, b, shopChat, customer.ID, canary, 100*day, nil)
	swept, _ := b.sweepRetention(context.Background())
	require.Equal(t, 1, swept)

	b.checkpointErased() // the maintenance loop's step

	require.NoError(t, fdb.Exec("PRAGMA wal_checkpoint(PASSIVE)").Error)
	assert.Equal(t, map[string]bool{"bot.db": false, "bot.db-wal": false}, holding(t, path, canary))
}

// Blind r2 #3 (P2, TestProbeR2_WALKeepsDeletedText) inverted: a message
// deleted for good (a /clear_hard, a Business deletion) amid a
// conversation's traffic leaves neither the file nor its log once the
// maintenance loop's checkpoint has run, with later writes and routine
// (PASSIVE) checkpoints after it.
func TestWAL_DeletedTextLeavesTheLog(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	fdb, path := fileBot(t, b)
	for i := range 40 {
		m := b.createMessage(shopChat, customer.ID, "c", "user", fmt.Sprintf("filler %d %s", i, strings.Repeat("y", 300)), true)
		require.NoError(t, b.storeMessage(&m))
	}
	canary := "WAL-CANARY-" + strings.Repeat("z", 40)
	m := b.createMessage(shopChat, customer.ID, "c", "user", canary, true)
	require.NoError(t, b.storeMessage(&m))
	for i := range 40 {
		f := b.createMessage(shopChat, customer.ID, "c", "user", fmt.Sprintf("more %d %s", i, strings.Repeat("w", 300)), true)
		require.NoError(t, b.storeMessage(&f))
	}
	_, err := b.deleteForGood(context.Background(), []Message{m})
	require.NoError(t, err)
	require.NoError(t, fdb.Exec("PRAGMA wal_checkpoint(PASSIVE)").Error)

	b.checkpointErased()

	for i := range 3 {
		f := b.createMessage(shopChat, customer.ID, "c", "user", fmt.Sprintf("after %d", i), true)
		require.NoError(t, b.storeMessage(&f))
	}
	require.NoError(t, fdb.Exec("PRAGMA wal_checkpoint(PASSIVE)").Error)
	assert.Equal(t, map[string]bool{"bot.db": false, "bot.db-wal": false}, holding(t, path, canary))
}

// storeEditable stores text as customer's Telegram message 77 in their
// private chat, in its conversation's memory, as at intake.
func storeEditable(t *testing.T, b *Bot, text string) Message {
	t.Helper()
	b.getOrCreateChatMemory(chatKey(customer.ID))
	m := b.createMessage(chatKey(customer.ID), customer.ID, customer.Username, "user", text, true)
	m.TelegramMessageID = 77
	require.NoError(t, b.storeMessage(&m))
	joined, ok := b.joinConversation(m)
	require.True(t, ok)
	return joined
}

// editOf is customer's edit of their message 77 to text.
func editOf(text string) *models.Message {
	return &models.Message{ID: 77, From: customer, Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, Text: text}
}

// Each operation that deletes rows for good or blanks them marks the
// database erased: the sweep, the user prune, a deletion for good (a
// /clear_hard, a Business deletion), the blanking of a row kept for its
// uploads, the items of an album deleted in a Business chat, the cleanup
// job finishing one, a notice that never went out, an edit's text over the
// old, and every delete of upload journal entries (G3: scoped H-B1 r3 F4,
// blind r3 #5). Nothing else does.
func TestWAL_WhatErasesMarksTheDatabase(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, erase := range map[string]func(t *testing.T, b *Bot){
		"the sweep": func(t *testing.T, b *Bot) {
			rowAged(t, b, shopChat, customer.ID, "OLD", 100*day, nil)
			b.prunes = nil
			swept, _ := b.sweepRetention(context.Background())
			require.Equal(t, 1, swept)
		},
		"the user prune": func(t *testing.T, b *Bot) {
			userRecord(t, b, 7601, "user", false)
			b.pruneUsers()
			require.False(t, userStored(t, b, 7601))
		},
		"a deletion for good": func(t *testing.T, b *Bot) {
			m := rowAged(t, b, shopChat, customer.ID, "x", day, nil)
			_, err := b.deleteForGood(context.Background(), []Message{m})
			require.NoError(t, err)
		},
		"a row kept for its uploads": func(t *testing.T, b *Bot) {
			m := rowAged(t, b, shopChat, customer.ID, "x", day, nil, "f-x")
			b.keepForFileCleanup([]uint{m.ID})
		},
		"an album's items deleted": func(t *testing.T, b *Bot) {
			m := rowAged(t, b, shopChat, customer.ID, "two photos", day, nil, "f-1", "f-2")
			require.NoError(t, b.db.Model(&Message{}).Where("id = ?", m.ID).Update("telegram_message_ids", jsonColumn([]int{1, 2})).Error)
			m.TelegramMessageIDs = []int{1, 2}
			_, _, kept, err := b.trimAlbumRow(m, map[int]bool{1: true})
			require.NoError(t, err)
			require.True(t, kept)
		},
		"an arriving album item deleted": func(t *testing.T, b *Bot) {
			m := rowAged(t, b, shopChat, customer.ID, "caption", day, nil)
			b.blankDeletedArrival(m)
		},
		"the cleanup job": func(t *testing.T, b *Bot) {
			m := rowAged(t, b, shopChat, customer.ID, "", day, nil, "f-x")
			require.NoError(t, b.db.Delete(&Message{}, m.ID).Error)
			require.NoError(t, b.queueFileCleanups([]FileCleanup{{FileID: "f-x", MessageID: m.ID, KeptRow: true}}))
			done, _ := b.runFileCleanup(context.Background())
			require.Equal(t, 1, done)
		},
		"a notice that never went out": func(t *testing.T, b *Bot) {
			notice := b.createMessage(shopChat, 0, "", "assistant", "Sorry, I had trouble saving your message.", false)
			require.NoError(t, b.storeMessage(&notice))
			b.dropNotice(notice)
		},
		"an edit": func(t *testing.T, b *Bot) {
			storeEditable(t, b, "the text as sent")
			b.handleEditedMessage(context.Background(), editOf("the text as edited"))
			assert.Equal(t, "the text as edited", storedRow(t, b, customer.ID, "the text as edited").Text)
		},
		"a journal entry closed": func(t *testing.T, b *Bot) {
			entry, err := b.openJournal(upload(b, customer.ID, 1))
			require.NoError(t, err)
			b.uploadLanded("file_closed", entry)
			b.walErased().Store(false)
			b.closeJournal([]string{"file_closed"})
			require.Empty(t, journalNames(t, b))
		},
		"journal entries past their life dropped": func(t *testing.T, b *Bot) {
			journaled(t, b, uploadJournalLife+day, upload(b, customer.ID, 2))
			b.dropStaleJournal()
			require.Empty(t, journalNames(t, b))
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t))
			liftFilesPace(b)
			b.walErased().Store(false)
			erase(t, b)
			assert.True(t, b.walErased().Load())
		})
	}
	t.Run("a message stored", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		b.walErased().Store(false)
		rowAged(t, b, shopChat, customer.ID, "x", day, nil)
		b.sweepRetention(context.Background())
		assert.False(t, b.walErased().Load())
	})
}

// The maintenance loop truncates the log within a cleanup tick of its
// being marked; while the checkpoint cannot finish (another connection
// reads), it stays marked, for the next tick.
func TestWAL_TheMaintenanceLoopTruncatesTheLog(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("busy, then done", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		_ = captureErrors(t)
		fdb, path := fileBot(t, b)
		rowAged(t, b, shopChat, customer.ID, "x", day, nil)
		reader, err := openDB(path) // another connection, in a read
		require.NoError(t, err)
		t.Cleanup(func() { s, _ := reader.DB(); _ = s.Close() })
		tx := reader.Begin()
		var n int64
		require.NoError(t, tx.Model(&Message{}).Count(&n).Error)
		rowAged(t, b, shopChat, customer.ID, "y", day, nil) // a frame the reader's snapshot does not cover
		b.markErased()

		b.checkpointErased()
		assert.True(t, b.walErased().Load(), "busy: still marked")
		require.NoError(t, tx.Rollback().Error)
		b.checkpointErased()
		assert.False(t, b.walErased().Load())
		fi, err := os.Stat(path + "-wal")
		require.NoError(t, err)
		assert.Zero(t, fi.Size(), "the log is truncated")
		_ = fdb
	})
	t.Run("within a tick", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		_, path := fileBot(t, b)
		b.jobs = jobSchedule{cleanup: 20 * time.Millisecond, hourly: time.Hour, catchUp: time.Hour, reconcile: time.Hour, tidy: 20 * time.Millisecond}
		rowAged(t, b, shopChat, customer.ID, "x", day, nil)
		b.markErased()
		b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(func() { cancel(); b.maintaining.Wait() })

		b.Start(ctx)

		require.Eventually(t, func() bool {
			fi, err := os.Stat(path + "-wal")
			return !b.walErased().Load() && err == nil && fi.Size() == 0
		}, 5*time.Second, 5*time.Millisecond, "the log is truncated")
		assert.Equal(t, time.Minute, cleanupInterval, "a minute at most in production")
	})
}

// The log is kept to journalSizeLimit on every connection, and the
// database closed at shutdown leaves no log behind.
func TestWAL_TheLogIsBoundedAndClosedAtShutdown(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	path := filepath.Join(t.TempDir(), "bot.db")
	db, err := openDB(path)
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(schemaModels()...))
	var limit int64
	require.NoError(t, db.Raw("PRAGMA journal_size_limit").Scan(&limit).Error)
	assert.EqualValues(t, journalSizeLimit, limit)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetConnMaxLifetime(time.Nanosecond) // every query on a new connection
	time.Sleep(time.Millisecond)
	require.NoError(t, db.Raw("PRAGMA journal_size_limit").Scan(&limit).Error)
	assert.EqualValues(t, journalSizeLimit, limit, "a connection made later too")
	sqlDB.SetConnMaxLifetime(0) // one connection again, as production keeps it
	require.NoError(t, db.Create(&BotModel{Identifier: "x", Name: "x"}).Error)
	_, err = os.Stat(path + "-wal")
	require.NoError(t, err, "the open database has its log")

	closeDB(db)

	_, err = os.Stat(path + "-wal")
	assert.True(t, os.IsNotExist(err), "no log is left: %v", err)
}

// crashCopy is a copy of the database at path and its log, as a process
// killed now leaves them, as data/bot.db in a directory of its own.
func crashCopy(t *testing.T, path string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "data"), 0o750))
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(path + suffix)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "data", "bot.db")+suffix, data, 0o600))
	}
	return dir
}

// G3 (blind H-B1 r3 #4, P7 TestProbeR3_ErasedTextSurvivesAnUncleanExit-
// InTheLog, inverted): the erased mark lives in memory only, so a process
// that ends uncleanly within the minute after an erasure leaves the text in
// its log; the next process truncates the log as it opens the database,
// before any bot starts. While another connection reads it then, the
// database is marked erased, and the first maintenance tick truncates it.
func TestWAL_AnUncleanExitLeavesNoErasedTextInTheLog(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	erasedThenKilled := func(t *testing.T) (dir, canary string) {
		b, _ := historyTestBot(t, newAnthropicStub(t))
		_ = captureInfo(t)
		_ = captureErrors(t)
		_, path := fileBot(t, b)
		canary = "WAL-UNCLEAN-CANARY-" + strings.Repeat("q", 40)
		m := b.createMessage(shopChat, customer.ID, "c", "user", canary, true)
		require.NoError(t, b.storeMessage(&m))
		_, err := b.deleteForGood(context.Background(), []Message{m})
		require.NoError(t, err)
		dir = crashCopy(t, path) // the process dies now, before its next tick
		require.True(t, holding(t, filepath.Join(dir, "data", "bot.db"), canary)["bot.db-wal"], "the dead process's log holds the deleted text")
		return dir, canary
	}
	clean := map[string]bool{"bot.db": false, "bot.db-wal": false}
	t.Run("the next start truncates it", func(t *testing.T) {
		dir, canary := erasedThenKilled(t)
		t.Chdir(dir)

		db, err := initDB() // the next process starts on those files
		require.NoError(t, err)
		t.Cleanup(func() { closeDB(db) })

		assert.Equal(t, clean, holding(t, filepath.Join(dir, "data", "bot.db"), canary))
		assert.False(t, (&Bot{db: db}).walErased().Load())
	})
	t.Run("busy at start, the first tick does", func(t *testing.T) {
		dir, canary := erasedThenKilled(t)
		crashed := filepath.Join(dir, "data", "bot.db")
		reader, err := openDB(crashed) // another process, in a read
		require.NoError(t, err)
		t.Cleanup(func() { s, _ := reader.DB(); _ = s.Close() })
		tx := reader.Begin()
		var n int64
		require.NoError(t, tx.Model(&Message{}).Count(&n).Error)
		t.Chdir(dir)

		db, err := initDB()
		require.NoError(t, err)
		t.Cleanup(func() { closeDB(db) })
		next := &Bot{db: db, config: BotConfig{ID: "next"}}
		require.True(t, next.walErased().Load(), "busy: marked, for the first tick")
		require.NoError(t, tx.Rollback().Error)
		next.checkpointErased()

		assert.Equal(t, clean, holding(t, crashed, canary))
	})
}

// G3 (scoped H-B1 r3 F4, blind r3 #5): an edit's text over the old marks the
// database erased, and the next tick takes the old text out of the log.
func TestWAL_AnEditsOldTextLeavesTheLog(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	fdb, path := fileBot(t, b)
	canary := "WAL-EDIT-CANARY-" + strings.Repeat("e", 40)
	storeEditable(t, b, canary)
	require.True(t, holding(t, path, canary)["bot.db-wal"])
	b.walErased().Store(false)

	b.handleEditedMessage(context.Background(), editOf("the corrected text"))
	b.checkpointErased() // the next tick

	require.NoError(t, fdb.Exec("PRAGMA wal_checkpoint(PASSIVE)").Error)
	assert.Equal(t, map[string]bool{"bot.db": false, "bot.db-wal": false}, holding(t, path, canary))
}

// G3: at shutdown the log is truncated before the database closes, so even
// while another process keeps the database open (and the close removes no
// log) it holds nothing.
func TestWAL_ShutdownTruncatesTheLogBeforeClosing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	path := filepath.Join(t.TempDir(), "bot.db")
	db, err := openDB(path)
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(schemaModels()...))
	other, err := openDB(path) // another process's connection, open, reading nothing now
	require.NoError(t, err)
	t.Cleanup(func() { s, _ := other.DB(); _ = s.Close() })
	var n int64
	require.NoError(t, other.Model(&BotModel{}).Count(&n).Error)
	require.NoError(t, db.Create(&BotModel{Identifier: "x", Name: "x"}).Error)
	fi, err := os.Stat(path + "-wal")
	require.NoError(t, err)
	require.Positive(t, fi.Size())

	closeDB(db)

	fi, err = os.Stat(path + "-wal")
	require.NoError(t, err, "the other connection keeps the log")
	assert.Zero(t, fi.Size(), "truncated before the close")
}

// J6 (scoped H-B1 r4 F4, TestRV4_ShowsAnErasureLeftInTheLogByAClosed-
// ProcessStaysThere, inverted): the erased mark is a process's own, but
// each minute's tick truncates the log whenever it holds anything. A
// process that erases and shuts down while another reads leaves the text
// in the log (busy at its close); the other process, which erased nothing,
// takes it out at its next tick.
func TestWAL_AnErasureLeftInTheLogByAClosedProcessLeavesAtTheOthersTick(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	_ = captureInfo(t)
	_ = captureErrors(t)
	fdb, path := fileBot(t, b)
	other, err := openDB(path) // another process on the same database
	require.NoError(t, err)
	t.Cleanup(func() { s, _ := other.DB(); _ = s.Close() })
	canary := "WAL-MULTI-CANARY-" + strings.Repeat("m", 40)
	m := b.createMessage(shopChat, customer.ID, "c", "user", canary, true)
	require.NoError(t, b.storeMessage(&m))
	_, err = b.deleteForGood(context.Background(), []Message{m})
	require.NoError(t, err)
	tx := other.Begin() // the other process reads as this one shuts down
	var n int64
	require.NoError(t, tx.Model(&Message{}).Count(&n).Error)
	closeDB(fdb)
	require.NoError(t, tx.Rollback().Error)
	require.True(t, holding(t, path, canary)["bot.db-wal"], "the close could not truncate the log")
	ob := &Bot{db: other, config: BotConfig{ID: "other"}}
	require.False(t, ob.walErased().Load(), "the other process erased nothing")

	ob.checkpointErased() // the other process's tick

	require.NoError(t, other.Create(&BotModel{Identifier: "after", Name: "after"}).Error)
	require.NoError(t, other.Exec("PRAGMA wal_checkpoint(PASSIVE)").Error)
	assert.False(t, holding(t, path, canary)["bot.db-wal"], "the erased text is out of the log")
}

// J6 (scoped H-B1 r4 F7): an erasing path with no mark, as a user's
// username change (its record's Save), leaves its old value in the log
// only until the next tick. The "hello" that changes it runs a turn, which
// the stub answers with a short text (I-10: a stub with no stream fails its
// test on a request).
func TestWAL_AUsernameChangesOldValueLeavesTheLogAtTheTick(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t, answer("Hi.")))
	_ = captureInfo(t)
	_ = captureErrors(t)
	fdb, path := fileBot(t, b)
	canary := "old_name_canary_" + strings.Repeat("u", 20)
	const id = 8077
	_, err := b.getOrCreateUser(id, canary, false)
	require.NoError(t, err)
	b.walErased().Store(false)

	b.handleUpdate(context.Background(), nil, textUpdate(id, 1, &models.User{ID: id, Username: "new_name"}, "hello"))
	waitIdle(t, b, id)
	var stored User
	require.NoError(t, b.db.Where("telegram_id = ? AND bot_id = ?", id, b.botID).First(&stored).Error)
	require.Equal(t, "new_name", stored.Username)
	require.True(t, holding(t, path, canary)["bot.db-wal"], "the old name is in the log")
	b.checkpointErased() // the next tick

	require.NoError(t, fdb.Exec("PRAGMA wal_checkpoint(PASSIVE)").Error)
	assert.False(t, holding(t, path, canary)["bot.db-wal"], "the old name is out of the log")
}

// J6: the tick truncates the log only while it holds anything: an empty
// log, as a truncation leaves it, costs the tick no checkpoint; a write
// after it does.
func TestWAL_TheTickTruncatesOnlyALogThatHoldsSomething(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	fdb, path := fileBot(t, b)
	var checkpoints int
	require.NoError(t, fdb.Callback().Row().Before("gorm:row").Register("test:count_checkpoints", func(db *gorm.DB) {
		if strings.Contains(db.Statement.SQL.String(), "wal_checkpoint") {
			checkpoints++
		}
	}))
	rowAged(t, b, shopChat, customer.ID, "x", day, nil)
	b.walErased().Store(false)

	b.checkpointErased()
	require.Equal(t, 1, checkpoints, "the log held the write")
	fi, err := os.Stat(path + "-wal")
	require.NoError(t, err)
	require.Zero(t, fi.Size())

	b.checkpointErased()
	assert.Equal(t, 1, checkpoints, "an empty log: no checkpoint")

	rowAged(t, b, shopChat, customer.ID, "y", day, nil)
	b.checkpointErased()
	assert.Equal(t, 2, checkpoints, "a write since: truncated again")
}

// countCheckpoints counts the truncating checkpoints run on db from now on.
func countCheckpoints(t *testing.T, db *gorm.DB) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:count_truncations", func(db *gorm.DB) {
		if strings.Contains(db.Statement.SQL.String(), "wal_checkpoint(TRUNCATE)") {
			n.Add(1)
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Row().Remove("test:count_truncations") })
	return &n
}

// readerElsewhere is another connection to the database at path, as
// another process (a backup tool, a sqlite3 shell) keeps one, in a read
// open on what the log held then, which the returned func ends; a write of
// b's after it gives the log frames past its snapshot.
func readerElsewhere(t *testing.T, b *Bot, path string) (end func()) {
	t.Helper()
	other, err := openDB(path)
	require.NoError(t, err)
	t.Cleanup(func() { s, _ := other.DB(); _ = s.Close() })
	tx := other.Begin()
	var n int64
	require.NoError(t, tx.Model(&Message{}).Count(&n).Error)
	rowAged(t, b, shopChat, customer.ID, "a write past the reader's snapshot", day, nil)
	return func() { require.NoError(t, tx.Rollback().Error) }
}

// K3 (blind H-B1 r5 #3, TestProbeR5_TheTickWithAReaderElsewhere, inverted;
// scoped r5 F4): the minute ticks of all the bots sharing a database try
// its truncation once a tick between them, so ten bots, while another
// process reads, hold the one connection one checkpointWait a minute, not
// ten; and once an unmarked try came back busy (logged, once), the
// unmarked tries pause ten ticks, then try again.
func TestWAL_TheTicksOfTenBotsTryATruncationOnceATickAndBackOff(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	logs := captureInfo(t)
	_ = captureErrors(t)
	fdb, path := fileBot(t, b)
	end := readerElsewhere(t, b, path)
	defer end()
	b.walErased().Store(false)
	tries := countCheckpoints(t, fdb)
	const tick = 200 * time.Millisecond
	bots := make([]*Bot, 10)
	for i := range bots {
		bots[i] = &Bot{db: fdb, config: BotConfig{ID: fmt.Sprintf("bot%d", i)}, jobs: jobSchedule{tidy: tick}}
	}
	ticks := func() time.Duration { // every bot's tick, at once
		start := time.Now()
		var wg sync.WaitGroup
		for _, bi := range bots {
			wg.Go(bi.checkpointErased)
		}
		wg.Wait()
		return time.Since(start)
	}
	busyLogged := func() int { return strings.Count(logs.String(), "could not be truncated") }

	first := time.Now()
	took := ticks()
	assert.EqualValues(t, 1, tries.Load(), "one try for ten bots")
	assert.Less(t, took, 2*checkpointWait, "the connection held one wait, not ten")
	assert.Equal(t, 1, busyLogged(), "the busy try logged, once")
	for range 3 { // the next ticks, within the back-off
		time.Sleep(tick)
		ticks()
	}
	require.Less(t, time.Since(first), unmarkedPauseTicks*tick, "still within the back-off")
	assert.EqualValues(t, 1, tries.Load(), "the unmarked tries pause")
	assert.Equal(t, 1, busyLogged())

	time.Sleep(time.Until(first.Add(unmarkedPauseTicks*tick + tick)))
	ticks()
	assert.EqualValues(t, 2, tries.Load(), "past the back-off: tried again, once")
	assert.Equal(t, 2, busyLogged(), "busy again: a new back-off, logged once")
}

// K3: an erasure marked meanwhile is tried every tick through the back-off
// of the unmarked tries, once a tick for all the bots, and so truncated
// within a tick of the reader's end.
func TestWAL_AMarkedErasureIsTruncatedWithinATickOfTheReadersEndThroughTheBackOff(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	_ = captureInfo(t)
	_ = captureErrors(t)
	fdb, path := fileBot(t, b)
	end := readerElsewhere(t, b, path)
	b.walErased().Store(false)
	tries := countCheckpoints(t, fdb)
	const tick = 200 * time.Millisecond
	owner := &Bot{db: fdb, config: BotConfig{ID: "owner"}, jobs: jobSchedule{tidy: tick}}
	other := &Bot{db: fdb, config: BotConfig{ID: "other"}, jobs: jobSchedule{tidy: tick}}
	first := time.Now()
	owner.checkpointErased() // unmarked, busy: the back-off starts
	require.EqualValues(t, 1, tries.Load())

	canary := "WAL-BACKOFF-CANARY-" + strings.Repeat("b", 40)
	m := b.createMessage(shopChat, customer.ID, "c", "user", canary, true)
	require.NoError(t, b.storeMessage(&m))
	_, err := b.deleteForGood(context.Background(), []Message{m}) // marks it erased
	require.NoError(t, err)
	time.Sleep(tick)
	other.checkpointErased()
	owner.checkpointErased()
	assert.EqualValues(t, 2, tries.Load(), "marked: tried at the next tick, once for both bots, through the back-off")
	assert.True(t, b.walErased().Load(), "busy: still marked")

	end() // the reader goes
	time.Sleep(tick)
	other.checkpointErased()
	owner.checkpointErased()
	require.Less(t, time.Since(first), unmarkedPauseTicks*tick, "still within the back-off")
	assert.EqualValues(t, 3, tries.Load())
	assert.False(t, b.walErased().Load(), "truncated")
	require.NoError(t, fdb.Exec("PRAGMA wal_checkpoint(PASSIVE)").Error)
	assert.False(t, holding(t, path, canary)["bot.db-wal"], "the erased text is out of the log")
}

// K3: the bot whose tick tried last may stop (its context ended) while the
// others run on: another bot's tick tries the truncation a tick after the
// last try, so an erasure still leaves the log within a tick or two.
func TestWAL_AnotherBotsTickTriesATickAfterTheLastOnesTry(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	_ = captureInfo(t)
	_ = captureErrors(t)
	fdb, path := fileBot(t, b)
	tries := countCheckpoints(t, fdb)
	const tick = 200 * time.Millisecond
	stopped := &Bot{db: fdb, config: BotConfig{ID: "stopped"}, jobs: jobSchedule{tidy: tick}}
	other := &Bot{db: fdb, config: BotConfig{ID: "other"}, jobs: jobSchedule{tidy: tick}}
	rowAged(t, b, shopChat, customer.ID, "x", day, nil)
	stopped.checkpointErased() // its last tick
	require.EqualValues(t, 1, tries.Load())

	canary := "WAL-HANDOVER-CANARY-" + strings.Repeat("h", 40)
	m := b.createMessage(shopChat, customer.ID, "c", "user", canary, true)
	require.NoError(t, b.storeMessage(&m))
	_, err := b.deleteForGood(context.Background(), []Message{m})
	require.NoError(t, err)
	other.checkpointErased() // within the tick of the last try: left to it
	assert.EqualValues(t, 1, tries.Load())
	time.Sleep(tick)
	other.checkpointErased() // a tick on, the other bot stopped
	assert.EqualValues(t, 2, tries.Load(), "another bot's tick tried")
	require.NoError(t, fdb.Exec("PRAGMA wal_checkpoint(PASSIVE)").Error)
	assert.False(t, holding(t, path, canary)["bot.db-wal"], "the erased text is out of the log")
}

// Blind H-B1 r5b #2 (TestProbeR5b_TheErrorPathClearsAConcurrentMarkAndTheBackOffKeepsItsText,
// inverted): a truncation that fails never unmarks an erasure marked while
// it ran, so the next tick tries again, marked, through the unmarked tries'
// back-off, and the erased text leaves the log.
func TestWAL_AFailedTruncationKeepsAnErasureMarkedMeanwhile(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	_ = captureInfo(t)
	_ = captureErrors(t)
	fdb, path := fileBot(t, b)
	const tick = 100 * time.Millisecond
	owner := &Bot{db: fdb, config: BotConfig{ID: "owner"}, jobs: jobSchedule{tidy: tick}}

	canary := "WAL-ERROR-PATH-CANARY-" + strings.Repeat("e", 40)
	m := b.createMessage(shopChat, customer.ID, "c", "user", canary, true)
	require.NoError(t, b.storeMessage(&m))
	_, err := b.deleteForGood(context.Background(), []Message{m})
	require.NoError(t, err)
	erasedMark(fdb).Store(false) // as if the tick's swap ran just before the erasure's mark

	var inject atomic.Bool
	inject.Store(true)
	require.NoError(t, fdb.Callback().Raw().Before("gorm:raw").Register("test:fail_truncate", func(db *gorm.DB) {
		if inject.Load() && strings.Contains(db.Statement.SQL.String(), fmt.Sprintf("busy_timeout = %d", checkpointWait.Milliseconds())) {
			inject.Store(false)
			erasedMark(fdb).Store(true) // the erasure's mark lands while the truncation runs
			_ = db.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = fdb.Callback().Raw().Remove("test:fail_truncate") })

	owner.checkpointErased() // the failing try
	assert.True(t, erasedMark(fdb).Load(), "the mark that landed meanwhile stays")

	time.Sleep(tick)
	end := readerElsewhere(t, b, path)
	owner.checkpointErased() // marked, busy: still marked, no back-off for it
	assert.True(t, erasedMark(fdb).Load())
	end()
	time.Sleep(tick)
	owner.checkpointErased() // marked: tried at the next tick
	assert.False(t, erasedMark(fdb).Load(), "truncated")
	require.NoError(t, fdb.Exec("PRAGMA wal_checkpoint(PASSIVE)").Error)
	assert.False(t, holding(t, path, canary)["bot.db-wal"], "the erased text is out of the log")
}

// A marked truncation that fails keeps its own mark: the next tick tries
// it again.
func TestWAL_AFailedMarkedTruncationKeepsItsMark(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	_ = captureInfo(t)
	_ = captureErrors(t)
	fdb, _ := fileBot(t, b)
	owner := &Bot{db: fdb, config: BotConfig{ID: "owner"}, jobs: jobSchedule{tidy: 100 * time.Millisecond}}
	erasedMark(fdb).Store(true)
	require.NoError(t, fdb.Callback().Raw().Before("gorm:raw").Register("test:fail_truncate", func(db *gorm.DB) {
		if strings.Contains(db.Statement.SQL.String(), fmt.Sprintf("busy_timeout = %d", checkpointWait.Milliseconds())) {
			_ = db.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = fdb.Callback().Raw().Remove("test:fail_truncate") })
	owner.checkpointErased()
	assert.True(t, erasedMark(fdb).Load(), "a marked try that failed stays marked")
}

// Blind H-B1 r5b #4: the truncation runs on the tidy ticker (A2): a Files
// API that hangs, holding the cleanup job up, never delays it.
func TestWAL_AHungFilesAPIDelaysNoTruncation(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	_ = captureInfo(t)
	_ = captureErrors(t)
	fdb, path := fileBot(t, b)
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL(hangingFiles(t)), option.WithAPIKey("test"), option.WithMaxRetries(0))
	liftFilesPace(b)
	require.NoError(t, b.queueFileCleanups([]FileCleanup{{FileID: "f-hung"}})) // the cleanup job's delete hangs
	canary := "WAL-HUNG-FILES-CANARY-" + strings.Repeat("h", 40)
	m := b.createMessage(shopChat, customer.ID, "c", "user", canary, true)
	require.NoError(t, b.storeMessage(&m))
	_, err := b.deleteForGood(context.Background(), []Message{m}) // marks the database erased
	require.NoError(t, err)
	b.jobs = jobSchedule{cleanup: 10 * time.Millisecond, hourly: time.Hour, catchUp: time.Hour, reconcile: time.Hour, heartbeat: time.Hour, tidy: 50 * time.Millisecond}
	b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); b.maintaining.Wait() })
	b.Start(ctx)
	assert.Eventually(t, func() bool {
		require.NoError(t, fdb.Exec("PRAGMA wal_checkpoint(PASSIVE)").Error)
		return !holding(t, path, canary)["bot.db-wal"]
	}, 2*time.Second, 20*time.Millisecond, "truncated within a tick, the cleanup job hung")
}
