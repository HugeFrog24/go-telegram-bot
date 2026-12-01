package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Scoped H-B1 round 1's test gaps (N1-N6): what the cleanup job, the
// reconcile and the sweep each rely on, pinned.

// N1: taking a deleted upload out of its row is a compare-and-set: a strip
// of another upload of the row's, made between this one's read and its
// write, is never undone.
func TestCleanup_AStripNeverUndoesAnother(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "album", true)
	row.ImageFileIDs, row.TelegramMessageIDs = []string{"f1", "f2"}, []int{1, 2}
	require.NoError(t, b.storeMessage(&row))
	var raced atomic.Bool
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:strip_race", func(db *gorm.DB) {
		if db.Statement.Table == "messages" && raced.CompareAndSwap(false, true) {
			// Another strip, of f2, lands between this strip's read and its write.
			require.NoError(t, b.db.Session(&gorm.Session{NewDB: true}).Model(&Message{}).Where("id = ?", row.ID).
				Updates(map[string]any{"image_file_ids": `["f1"]`, "telegram_message_ids": `[1]`}).Error)
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:strip_race") })

	left, err := b.stripUploads(row.ID, map[string]bool{"f1": true})

	require.NoError(t, err)
	require.True(t, raced.Load())
	assert.Zero(t, left)
	assert.Empty(t, albumRow(t, b, row.ID).ImageFileIDs, "neither upload is back")
}

// K1 (round 4's mutants K1f, K1g): the strips' compare-and-set (stripRow,
// which the dead-upload strip shares) holds each list as read, the
// messages and the uploads alike: a write meanwhile that changes either
// alone is never undone. The messages alone: a row kept for its uploads
// blanked meanwhile (keptRowBlank: its messages NULL, its uploads kept)
// gets none of its deleted messages back. The uploads alone: on a row
// whose uploads know no messages (a photo row from before R2), another
// strip meanwhile is not undone.
func TestCleanup_AStripNeverUndoesAWriteOfEitherListAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, c := range map[string]struct {
		ids       []int
		meanwhile func(b *Bot, row uint)
		files     []string
		items     []int
	}{
		"a blank of the row kept for its uploads": {[]int{1, 2}, func(b *Bot, row uint) {
			require.True(t, b.keepForFileCleanup([]uint{row}))
		}, []string{"f2"}, nil},
		"another strip of a row with no items": {nil, func(b *Bot, row uint) {
			require.NoError(t, b.db.Session(&gorm.Session{NewDB: true}).Exec(`UPDATE messages SET image_file_ids = '["f1"]' WHERE id = ?`, row).Error)
		}, nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureInfo(t)
			row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ALBUM-SECRET", true)
			row.ImageFileIDs, row.TelegramMessageIDs, row.TelegramMessageID = []string{"f1", "f2"}, c.ids, 1
			require.NoError(t, b.storeMessage(&row))
			require.NoError(t, b.db.Delete(&Message{}, row.ID).Error) // deleted, kept for its uploads
			var raced atomic.Bool
			require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:strip_race", func(db *gorm.DB) {
				if m, ok := db.Statement.Dest.(*Message); ok && m != nil && raced.CompareAndSwap(false, true) {
					c.meanwhile(b, row.ID) // between this strip's read and its write
				}
			}))
			t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:strip_race") })

			left, err := b.stripUploads(row.ID, map[string]bool{"f1": true})

			require.NoError(t, err)
			require.True(t, raced.Load())
			got := albumRow(t, b, row.ID)
			assert.Equal(t, len(c.files), left)
			assert.Equal(t, c.files, got.ImageFileIDs, "neither write is undone")
			assert.Equal(t, c.items, got.TelegramMessageIDs, "nor are deleted messages written back")
		})
	}
}

// N2: a delete recorded again for the same upload and row, now for a row
// kept only for its uploads, becomes the kept row's: the job then deletes
// the row with its last upload.
func TestCleanup_ARecordForAKeptRowMergesIntoTheOneBefore(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	require.NoError(t, b.queueFileCleanups([]FileCleanup{{FileID: "f", MessageID: 7}}))
	require.NoError(t, b.queueFileCleanups([]FileCleanup{{FileID: "f", MessageID: 7, KeptRow: true}}))
	require.NoError(t, b.queueFileCleanups([]FileCleanup{{FileID: "f", MessageID: 7}}))

	due := pendingDeletes(t, b)
	require.Len(t, due, 1)
	assert.True(t, due[0].KeptRow, "kept once, kept")
}

// N3: a delete cut off because the bot is stopping is no failure of the
// delete's: its record keeps its attempts and schedule.
func TestCleanup_AShutdownIsNoFailedAttempt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	liftFilesPace(b)
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-r.Context().Done() // the delete hangs until the bot stops
	}))
	t.Cleanup(srv.Close)
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
	require.NoError(t, b.queueFileCleanups([]FileCleanup{b.retryLater("f", 0, false)}))
	before := pendingDeletes(t, b)[0]
	advance(b, cleanupBackoffMin)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()

	done, failed := b.runFileCleanup(ctx)

	assert.Zero(t, done)
	assert.Zero(t, failed)
	after := pendingDeletes(t, b)[0]
	assert.Equal(t, before.Attempts, after.Attempts, "no attempt counted")
	assert.True(t, before.NextAttemptAt.Equal(after.NextAttemptAt), "nor put off")
}

// N4: a listed file with no creation time is never taken for old.
func TestReconcile_AFileWithNoCreationTimeIsKept(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b := reconcileBot(t, files)
	files.mu.Lock()
	files.files = append(files.files, listedFile{id: "file_no_time", name: upload(b, customer.ID, 1)})
	files.mu.Unlock()
	journalListed(t, b, files)

	assert.Zero(t, b.reconcileUploads(context.Background()))
	assert.Empty(t, files.deletes())
}

// N5: an upload gone from the Files API whose id cannot be taken out of its
// row yet keeps its record: the job finishes it on a later run, so no row
// keeps the id of an upload that is gone.
func TestCleanup_AFailedStripKeepsTheRecord(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	liftFilesPace(b)
	_ = captureErrors(t)
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "photo", true)
	row.ImageFileIDs = []string{"f"}
	require.NoError(t, b.storeMessage(&row))
	require.NoError(t, b.queueFileCleanups([]FileCleanup{{FileID: "f", MessageID: row.ID}}))
	var failing atomic.Bool
	failing.Store(true)
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:strip_fails", func(db *gorm.DB) {
		if db.Statement.Table == "messages" && failing.Load() {
			_ = db.AddError(errors.New("database is locked"))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:strip_fails") })

	done, failed := b.runFileCleanup(context.Background())
	assert.Zero(t, done)
	assert.Equal(t, 1, failed)
	require.Len(t, pendingDeletes(t, b), 1, "the record stays")

	failing.Store(false)
	advance(b, cleanupBackoffMax)
	done, _ = b.runFileCleanup(context.Background())
	assert.Equal(t, 1, done)
	assert.Empty(t, albumRow(t, b, row.ID).ImageFileIDs, "and the row loses the id")
	assert.Empty(t, pendingDeletes(t, b))
}

// N6: only a cleanup record of a row kept for its uploads keeps the sweep
// off that row; an old row that only has a delete pending (a photo left
// aside whose compensating delete failed) is swept as any other.
func TestRetention_APendingDeleteDoesNotKeepARow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	old := rowAged(t, b, shopChat, customer.ID, "OLD aside photo", 100*day, nil, "f-pending")
	require.NoError(t, b.queueFileCleanups([]FileCleanup{b.retryLater("f-other", old.ID, false)}))

	swept, _ := b.sweepRetention(context.Background())

	assert.Equal(t, 1, swept)
	assert.False(t, storedAnywhere(t, b, "OLD aside photo"))
	assert.Contains(t, fileIDsOf(pendingDeletes(t, b)), "f-pending", "its upload goes to the cleanup job")
}
