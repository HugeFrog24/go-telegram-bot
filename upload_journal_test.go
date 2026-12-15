package main

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// User decision D10: before each upload the bot commits a journal entry
// (UploadJournal); once the upload's outcome is known it closes it. The
// reconcile deletes only uploads an open entry of the bot's names.

// photoItem is Telegram message id of a photo in customer's private chat.
func photoItem(id int) *models.Message {
	return &models.Message{ID: id, Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer,
		Photo: []models.PhotoSize{{FileID: "p", Width: 1, Height: 1}}}
}

// arrivalRow stores the row a photo is stored aside as, as it arrives.
func arrivalRow(t *testing.T, b *Bot, text string) Message {
	t.Helper()
	m := b.createMessage(chatKey(customer.ID), customer.ID, customer.Username, "user", text, true)
	m.Aside = true
	require.NoError(t, b.storeMessage(&m))
	return m
}

// failCreatesOf makes every insert into table fail, for the rest of the
// test, and returns how many were refused.
func failCreatesOf(t *testing.T, b *Bot, table string) *atomic.Int32 {
	t.Helper()
	var refused atomic.Int32
	name := "test:fail_create_" + table
	require.NoError(t, b.db.Callback().Create().Before("gorm:begin_transaction").Register(name, func(db *gorm.DB) {
		if db.Statement.Table == table {
			refused.Add(1)
			_ = db.AddError(errors.New("disk full"))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Create().Remove(name) })
	return &refused
}

// Scoped H-B1 r2 F7 (TestRV2_ShowsCopiedDatabaseTakesTheOriginalsNewUpload)
// inverted: a copy of the database is the same install, but the uploads the
// original makes after the copy are in the original's journal only: the
// copy's reconcile never takes them. Its own upload that never came back,
// journaled in its own database, it still deletes.
func TestJournal_ACopiedDatabaseNeverTakesTheOriginalsNewUpload(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	original := reconcileBot(t, files)
	cp := reconcileBot(t, files)
	cp.install = original.install // a copy of the original's database
	now := original.clock.Now()
	holdUpload(t, original, shopChat, "original's photo after the copy", "file_after_copy")
	files.add("file_after_copy", upload(original, customer.ID, 1), 2*time.Hour, now)
	journaled(t, original, 2*time.Hour+time.Minute, upload(original, customer.ID, 1))
	files.add("file_copys_own", upload(cp, customer.ID, 2), 2*time.Hour, now)
	journaled(t, cp, 2*time.Hour+time.Minute, upload(cp, customer.ID, 2))

	cp.reconcileUploads(context.Background())

	assert.Equal(t, []string{"file_copys_own"}, files.deletes(), "the copy never deletes the original's live upload, only its own orphan")
}

// D10: an upload the process stopped after (it reached the Files API) and
// before its file ID was recorded on its row keeps its journal entry, made
// before its request was sent: once past the grace, the reconcile of the
// bot started again deletes it, and closes the entry. An upload recorded on
// its row has its entry closed then, and stays.
func TestJournal_AnUploadCutOffBeforeItsRecordIsReconciled(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b := reconcileBot(t, files)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	files.uploadedAt = b.clock.Now()
	var journaledFirst atomic.Int32
	files.onUpload = func(name string) {
		var n int64
		if b.db.Model(&UploadJournal{}).Where("bot_id = ? AND name = ?", b.botID, name).Count(&n).Error == nil && n == 1 {
			journaledFirst.Add(1)
		}
	}
	cutOff := arrivalRow(t, b, "")
	recorded := arrivalRow(t, b, "")

	lost, err := b.uploadPhotoFromItem(context.Background(), photoItem(71), cutOff) // the process stops before its record
	require.NoError(t, err)
	kept, err := b.uploadPhotoFromItem(context.Background(), photoItem(72), recorded)
	require.NoError(t, err)
	assert.EqualValues(t, 2, journaledFirst.Load(), "each entry was committed before its upload's request")
	_, ok, err := b.recordMedia(recorded, mediaRecord{images: []string{kept}})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, []string{nameOf(files, lost)}, journalNames(t, b), "the recorded upload's entry is closed")

	again, err := NewBot(context.Background(), b.db, b.config, b.clock, &MockTelegramClient{}) // the process starts again
	require.NoError(t, err)
	again.anthropicClient, again.serverTime = b.anthropicClient, b.serverTime
	liftFilesPace(again)
	advance(again, 2*time.Hour)
	files.mu.Lock()
	files.date = again.clock.Now()
	files.mu.Unlock()

	assert.Equal(t, 1, again.reconcileUploads(context.Background()))

	assert.Equal(t, []string{lost}, files.deletes())
	assert.Empty(t, journalNames(t, again), "its entry is closed once it is deleted")
}

// D10: an upload whose journal entry cannot be committed is not made: the
// photo fails as one whose upload failed, its user told so (I4), its row
// staying aside and unanswered.
func TestJournal_AFailedJournalInsertMakesNoUpload(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &recordingFiles{}
	b, sent := photoFilesBot(t, files, func(context.Context, string) error { return nil })
	_ = captureErrors(t)
	refused := failCreatesOf(t, b, "upload_journals")

	b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{
		ID: 9700, Chat: models.Chat{ID: ownerChat, Type: models.ChatTypePrivate}, From: owner,
		Caption: "a receipt", Photo: []models.PhotoSize{{FileID: "p", Width: 1, Height: 1}}}})
	waitIdle(t, b, ownerChat)

	assert.Positive(t, refused.Load(), "its entry was refused")
	assert.Zero(t, files.uploads(), "and no upload was made")
	assert.Equal(t, []string{"Sorry, I couldn't process one of your images."}, sentTexts(sent), "the user is told")
	row := storedRow(t, b, ownerChat, "a receipt")
	assert.True(t, row.Aside, "the photo never joins")
	assert.Nil(t, row.AnsweredOn)
}

// D10: a compensation closes the journal entries of the uploads it deleted,
// and of those whose delete it handed to the cleanup job; one whose record
// could not be stored either stays open, for the reconcile.
func TestJournal_ACompensationClosesItsEntries(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{failDelete: map[string]bool{"file_handed": true, "file_lost": true}}
	b := reconcileBot(t, files)
	_ = captureErrors(t)
	for _, fid := range []string{"file_deleted", "file_handed", "file_lost"} {
		entry, err := b.openJournal("name_of_" + fid)
		require.NoError(t, err)
		b.uploadLanded(fid, entry)
	}

	b.compensatingDelete(context.Background(), 0, []string{"file_deleted", "file_handed"})
	assert.Equal(t, []string{"name_of_file_lost"}, journalNames(t, b))
	assert.Len(t, pendingDeletes(t, b), 1, "the failed delete went to the cleanup job")

	failCreatesOf(t, b, "file_cleanups")
	b.compensatingDelete(context.Background(), 0, []string{"file_lost"})
	assert.Equal(t, []string{"name_of_file_lost"}, journalNames(t, b), "a delete recorded nowhere keeps its entry")
	b.journalMu.Lock()
	inMemory := len(b.journal)
	b.journalMu.Unlock()
	assert.Zero(t, inMemory, "which the bot's memory lets go, the database's entry being the reconcile's (blind H-B1 r3 #2)")
}

// D10: the reconcile takes only journaled uploads: a file of this bot's,
// old and held by no row, but with no open entry of this bot's (an upload
// made before the journal existed, or a restored backup's) is kept. A journaled file a
// row holds is handled all the same: its entry closes, and it stays.
func TestJournal_TheReconcileTakesOnlyJournaledUploads(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b := reconcileBot(t, files)
	now := b.clock.Now()
	files.add("file_unjournaled", upload(b, customer.ID, 1), 2*time.Hour, now)
	files.add("file_journaled", upload(b, customer.ID, 2), 2*time.Hour, now)
	files.add("file_held", upload(b, customer.ID, 3), 2*time.Hour, now)
	files.add("file_in_flight", upload(b, customer.ID, 4), 10*time.Minute, now)
	files.add("file_others_entry", upload(b, customer.ID, 5), 2*time.Hour, now)
	holdUpload(t, b, chatKey(customer.ID), "a photo", "file_held")
	journaled(t, b, 2*time.Hour+time.Minute, upload(b, customer.ID, 2), upload(b, customer.ID, 3))
	journaled(t, b, 11*time.Minute, upload(b, customer.ID, 4))
	require.NoError(t, b.db.Create(&UploadJournal{BotID: b.botID + 1, Name: upload(b, customer.ID, 5), MadeAt: wallUTC(now.Add(-2*time.Hour - time.Minute))}).Error) // another bot's entry

	assert.Equal(t, 1, b.reconcileUploads(context.Background()))

	assert.Equal(t, []string{"file_journaled"}, files.deletes())
	assert.Equal(t, []string{upload(b, customer.ID, 4)}, journalNames(t, b), "the held and the deleted are done with; the one in flight waits")
}

// D10: a reconcile delete that fails, handed to the cleanup job, closes its
// entry; one whose record could not be stored keeps it, for the next run.
func TestJournal_AFailedReconcileDeleteClosesItsEntryOnceRecorded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{failDelete: map[string]bool{"file_orphan": true}}
	b := reconcileBot(t, files)
	_ = captureErrors(t)
	files.add("file_orphan", upload(b, customer.ID, 1), 2*time.Hour, b.clock.Now())
	journalListed(t, b, files)
	failing := failCreatesOf(t, b, "file_cleanups")

	b.reconcileUploads(context.Background())
	require.Positive(t, failing.Load())
	assert.Len(t, journalNames(t, b), 1, "recorded nowhere: its entry stays")

	require.NoError(t, b.db.Callback().Create().Remove("test:fail_create_file_cleanups"))
	b.reconcileUploads(context.Background())
	assert.Len(t, pendingDeletes(t, b), 1)
	assert.Empty(t, journalNames(t, b), "handed to the cleanup job: its entry is closed")
}

// D10: a journal entry lasts 30 days at most, any bot's, as it holds the
// chat and message its upload was for: past that it is dropped, and its
// file, if it ever reached the Files API, is no longer reconciled.
func TestJournal_AStaleEntryIsDropped(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b := reconcileBot(t, files)
	logs := captureInfo(t)
	now := b.clock.Now()
	files.add("file_stale", upload(b, customer.ID, 1), uploadJournalLife+time.Hour, now)
	files.add("file_fresh", upload(b, customer.ID, 2), uploadJournalLife-time.Hour, now)
	journaled(t, b, uploadJournalLife+time.Hour+time.Minute, upload(b, customer.ID, 1))
	journaled(t, b, uploadJournalLife-time.Hour+time.Minute, upload(b, customer.ID, 2))
	require.NoError(t, b.db.Create(&UploadJournal{BotID: b.botID + 7, Name: "another bot's", MadeAt: wallUTC(now.Add(-uploadJournalLife - time.Hour))}).Error)

	b.reconcileUploads(context.Background())

	assert.Equal(t, []string{"file_fresh"}, files.deletes(), "the stale entry's file is no longer taken")
	var left int64
	require.NoError(t, b.db.Model(&UploadJournal{}).Count(&left).Error)
	assert.Zero(t, left, "the stale entries are gone, another bot's too; the fresh one closed with its delete")
	assert.Contains(t, logs.String(), "2 upload journal entry(ies) older than 30 days dropped")
}

// nameOf is the name of file id, which files holds.
func nameOf(files *filesListing, id string) string {
	files.mu.Lock()
	defer files.mu.Unlock()
	for _, f := range files.files {
		if f.id == id {
			return f.name
		}
	}
	return ""
}

// G2 (scoped H-B1 r3 F2, TestRV3_ShowsAHeldTwinOnAnEarlierPageClosesThe-
// OrphansEntry, inverted), by exact name (J4): Telegram delivering a
// message again after a restart makes a second upload of its photo, named
// apart by its nonce. A held twin on an earlier page of the listing closes
// no entry but its own, so the orphan twin, in flight at the crash, keeps
// its entry and is deleted on the next page; with the held twin's own
// entry left open too (its close failed), each closes its own.
func TestJournal_AHeldTwinOnAnEarlierPageKeepsTheOrphansEntry(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, heldsOwnOpen := range map[string]bool{"the held twin's entry closed": false, "the held twin's entry open too": true} {
		t.Run(name, func(t *testing.T) {
			files := &filesListing{}
			b := reconcileBot(t, files)
			_ = captureInfo(t)
			now := b.clock.Now()
			for i := range reconcilePageSize - 1 {
				files.add(fmt.Sprintf("file_other_%d", i), fmt.Sprintf("someone-else-%d.jpg", i), 90*time.Minute, now)
			}
			held, orphan := nonced(b, customer.ID, 5, "1111111111111111"), nonced(b, customer.ID, 5, "2222222222222222")
			holdUpload(t, b, chatKey(customer.ID), "the photo, handled again after the restart", "file_twin_held")
			files.add("file_twin_held", held, 2*time.Hour, now)     // the re-upload, recorded: last of page 1
			files.add("file_twin_orphan", orphan, 3*time.Hour, now) // the one in flight at the crash: first of page 2
			journaled(t, b, 3*time.Hour+time.Minute, orphan)        // its entry, made as its upload started, open
			if heldsOwnOpen {
				journaled(t, b, 2*time.Hour+time.Minute, held)
			}

			b.reconcileUploads(context.Background())

			assert.Equal(t, []string{"file_twin_orphan"}, files.deletes(), "the orphan twin is deleted, the held one kept")
			assert.Empty(t, journalNames(t, b), "each twin's entry closed by its own file")
		})
	}
}

// G2 (blind H-B1 r3 #2, P2 TestProbeR3_AHeldTwinClosesAnInFlightUploads-
// Entry, inverted), by exact name (J4): a held file closes no entry but its
// own: the entry of the redelivered update's upload, in flight as the
// reconcile finds the first delivery's file held, stays open, and once
// that upload lands with its answer lost, the reconcile deletes it.
func TestJournal_AHeldTwinLeavesAnInFlightUploadsEntryOpen(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b := reconcileBot(t, files)
	_ = captureInfo(t)
	now := b.clock.Now()
	first, second := nonced(b, customer.ID, 100, "f1f1f1f1f1f1f1f1"), nonced(b, customer.ID, 100, "5e5e5e5e5e5e5e5e")
	files.add("file_first", first, 2*time.Hour, now) // the first delivery's upload, recorded
	holdUpload(t, b, chatKey(customer.ID), "photo", "file_first")
	journaled(t, b, 5*time.Minute, second) // the redelivered update's upload, in flight now

	b.reconcileUploads(context.Background())
	assert.Equal(t, []string{second}, journalNames(t, b), "the in-flight upload's entry stays open")

	files.add("file_second", second, 0, now) // it landed at the Files API, its answer lost
	advance(b, 3*time.Hour)
	files.mu.Lock()
	files.date = b.clock.Now()
	files.mu.Unlock()
	b.reconcilePage = ""
	b.reconcileUploads(context.Background())

	assert.Equal(t, []string{"file_second"}, files.deletes(), "it is reconciled; the held first is kept")
	assert.Empty(t, journalNames(t, b))
}

// G2, by exact name (J4): an entry goes to the upload of exactly its name:
// a file of the same photo named with another nonce, with no entry of its
// own (another database's upload, say), is not taken on that entry.
func TestJournal_AnEntryGoesToTheUploadItWasMadeFor(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b := reconcileBot(t, files)
	_ = captureInfo(t)
	now := b.clock.Now()
	own, other := nonced(b, customer.ID, 9, "0909090909090909"), nonced(b, customer.ID, 9, "9090909090909090")
	files.add("file_own", own, 3*time.Hour, now)
	files.add("file_later", other, 2*time.Hour, now)
	files.add("file_earlier", other, 4*time.Hour, now)
	journaled(t, b, 3*time.Hour+time.Minute, own)

	b.reconcileUploads(context.Background())

	assert.Equal(t, []string{"file_own"}, files.deletes())
	assert.Empty(t, journalNames(t, b))
}

// G2: a page the delete budget cuts short closes only the entries of the
// files it handled: of two orphan twins (a name without a nonce, which
// several uploads share), the one past the budget keeps its entry, and the
// next run deletes it.
func TestReconcile_ABudgetCutPageLeavesUnhandledTwinsOpen(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b := reconcileBot(t, files)
	_ = captureInfo(t)
	now := b.clock.Now()
	for i := range reconcileDeletes - 1 {
		files.add(fmt.Sprintf("file_orphan_%d", i), upload(b, customer.ID, 1000+i), 90*time.Minute+time.Duration(i)*time.Second, now)
	}
	twin := preNonce(b, customer.ID, 7)
	files.add("file_twin_new", twin, 2*time.Hour, now) // the budget's last delete
	files.add("file_twin_old", twin, 3*time.Hour, now) // past the budget
	journalListed(t, b, files)

	b.reconcileUploads(context.Background())
	require.Len(t, files.deletes(), reconcileDeletes)
	assert.Contains(t, files.deletes(), "file_twin_new")
	assert.Equal(t, []string{twin}, journalNames(t, b), "the twin past the budget keeps its entry")

	b.reconcileUploads(context.Background())
	assert.Contains(t, files.deletes(), "file_twin_old", "deleted the next run")
	assert.Empty(t, journalNames(t, b))
}

// J4 (scoped H-B1 r4 F6, blind r4 #3): an entry is a file's by its name
// alone, whenever it was made: before the file by more than an upload
// takes (a Telegram time lagging as it was made), or after it (one running
// ahead then); MadeAt only ages it. A name that differs in its nonce alone,
// or the same message's name without a nonce, is another upload's.
func TestJournal_AnEntryMatchesByNameWheneverItWasMade(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name   string
		before time.Duration // how long before the file was created the entry was made
		entry  func(b *Bot) string
		taken  bool
	}{
		{"made a day before", day, func(b *Bot) string { return nonced(b, customer.ID, 11, "1111aaaa1111aaaa") }, true},
		{"made just before", time.Second, func(b *Bot) string { return nonced(b, customer.ID, 11, "1111aaaa1111aaaa") }, true},
		{"made an hour after", -time.Hour, func(b *Bot) string { return nonced(b, customer.ID, 11, "1111aaaa1111aaaa") }, true},
		{"another nonce", time.Second, func(b *Bot) string { return nonced(b, customer.ID, 11, "2222bbbb2222bbbb") }, false},
		{"no nonce", time.Second, func(b *Bot) string { return preNonce(b, customer.ID, 11) }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			files := &filesListing{}
			b := reconcileBot(t, files)
			_ = captureInfo(t)
			files.add("file_x", nonced(b, customer.ID, 11, "1111aaaa1111aaaa"), 2*time.Hour, b.clock.Now())
			journaled(t, b, 2*time.Hour+c.before, c.entry(b))

			b.reconcileUploads(context.Background())

			if c.taken {
				assert.Equal(t, []string{"file_x"}, files.deletes())
				assert.Empty(t, journalNames(t, b))
				return
			}
			assert.Empty(t, files.deletes())
			assert.Equal(t, []string{c.entry(b)}, journalNames(t, b))
		})
	}
}

// G2, names without a nonce (rounds 2 to 4, the only ones several uploads
// share): uploads of one such name made minutes apart each take an entry of
// their own: the oldest file first, the oldest entry, and no entry goes to
// two files; so a held twin a few minutes on never takes the orphan's
// entry, and an older upload never takes a later one's.
func TestJournal_TwinsMinutesApartEachTakeTheirOwnEntry(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	minutes := func(m float64) time.Duration { return 2*time.Hour + time.Duration(m*float64(time.Minute)) }
	for _, c := range []struct {
		name    string
		entries []time.Duration
		files   map[string]time.Duration
		held    string
		deleted []string
	}{
		{"two orphans, two entries", []time.Duration{minutes(5), minutes(3)},
			map[string]time.Duration{"file_a": minutes(4), "file_b": minutes(2)}, "", []string{"file_b", "file_a"}},
		{"an orphan and a held twin a few minutes on", []time.Duration{minutes(5)},
			map[string]time.Duration{"file_a": minutes(4), "file_b": minutes(-0.5)}, "file_b", []string{"file_a"}},
		{"the older entry for the older upload", []time.Duration{minutes(5), minutes(1)},
			map[string]time.Duration{"file_a": minutes(4), "file_b": minutes(-4)}, "", []string{"file_b", "file_a"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			files := &filesListing{}
			b := reconcileBot(t, files)
			_ = captureInfo(t)
			name := preNonce(b, customer.ID, 12)
			for id, age := range c.files {
				files.add(id, name, age, b.clock.Now())
			}
			if c.held != "" {
				holdUpload(t, b, chatKey(customer.ID), "the photo, recorded", c.held)
			}
			for _, ago := range c.entries {
				journaled(t, b, ago, name)
			}

			b.reconcileUploads(context.Background())

			assert.Equal(t, c.deleted, files.deletes())
			assert.Empty(t, journalNames(t, b), "every entry closed by its own file")
		})
	}
}

// countStatements counts the statements of kind ("delete", "update") run
// on table from now on.
func countStatements(t *testing.T, b *Bot, kind, table string) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	count := func(db *gorm.DB) {
		if db.Statement.Table == table {
			n.Add(1)
		}
	}
	name := "test:count_" + kind + "_" + table
	switch kind {
	case "delete":
		require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register(name, count))
		t.Cleanup(func() { _ = b.db.Callback().Delete().Remove(name) })
	case "update":
		require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register(name, count))
		t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
	}
	return &n
}

// openEntries is how many journal entries the database holds, any bot's.
func openEntries(t *testing.T, b *Bot) int64 {
	t.Helper()
	var n int64
	require.NoError(t, b.db.Model(&UploadJournal{}).Count(&n).Error)
	return n
}

// G6 (scoped H-B1 r3 F7): the stale journal drop deletes 500 entries a
// statement, and 10,000 a run at most, so a backlog an outage piled up
// never holds the bot's only connection long; the rest goes the next run.
func TestJournal_TheStaleDropIsChunked(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	const stale = 10_250
	require.NoError(t, b.db.Exec(`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < ?)
		INSERT INTO upload_journals (bot_id, name, made_at) SELECT ?, 'stale-' || x, ? FROM c`,
		stale, b.botID, wallUTC(b.clock.Now().Add(-uploadJournalLife-day))).Error)
	journaled(t, b, time.Hour, "fresh")
	deletes := countStatements(t, b, "delete", "upload_journals")

	b.dropStaleJournal()
	assert.EqualValues(t, 20, deletes.Load(), "500 a statement, 10,000 a run")
	assert.EqualValues(t, 251, openEntries(t, b), "the rest waits for the next run")

	deletes.Store(0)
	b.dropStaleJournal()
	assert.EqualValues(t, 1, deletes.Load())
	assert.EqualValues(t, 1, openEntries(t, b), "only the fresh entry is left")
}

// G7 (blind H-B1 r3 #5), by each entry's own life (K2, blind H-B1 r5 #2):
// an open journal entry holds a chat's ID (a customer's Telegram ID in a
// private or Business chat) and a message's, in its upload's name. While
// retention_days is 1 to 29 the entries the bot makes last retention_days +
// 1 days, as long as its uploads do, not 30; any other retention keeps 30
// days. Another bot's entries go by their own: one made before entries held
// their life at 30 days, whatever this one keeps.
func TestJournal_EntriesLastNoLongerThanTheRetentionAllows(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	days := func(n int) *int { return &n }
	for _, c := range []struct {
		retention *int
		life      time.Duration
	}{
		{days(1), 2 * day}, {days(7), 8 * day}, {days(29), 30 * day},
		{days(30), 30 * day}, {days(0), 30 * day}, {nil, 30 * day}, {days(365), 30 * day},
	} {
		name := "unset"
		if c.retention != nil {
			name = fmt.Sprint(*c.retention)
		}
		t.Run(name, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureInfo(t)
			b.config.RetentionDays = c.retention
			_, err := b.openJournal(upload(b, customer.ID, 1))
			require.NoError(t, err)
			advance(b, 2*time.Hour)
			_, err = b.openJournal(upload(b, customer.ID, 2))
			require.NoError(t, err)
			advance(b, c.life-time.Hour) // the first an hour past its life, the second an hour within it
			others := func(ago time.Duration, name string) {
				require.NoError(t, b.db.Create(&UploadJournal{BotID: b.botID + 1, Name: name, MadeAt: wallUTC(b.clock.Now().Add(-ago))}).Error)
			}
			others(uploadJournalLife-time.Hour, "another bot's, 29 days old")
			others(uploadJournalLife+time.Hour, "another bot's, past 30 days")

			b.dropStaleJournal()

			assert.Equal(t, []string{upload(b, customer.ID, 2)}, journalNames(t, b))
			var left []string
			require.NoError(t, b.db.Model(&UploadJournal{}).Where("bot_id = ?", b.botID+1).Pluck("name", &left).Error)
			assert.Equal(t, []string{"another bot's, 29 days old"}, left)
		})
	}
}

// J8 (scoped H-B1 r4 F8, TestRV4_TheStaleDropDrainsTenThousandARun): a
// backlog of stale journal entries past what one run drops (10,000) is
// drained at the catch-up pace, a run a minute in production, each run
// still bounded, not a run an hour with the reconcile; the Files API is
// listed no more often for it. So for entries past 30 days, made before
// entries held their life, and for those past their own (DropAfter: made
// at retention_days 7, 8 days).
func TestJournal_AStaleBacklogDrainsAtTheCatchUpPace(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, c := range map[string]struct {
		age, life time.Duration // life 0: made before entries held one
	}{
		"past 30 days":             {uploadJournalLife + day, 0},
		"past their upload's life": {10 * day, 8 * day},
	} {
		t.Run(name, func(t *testing.T) {
			files := &filesListing{}
			b := reconcileBot(t, files)
			_ = captureInfo(t)
			_ = captureErrors(t)
			const stale = 25_000
			made := b.clock.Now().Add(-c.age)
			var dropAfter any
			if c.life > 0 {
				dropAfter = wallUTC(made.Add(c.life))
			}
			require.NoError(t, b.db.Exec(`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < ?)
		INSERT INTO upload_journals (bot_id, name, made_at, drop_after) SELECT ?, 'stale-' || x, ?, ? FROM c`,
				stale, b.botID, wallUTC(made), dropAfter).Error)
			journaled(t, b, time.Hour, "fresh")
			deletes := countStatements(t, b, "delete", "upload_journals")
			b.jobs = jobSchedule{cleanup: time.Hour, hourly: time.Hour, catchUp: 30 * time.Millisecond, reconcile: time.Hour, heartbeat: time.Hour}
			b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(func() { cancel(); b.maintaining.Wait() })

			b.Start(ctx)

			require.Eventually(t, func() bool { return openEntries(t, b) == 1 }, 10*time.Second, 10*time.Millisecond, "the backlog drained, the fresh entry left")
			assert.EqualValues(t, stale/chunkRows, deletes.Load(), "500 a statement, as before")
			assert.Len(t, files.listCalls(), 1, "the Files API listed once: the reconcile's own run")
			assert.Equal(t, time.Minute, sweepCatchUp, "a minute in production")
		})
	}
}

// pausedBot is bot 50, "paused_bot", as it ran on b's database, with b's
// clock and Telegram's time, at retention days (nil: unset): what made its
// journal entries before it was paused, and runs it again later.
func pausedBot(t *testing.T, b *Bot, days *int) *Bot {
	t.Helper()
	cfg := b.config
	cfg.ID, cfg.OwnerTelegramID, cfg.RetentionDays = "paused_bot", 990001, days
	ran, err := NewBot(context.Background(), b.db, cfg, b.clock, &MockTelegramClient{})
	require.NoError(t, err)
	require.EqualValues(t, 50, ran.botID)
	ran.serverTime, ran.anthropicClient = b.serverTime, b.anthropicClient
	liftFilesPace(ran)
	return ran
}

// K2 (blind H-B1 r5 #2, TestProbeR5_TheStewardsDropOutlivesNoUploadBut-
// OrphansOne, inverted): an entry lasts as long as its upload can exist,
// as the upload was made, not as a config says later. A bot that ran at
// 90 days (its uploads with no expiry) and lost an upload in flight, then
// paused with an inactive config at 7, keeps that entry past 8 days, the
// steward's sweep and the stale drop run; once the bot runs again its
// reconcile deletes the lost upload, which would never expire.
func TestJournal_APausedBotsEntryLastsAsLongAsItsUpload(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b := reconcileBot(t, files)
	_ = captureInfo(t)
	_ = captureErrors(t)
	orphanBotRecord(t, b, 50, "paused_bot")
	ninety := 90
	ran := pausedBot(t, b, &ninety)
	name := formatUploadFilename(b.install, 50, customer.ID, 9, "00000000deadbeef", "jpg")
	_, err := ran.openJournal(name) // its upload stored, its answer lost
	require.NoError(t, err)
	advance(b, 10*day)
	files.add("file_lost_in_flight", name, 10*day-time.Minute, b.clock.Now())
	files.mu.Lock()
	files.date = b.clock.Now() // the Files API's time, 10 days on as well
	files.mu.Unlock()
	rowOfBot(t, b, 50, "an old row of the paused bot", 9*day)
	b.orphans = newOrphanSweep([]BotConfig{b.config}, configsNotRun{inactive: map[string]int{"paused_bot": 7}})
	require.True(t, b.orphans.claim(b))

	b.sweepOrphanBots(context.Background()) // paused at 7 days
	b.dropStaleJournal()
	ran.reconcileUploads(context.Background()) // it runs again, at 90 days

	assert.Equal(t, []string{"file_lost_in_flight"}, files.deletes(), "the lost upload, which never expires, is deleted")
}

// K2 (blind H-B1 r5 #4, TestProbeR5_StewardJournalDropOfBotZero, inverted):
// a bot record 0 whose identifier names an inactive config at 7 days drops
// no other bot's entries: the running bot's 10-day-old one, its life 30
// days, stays.
func TestJournal_ABotRecordZeroDropsNoOtherBotsEntries(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	_, err := b.openJournal(upload(b, customer.ID, 3))
	require.NoError(t, err)
	advance(b, 10*day)
	require.NoError(t, b.db.Exec(`INSERT INTO bot_models (id, created_at, updated_at, identifier, name) VALUES (0, ?, ?, 'zero_bot', 'zero_bot')`,
		wallUTC(b.clock.Now()), wallUTC(b.clock.Now())).Error)
	rowOfBot(t, b, 0, "a row of bot 0", day)
	b.orphans = newOrphanSweep([]BotConfig{b.config}, configsNotRun{inactive: map[string]int{"zero_bot": 7}})
	require.True(t, b.orphans.claim(b))

	b.sweepOrphanBots(context.Background())
	b.dropStaleJournal()

	assert.Equal(t, []string{upload(b, customer.ID, 3)}, journalNames(t, b))
}

// K2 (blind H-B1 r5 #2; G7's and J5's intent): an entry lasts as long as
// the upload it was made for can exist, its retention_days + 1 days as it
// was made while that is 1 to 29, 30 days at most, whatever retention its
// bot runs at later, or is swept at by the steward once paused: made at 7,
// 8 days, for a running bot as for a paused one; made at 90 (no expiry),
// 30 days, even once at 7. An entry made before entries held their life
// lasts 30 days, whatever the retention.
func TestJournal_AnEntryLastsAsLongAsItsUploadCanExist(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	days := func(n int) *int { return &n }
	for name, c := range map[string]struct {
		made, now *int // retention_days as the entry was made, and now
		paused    bool // its bot not run here since: the steward sweeps it at now
		before    bool // made before entries held their life
		life      time.Duration
	}{
		"made at 7, running at 7":         {days(7), days(7), false, false, 8 * day},
		"made at 7, paused at 7":          {days(7), days(7), true, false, 8 * day},
		"made at 90, paused at 7":         {days(90), days(7), true, false, 30 * day},
		"made at 90, running at 7":        {days(90), days(7), false, false, 30 * day},
		"made at 7 before, running at 7":  {days(7), days(7), false, true, 30 * day},
		"made at 7 before, paused at 7":   {days(7), days(7), true, true, 30 * day},
		"made at 29, running at 29":       {days(29), days(29), false, false, 30 * day},
		"made unset, running at 2":        {nil, days(2), false, false, 30 * day},
		"made at 1, paused at 90":         {days(1), days(90), true, false, 2 * day},
		"made at 365, running at 365":     {days(365), days(365), false, false, 30 * day},
		"made at 0 (keeps all), paused 1": {days(0), days(1), true, false, 30 * day},
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureInfo(t)
			_ = captureErrors(t)
			owner := b
			if c.paused {
				orphanBotRecord(t, b, 50, "paused_bot")
				owner = pausedBot(t, b, c.made)
				b.orphans = newOrphanSweep([]BotConfig{b.config}, configsNotRun{inactive: map[string]int{"paused_bot": *c.now}})
				require.True(t, b.orphans.claim(b))
			} else {
				b.config.RetentionDays = c.made
			}
			if c.before {
				journaled(t, owner, 0, upload(owner, customer.ID, 1))
			} else {
				_, err := owner.openJournal(upload(owner, customer.ID, 1))
				require.NoError(t, err)
			}
			if !c.paused {
				b.config.RetentionDays = c.now
			}
			left := func() int64 {
				var n int64
				require.NoError(t, b.db.Model(&UploadJournal{}).Where("bot_id = ?", owner.botID).Count(&n).Error)
				return n
			}
			jobs := func() { // the maintenance loop's: the steward's sweep, the stale drop
				if c.paused {
					rowOfBot(t, b, 50, "a row of the paused bot", 0)
					b.sweepOrphanBots(context.Background())
				}
				b.dropStaleJournal()
			}

			advance(b, c.life-time.Hour)
			jobs()
			assert.EqualValues(t, 1, left(), "within its life")
			advance(b, 2*time.Hour)
			jobs()
			assert.Zero(t, left(), "past it")
		})
	}
}

// K2: openJournal records an entry's life as its upload's (DropAfter): its
// MadeAt plus the upload's own expiry (uploadExpiry, retention_days + 1
// days), 30 days at most, and 30 days for an upload with none.
func TestJournal_AnEntryRecordsItsUploadsLife(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	days := func(n int) *int { return &n }
	for _, c := range []struct {
		retention *int
		life      time.Duration
	}{
		{days(1), 2 * day}, {days(7), 8 * day}, {days(28), 29 * day}, {days(29), 30 * day}, {days(30), 30 * day},
		{days(89), 30 * day}, {days(90), 30 * day}, {days(0), 30 * day}, {nil, 30 * day}, {days(365), 30 * day},
	} {
		b, _ := historyTestBot(t, nil)
		b.config.RetentionDays = c.retention
		id, err := b.openJournal(upload(b, customer.ID, 1))
		require.NoError(t, err)
		var entry UploadJournal
		require.NoError(t, b.db.First(&entry, id).Error)
		require.NotNil(t, entry.DropAfter)
		assert.Equal(t, c.life, entry.DropAfter.Sub(entry.MadeAt), "retention %v", c.retention)
	}
}

// K2: each of the stale drop's statements reads its entries off an index
// of its own: those past their life off DropAfter's, those made before
// entries held one off MadeAt's.
func TestJournal_TheStaleDropReadsItsIndexes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	for column, index := range map[string]string{"drop_after": "idx_upload_journals_drop_after", "made_at": "idx_upload_journals_made_at"} {
		var plan []struct{ Detail string }
		require.NoError(t, b.db.Raw("EXPLAIN QUERY PLAN SELECT id FROM upload_journals WHERE "+column+" < ? LIMIT ?", wallUTC(b.clock.Now()), chunkRows).Scan(&plan).Error)
		require.Len(t, plan, 1)
		t.Logf("%s: %s", column, plan[0].Detail)
		assert.Contains(t, plan[0].Detail, index+" ("+column+"<?)")
	}
}

// Scoped H-B1 r5b F-B (the probe TestRV5B_ADropAfterMadeOnAFastHostClockKeepsItsBound,
// pinned): an entry made at retention 7 while the host clock runs 9 days
// ahead and Telegram's time is honest is dated by Telegram's time, so it
// goes 8 days on by Telegram's time once the clock is set right, not 17.
func TestJournal_ADropAfterMadeOnAFastHostClockKeepsItsBound(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	seven := 7
	b.config.RetentionDays = &seven
	clock := b.clock.(*MockClock)
	clock.Jump(9 * day)
	_, err := b.openJournal(upload(b, customer.ID, 1))
	require.NoError(t, err)
	clock.Jump(-9 * day)
	advance(b, 8*day+time.Hour)
	b.dropStaleJournal()
	assert.Empty(t, journalNames(t, b), "8 days on by Telegram's time: dropped")
}
