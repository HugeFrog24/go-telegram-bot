package main

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// oldKeptRow stores a row of bot b kept for its upload as rows were kept
// before they were blanked: deleted, with a pending cleanup that keeps it,
// and still holding its text, its sender and the rest.
func oldKeptRow(t *testing.T, b *Bot, text string) Message {
	t.Helper()
	m := b.createMessage(shopChat, customer.ID, "customer_handle", "user", text, true)
	m.ImageFileIDs = []string{"f-" + text}
	m.TelegramMessageID, m.TelegramMessageIDs, m.AnswersTelegramID, m.StoodDownBy = 77, []int{77}, 76, 78
	m.StickerFileID, m.StickerPNGFile, m.StickerEmoji = "sticker-file", "sticker-png", "🙂"
	require.NoError(t, b.storeMessage(&m))
	require.NoError(t, b.db.Delete(&Message{}, m.ID).Error)
	require.NoError(t, b.queueFileCleanups([]FileCleanup{{FileID: "f-" + text, MessageID: m.ID, KeptRow: true, NextAttemptAt: b.clock.Now().Add(time.Hour)}}))
	return m
}

// rowColumns is row id's columns as stored.
func rowColumns(t *testing.T, b *Bot, id uint) map[string]any {
	t.Helper()
	var row map[string]any
	require.NoError(t, b.db.Raw("SELECT * FROM messages WHERE id = ?", id).Scan(&row).Error)
	return row
}

// Scoped H-B1 r2 F10 inverted: a row kept for its uploads before kept rows
// were blanked is blanked as the bot's background jobs start, as one kept
// now is; a second start changes nothing. A row a /clear deleted softly,
// and a live row, are left as they are.
func TestKeptRows_OldOnesAreBlankedOnceAtStart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	logs := captureInfo(t)
	old := oldKeptRow(t, b, "OLD-KEPT-CANARY")
	cleared := rowAged(t, b, shopChat, customer.ID, "cleared softly", day, nil, "f-cleared")
	require.NoError(t, b.db.Delete(&Message{}, cleared.ID).Error)
	live := rowAged(t, b, shopChat, customer.ID, "live", day, nil, "f-live")
	require.NoError(t, b.queueFileCleanups([]FileCleanup{{FileID: "f-live", MessageID: live.ID, KeptRow: true, NextAttemptAt: b.clock.Now().Add(time.Hour)}})) // none should be: a live row is never kept
	b.walErased().Store(false)
	b.jobs = jobSchedule{cleanup: time.Hour, hourly: time.Hour, catchUp: time.Hour, reconcile: time.Hour, heartbeat: time.Hour}
	b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
	ctx, cancel := context.WithCancel(context.Background())
	b.Start(ctx)
	require.Eventually(t, func() bool { return rowColumns(t, b, old.ID)["text"] == "" }, 5*time.Second, 5*time.Millisecond, "blanked at the start")
	cancel()
	b.maintaining.Wait()

	row := rowColumns(t, b, old.ID)
	for _, col := range []string{"text", "username", "user_role", "sticker_file_id", "sticker_png_file", "sticker_emoji"} {
		assert.Equal(t, "", row[col], col)
	}
	for _, col := range []string{"user_id", "telegram_message_id", "answers_telegram_id", "stood_down_by"} {
		assert.EqualValues(t, 0, row[col], col)
	}
	assert.Nil(t, row["telegram_message_ids"])
	assert.Equal(t, `["f-OLD-KEPT-CANARY"]`, row["image_file_ids"], "it keeps what the cleanup job needs")
	assert.EqualValues(t, customer.ID, row["chat_id"])
	assert.Equal(t, "cleared softly", rowColumns(t, b, cleared.ID)["text"], "a row a /clear deleted is not a kept row")
	assert.Equal(t, "live", rowColumns(t, b, live.ID)["text"])
	assert.Equal(t, 1, strings.Count(logs.String(), "1 row(s) kept for their uploads blanked"))
	assert.True(t, b.walErased().Load(), "its text is to leave the log too")

	updates := 0
	countUpdates(t, b, &updates)
	b.keptCursor = 0
	b.blankOldKeptRows() // a second start
	assert.Zero(t, updates, "writes nothing")
	assert.Equal(t, 1, strings.Count(logs.String(), "row(s) kept for their uploads blanked"), "and changes nothing")
}

// countUpdates counts the update statements run on messages from now on.
func countUpdates(t *testing.T, b *Bot, n *int) {
	t.Helper()
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:count_updates", func(db *gorm.DB) {
		if db.Statement.Table == "messages" {
			*n++
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:count_updates") })
}

// The blanking reads only the kept rows: the cleanups that keep one, by a
// partial index of their own (its entries alone), from where the last
// chunk stopped, in its order, and each row by its id.
func TestKeptRows_TheBlankingReadsOnlyKeptRows(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	var plan []struct{ Detail string }
	require.NoError(t, b.db.Raw("EXPLAIN QUERY PLAN "+oldKeptRowsChunk, 42, chunkRows).Scan(&plan).Error)
	var details []string
	for _, p := range plan {
		details = append(details, p.Detail)
	}
	t.Logf("plan: %q", details)
	joined := strings.Join(details, "\n")
	assert.Contains(t, joined, "SEARCH messages USING INTEGER PRIMARY KEY (rowid=?)", "each row by its id")
	assert.Contains(t, joined, "SEARCH file_cleanups USING INDEX idx_file_cleanups_kept (message_id>?)", "the kept cleanups by their partial index, from the last chunk on")
	assert.NotContains(t, joined, "SCAN messages")
	assert.NotContains(t, joined, "TEMP B-TREE", "in the index's order")
}

// oldKeptRows stores n rows of b's kept for their uploads as rows were kept
// before they were blanked (oldKeptRow), in one statement each table.
func oldKeptRows(t *testing.T, b *Bot, n int) {
	t.Helper()
	at := wallUTC(b.clock.Now().Add(-day))
	require.NoError(t, b.db.Exec(`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < ?)
		INSERT INTO messages (created_at, updated_at, deleted_at, bot_id, chat_id, business_connection_id, user_id, username, text, timestamp, is_user, image_file_ids)
		SELECT ?, ?, ?, ?, ?, '', ?, 'customer_handle', 'OLD-KEPT-' || x, ?, 1, json_array('f-old-' || x) FROM c`,
		n, at, at, at, b.botID, customer.ID, customer.ID, at).Error)
	require.NoError(t, b.db.Exec(`INSERT INTO file_cleanups (bot_id, file_id, message_id, kept_row, next_attempt_at, created_at)
		SELECT ?, json_extract(image_file_ids, '$[0]'), id, 1, ?, ? FROM messages WHERE text LIKE 'OLD-KEPT-%'`,
		b.botID, wallUTC(b.clock.Now().Add(time.Hour)), at).Error)
}

// notBlank is how many of b's rows kept for their uploads still hold
// anything personal.
func notBlank(t *testing.T, b *Bot) int64 {
	t.Helper()
	var n int64
	require.NoError(t, b.db.Raw("SELECT count(*) FROM messages WHERE id IN (SELECT message_id FROM file_cleanups WHERE kept_row) AND deleted_at IS NOT NULL AND ("+keptRowNotBlank+")").Scan(&n).Error)
	return n
}

// G6 (scoped H-B1 r3 F7): the blanking of the rows kept before kept rows
// were blanked writes 500 rows a statement, and 10,000 a run at most, so
// it never holds the bot's only connection long while the bot polls; the
// rest goes the next run.
func TestKeptRows_TheBlankingIsChunked(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	oldKeptRows(t, b, 10_250)
	updates := countStatements(t, b, "update", "messages")

	b.blankOldKeptRows()
	assert.EqualValues(t, 20, updates.Load(), "500 a statement, 10,000 a run")
	assert.EqualValues(t, 250, notBlank(t, b), "the rest waits for the next run")

	updates.Store(0)
	b.blankOldKeptRows()
	assert.EqualValues(t, 1, updates.Load())
	assert.Zero(t, notBlank(t, b))
}

// G6: a blanking that stopped at its bound as the bot started goes on at
// the next retention sweep's time, a minute on, until it is done.
func TestKeptRows_ABlankingCutAtItsBoundGoesOnAtTheNextSweep(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	oldKeptRows(t, b, 10_250)
	b.jobs = jobSchedule{cleanup: time.Hour, hourly: time.Hour, catchUp: 30 * time.Millisecond, reconcile: time.Hour, heartbeat: time.Hour}
	b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); b.maintaining.Wait() })

	b.Start(ctx)

	require.Eventually(t, func() bool { return notBlank(t, b) == 0 }, 10*time.Second, 10*time.Millisecond, "all of them blanked")
}

// G6: each chunk of the blanking goes on after the last one's rows, so the
// blanking of many old kept rows reads each once, not again for every chunk
// after it; a row kept with several uploads is blanked once.
func TestKeptRows_EachChunkGoesOnAfterTheLast(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	oldKeptRows(t, b, 1_200)
	album := oldKeptRow(t, b, "OLD-ALBUM")
	require.NoError(t, b.queueFileCleanups([]FileCleanup{{FileID: "f-second-of-album", MessageID: album.ID, KeptRow: true, NextAttemptAt: b.clock.Now().Add(time.Hour)}}))
	var read []any
	require.NoError(t, b.db.Callback().Row().Before("gorm:row").Register("test:chunk_cursors", func(db *gorm.DB) {
		if strings.Contains(db.Statement.SQL.String(), "file_cleanups.message_id > ?") {
			read = append(read, db.Statement.Vars[0])
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Row().Remove("test:chunk_cursors") })

	b.blankOldKeptRows()

	assert.Zero(t, notBlank(t, b))
	require.Len(t, read, 3, "1,201 rows: three chunks")
	assert.EqualValues(t, 0, read[0])
	assert.Less(t, read[0], read[1])
	assert.Less(t, read[1], read[2], "each after the last")
	assert.Empty(t, rowColumns(t, b, album.ID)["text"])
}

// K1 (scoped H-B1 r5 F1, blind r5 #1): every start runs the pass that
// blanks the rows kept for their uploads, as through round 4, whatever an
// earlier start's pass found: a row whose own blanking failed as it was
// kept is left for it. A start after one that blanked everything reads the
// kept rows again, and writes none.
func TestKeptRows_EveryStartRunsThePass(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	old := oldKeptRow(t, b, "OLD-KEPT-CANARY")
	b.jobs = jobSchedule{cleanup: time.Hour, hourly: time.Hour, catchUp: time.Hour, reconcile: time.Hour, heartbeat: time.Hour}
	b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
	ctx, cancel := context.WithCancel(context.Background())
	b.Start(ctx)
	require.Eventually(t, func() bool { return rowColumns(t, b, old.ID)["text"] == "" }, 5*time.Second, 5*time.Millisecond, "blanked at the first start")
	cancel()
	b.maintaining.Wait()

	var reads atomic.Int32
	require.NoError(t, b.db.Callback().Row().Before("gorm:row").Register("test:blanking_reads", func(db *gorm.DB) {
		if strings.Contains(db.Statement.SQL.String(), "file_cleanups.message_id > ?") {
			reads.Add(1)
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Row().Remove("test:blanking_reads") })
	updates := countStatements(t, b, "update", "messages")
	again, err := NewBot(context.Background(), b.db, b.config, b.clock, &MockTelegramClient{StartFunc: func(context.Context) {}}) // the next start
	require.NoError(t, err)
	again.serverTime = b.serverTime
	again.jobs = b.jobs
	ctx, cancel = context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); again.maintaining.Wait() })

	again.Start(ctx)

	require.Eventually(t, func() bool { return reads.Load() > 0 }, 5*time.Second, 5*time.Millisecond, "the next start runs the pass again")
	assert.Zero(t, updates.Load(), "and writes nothing: none is left to blank")
}

// A pass whose blanking fails reports more: the next run goes on with it.
func TestKeptRows_AFailedPassIsLeftForTheNextRun(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	oldKeptRow(t, b, "OLD-KEPT-CANARY")
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:fail_blanking", func(db *gorm.DB) {
		if db.Statement.Table == "messages" {
			_ = db.AddError(errors.New("disk full"))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:fail_blanking") })

	assert.True(t, b.blankOldKeptRows(), "more: it failed")

	assert.EqualValues(t, 1, notBlank(t, b))
}

// failNextBlanking makes the next statement that blanks rows kept for their
// uploads (keptRowBlank) fail once it is armed, as a disk I/O error or a
// lock another process holds past its wait would; it is registered before
// any job starts.
func failNextBlanking(t *testing.T, b *Bot) (arm *atomic.Bool) {
	t.Helper()
	arm = new(atomic.Bool)
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:fail_next_blanking", func(db *gorm.DB) {
		if dest, ok := db.Statement.Dest.(map[string]any); ok && db.Statement.Table == "messages" {
			if _, blanking := dest["sticker_png_file"]; blanking && arm.CompareAndSwap(true, false) {
				_ = db.AddError(errors.New("disk I/O error"))
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:fail_next_blanking") })
	return arm
}

// keptPaths are the paths that keep a row for its uploads, each keeping
// row (its uploads' deletes failing, or handed to the cleanup job): a
// deletion for good (a /clear_hard, a Business deletion), the bot's own
// retention sweep, and the steward's of a bot not run here.
var keptPaths = map[string]func(t *testing.T, b *Bot, row Message){
	"a deletion for good": func(t *testing.T, b *Bot, row Message) {
		require.NoError(t, b.db.Delete(&Message{}, row.ID).Error)
		pending, err := b.deleteForGood(context.Background(), []Message{row})
		require.NoError(t, err)
		require.Len(t, pending.pending, 1, "its delete waits for the cleanup job")
	},
	"the retention sweep": func(t *testing.T, b *Bot, row Message) {
		b.sweepRows([]Message{row})
	},
	"the steward's sweep": func(t *testing.T, b *Bot, row Message) {
		require.NoError(t, b.db.Model(&Message{}).Where("id = ?", row.ID).Update("bot_id", 50).Error)
		row.BotID = 50
		b.orphan(orphanBot{id: 50, identifier: "inactive_bot"}, 7).sweepRows([]Message{row})
	},
}

// K1 (scoped H-B1 r5 F1, TestRV5_ShowsAKeptRowWhoseBlankingFailedIsBlanked-
// AtTheNextStart, and blind r5 #1, TestProbeR5_AKeptRowWhoseBlankFailedIs-
// NeverBlankedOnceTheInstallSaysDone, inverted): a row kept for its
// uploads whose blanking failed as it was kept keeps its text only until
// the next start: every start runs the pass that blanks the kept rows,
// whatever an earlier one found.
func TestKeptRows_ARowWhoseBlankingFailedIsBlankedAtTheNextStart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, keep := range keptPaths {
		t.Run(name, func(t *testing.T) {
			files := &filesListing{failDelete: map[string]bool{"f-kept-secret": true}}
			b := reconcileBot(t, files)
			_ = captureInfo(t)
			_ = captureErrors(t)
			arm := failNextBlanking(t, b)
			quiet := jobSchedule{cleanup: time.Hour, hourly: time.Hour, catchUp: time.Hour, reconcile: time.Hour, heartbeat: time.Hour}
			b.jobs = quiet
			b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
			ctx, cancel := context.WithCancel(context.Background())
			b.Start(ctx) // the first start: its pass finds nothing
			time.Sleep(200 * time.Millisecond)
			cancel()
			b.maintaining.Wait()

			canary := "SECRET-KEPT-CANARY my card 4111"
			row := rowAged(t, b, shopChat, customer.ID, canary, day, nil, "f-kept-secret")
			arm.Store(true)
			keep(t, b, row)
			require.False(t, arm.Load(), "its blanking was refused")
			require.Equal(t, canary, rowColumns(t, b, row.ID)["text"], "kept with its text: its blanking failed")

			again, err := NewBot(context.Background(), b.db, b.config, b.clock, &MockTelegramClient{StartFunc: func(context.Context) {}}) // the next start
			require.NoError(t, err)
			again.serverTime, again.anthropicClient = b.serverTime, b.anthropicClient
			liftFilesPace(again)
			again.jobs = quiet
			ctx, cancel = context.WithCancel(context.Background())
			t.Cleanup(func() { cancel(); again.maintaining.Wait() })

			again.Start(ctx)

			require.Eventually(t, func() bool { return notBlank(t, b) == 0 }, 5*time.Second, 5*time.Millisecond, "the next start blanks it")
			stored := rowColumns(t, b, row.ID)
			assert.Equal(t, "", stored["text"])
			assert.Equal(t, "", stored["username"])
			assert.EqualValues(t, 0, stored["user_id"])
		})
	}
}

// K1: a row kept for its uploads whose blanking failed as it was kept is
// blanked by the same process at its next sweep tick, not only at the next
// start, whichever path kept it (a steward's too), and however far the
// start's pass got: the pass goes over every kept row again, from the
// first (keptCursor), as the row's ID may be below where the last pass
// stopped.
func TestKeptRows_ARowWhoseBlankingFailedIsBlankedAtTheNextSweepTick(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, keep := range keptPaths {
		t.Run(name, func(t *testing.T) {
			files := &filesListing{failDelete: map[string]bool{"f-kept-secret": true}}
			b := reconcileBot(t, files)
			_ = captureInfo(t)
			_ = captureErrors(t)
			canary := "SECRET-KEPT-CANARY my card 4111"
			row := rowAged(t, b, shopChat, customer.ID, canary, day, nil, "f-kept-secret") // its ID below the old kept row's
			old := oldKeptRow(t, b, "OLD-KEPT-CANARY")
			require.Greater(t, old.ID, row.ID)
			arm := failNextBlanking(t, b)
			b.jobs = jobSchedule{cleanup: time.Hour, hourly: 30 * time.Millisecond, catchUp: 30 * time.Millisecond, reconcile: time.Hour, heartbeat: time.Hour}
			b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(func() { cancel(); b.maintaining.Wait() })
			b.Start(ctx)
			require.Eventually(t, func() bool { return notBlank(t, b) == 0 }, 5*time.Second, 5*time.Millisecond, "the start's pass blanks the old kept row")
			time.Sleep(100 * time.Millisecond) // a few sweep ticks with nothing left

			arm.Store(true)
			keep(t, b, row)
			require.False(t, arm.Load(), "its blanking was refused")

			require.Eventually(t, func() bool { return notBlank(t, b) == 0 }, 5*time.Second, 5*time.Millisecond, "blanked at a sweep tick of this process")
			assert.Equal(t, "", rowColumns(t, b, row.ID)["text"])
		})
	}
}

// Scoped H-B1 r5b F-C (HC2-77a): the mark a failed blanking sets
// (keptBlankFailed) is taken by the sweep tick that runs the pass again,
// so the next ticks do not go over every kept row again: a row kept for its
// uploads whose blanking failed as it was kept is blanked at a sweep tick
// (the tidy tick, which blanks it by its ID too, a minute away), and the
// mark is down after.
func TestKeptRows_TheSweepTickTakesTheMarkAFailedBlankingSets(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{failDelete: map[string]bool{"f-kept-secret": true}}
	b := reconcileBot(t, files)
	_ = captureInfo(t)
	_ = captureErrors(t)
	row := rowAged(t, b, shopChat, customer.ID, "SECRET-KEPT-CANARY", day, nil, "f-kept-secret")
	arm := failNextBlanking(t, b)
	b.jobs = jobSchedule{cleanup: time.Hour, hourly: 30 * time.Millisecond, catchUp: 30 * time.Millisecond, reconcile: time.Hour, heartbeat: time.Hour}
	b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); b.maintaining.Wait() })
	b.Start(ctx)
	time.Sleep(100 * time.Millisecond) // a few sweep ticks with nothing left

	arm.Store(true)
	keptPaths["a deletion for good"](t, b, row)
	require.False(t, arm.Load(), "its blanking was refused")
	require.Eventually(t, func() bool { return notBlank(t, b) == 0 }, 5*time.Second, 5*time.Millisecond, "blanked at a sweep tick")
	assert.Eventually(t, func() bool { return !b.keptBlankFailed().Load() }, 2*time.Second, 5*time.Millisecond, "the mark taken")
}

// K1: a database a round-5 build ran holds installs.kept_rows_blanked_at,
// set once its pass found nothing left. This build's migration leaves the
// column, nothing reads it, and the start blanks the kept rows all the
// same.
func TestKeptRows_ARound5DatabasesDoneFlagIsIgnored(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	require.NoError(t, b.db.Exec("ALTER TABLE installs ADD COLUMN kept_rows_blanked_at datetime").Error)
	require.NoError(t, b.db.Exec("UPDATE installs SET kept_rows_blanked_at = ? WHERE id = ?", wallUTC(b.clock.Now()), installRecord).Error)
	require.NoError(t, b.db.AutoMigrate(schemaModels()...)) // this build's migration, at its start
	old := oldKeptRow(t, b, "OLD-KEPT-CANARY")
	b.jobs = jobSchedule{cleanup: time.Hour, hourly: time.Hour, catchUp: time.Hour, reconcile: time.Hour, heartbeat: time.Hour}
	b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); b.maintaining.Wait() })

	b.Start(ctx)

	require.Eventually(t, func() bool { return rowColumns(t, b, old.ID)["text"] == "" }, 5*time.Second, 5*time.Millisecond, "blanked at the start")
	var columns []string
	require.NoError(t, b.db.Raw("SELECT name FROM pragma_table_info('installs')").Scan(&columns).Error)
	assert.Contains(t, columns, "kept_rows_blanked_at", "the column stays, harmless")
	marker, err := installMarker(b.db)
	require.NoError(t, err)
	assert.Equal(t, b.install, marker, "the install reads as before")
}

// Blind H-B1 r5b #1 (P1) and scoped r5b F-A
// (TestRV5B_ShowsADoubleFailureKeepsTextPastTheRearmedPass), inverted: a
// row kept for its uploads whose cleanup record and blanking both failed
// (no kept_row cleanup names it, so the pass that reads those never finds
// it) is blanked by id at the next tidy tick, whatever the retention, and
// then no longer tried.
func TestKeptRows_ARowWithNoCleanupRecordWhoseBlankingFailedIsBlankedAtTheNextTick(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{failDelete: map[string]bool{"f-dbl": true}}
	b := reconcileBot(t, files)
	_ = captureInfo(t)
	_ = captureErrors(t)
	zero := 0
	b.config.RetentionDays = &zero
	arm := failNextBlanking(t, b)
	var failCleanups atomic.Bool
	require.NoError(t, b.db.Callback().Create().Before("gorm:begin_transaction").Register("test:fail_cleanups", func(db *gorm.DB) {
		if failCleanups.Load() && db.Statement.Table == "file_cleanups" {
			_ = db.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Create().Remove("test:fail_cleanups") })
	canary := "DOUBLE-FAILURE-CANARY my card 4111"
	row := rowAged(t, b, shopChat, customer.ID, canary, day, nil, "f-dbl")
	require.NoError(t, b.db.Delete(&Message{}, row.ID).Error)
	failCleanups.Store(true)
	arm.Store(true)
	u, err := b.deleteForGood(context.Background(), []Message{row})
	require.NoError(t, err)
	failCleanups.Store(false)
	require.Len(t, u.lost, 1, "its record lost")
	require.False(t, arm.Load(), "its blanking refused")
	require.Equal(t, canary, rowColumns(t, b, row.ID)["text"])

	b.jobs = jobSchedule{cleanup: time.Hour, hourly: time.Hour, catchUp: time.Hour, reconcile: time.Hour, heartbeat: time.Hour, tidy: 30 * time.Millisecond}
	b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); b.maintaining.Wait() })
	b.Start(ctx)
	require.Eventually(t, func() bool { return rowColumns(t, b, row.ID)["text"] == "" }, 5*time.Second, 10*time.Millisecond,
		"blanked by id at a tick")
	stored := rowColumns(t, b, row.ID)
	assert.EqualValues(t, 0, stored["user_id"], "its sender gone too")
	assert.Equal(t, "", stored["username"])
	assert.Empty(t, b.blankRetries().pending(), "blank now: no longer tried")
}
