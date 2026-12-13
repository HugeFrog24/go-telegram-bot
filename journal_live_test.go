package main

import (
	"context"
	"image/color"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// HC2-60: an item's last check before its upload was made before its
// upload's journal entry was written (openJournal), which can take a while:
// a clear or a deletion that took the item while the entry was written did
// not stop the upload, and the file was uploaded, then deleted again. The
// check is now asked once more as the entry is committed (uploadItemImage's
// live), by each of uploadItemImage's callers.

// onJournalEntry runs do once, as the first upload journal entry whose
// name holds of ("": any) is written: in a callback before that insert's
// transaction.
func onJournalEntry(t *testing.T, b *Bot, of string, do func()) {
	t.Helper()
	var once sync.Once
	name := "test:on_journal_entry"
	require.NoError(t, b.db.Callback().Create().Before("gorm:begin_transaction").Register(name, func(db *gorm.DB) {
		if entry, ok := db.Statement.Dest.(*UploadJournal); ok && strings.Contains(entry.Name, of) {
			once.Do(do)
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Create().Remove(name) })
}

// handledMeanwhile handles u on a goroutine of its own and waits for it: an
// update handled while the caller (the upload's own goroutine, in a
// callback) waits.
func handledMeanwhile(t *testing.T, b *Bot, u *models.Update) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, u)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second): // bounded: the test fails on what it finds, never hangs
		t.Error("the update handled as the journal entry is written did not return")
	}
}

// HC2-60's red, one case per caller of uploadItemImage a test reaches: a
// photo (uploadPhotoFromItem) the customer's /clear, or its deletion, takes
// as its upload's journal entry is written; an album video's sheet
// (uploadLimited) the owner's /clear takes then; and an album video's
// not-watched picture (notWatchedPicture) whose deletion comes then. None
// is uploaded, and no journal entry is left open; nothing is said, and
// nothing is answered. At dce4e22 each was uploaded, then deleted again.
func TestJournal_AnItemTakenAsItsEntryIsWrittenIsNotUploaded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	big := models.Video{Duration: 133, FileSize: 25 << 20, Thumbnail: &models.PhotoSize{FileID: "t31", Width: 32, Height: 18}}
	for _, tc := range []struct {
		name string
		run  func(t *testing.T) (*Bot, *anthropicStub, telegramRecord)
	}{
		{name: "a photo, cleared", run: func(t *testing.T) (*Bot, *anthropicStub, telegramRecord) {
			b, stub, tg := journalPhotoBot(t)
			onJournalEntry(t, b, "", func() { handledMeanwhile(t, b, businessCommand(customer.ID, 71, customer, "/clear")) })
			b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: shopPhoto(70, "", "PHOTO: my card, front side")})
			return b, stub, tg
		}},
		{name: "a photo, deleted", run: func(t *testing.T) (*Bot, *anthropicStub, telegramRecord) {
			b, stub, tg := journalPhotoBot(t)
			onJournalEntry(t, b, "", func() { handledMeanwhile(t, b, deletion("bc1", customer.ID, 70)) })
			b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: shopPhoto(70, "", "PHOTO: my card, front side")})
			return b, stub, tg
		}},
		{name: "an album video's sheet, cleared", run: func(t *testing.T) (*Bot, *anthropicStub, telegramRecord) {
			b, stub, tg, files, _ := albumBot(t)
			files.put("v31", standInClip)
			onJournalEntry(t, b, "", func() { handledMeanwhile(t, b, privateCommand(owner, 40, "/clear")) })
			b.handleUpdate(context.Background(), nil, albumOf(false, 31, videoMedia(31, "SECRET video", models.Video{Duration: 5})))
			return b, stub, tg
		}},
		{name: "an album video's not-watched picture, deleted", run: func(t *testing.T) (*Bot, *anthropicStub, telegramRecord) {
			b, stub, tg, files, _ := albumBot(t)
			files.put("t31", previewJPEG(t, color.Gray{Y: 0x30}))
			onJournalEntry(t, b, "", func() { handledMeanwhile(t, b, deletion("bc1", customer.ID, 31)) })
			b.handleUpdate(context.Background(), nil, albumOf(true, 31, videoMedia(31, "and this one?", big)))
			return b, stub, tg
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, stub, tg := tc.run(t)
			waitAlbumsDone(t, b)

			assert.Zero(t, stub.uploadCount(), "not uploaded")
			assert.Empty(t, stub.deletedFiles(), "so nothing to delete again")
			assert.Zero(t, openEntries(t, b), "its journal entry closed")
			assert.Empty(t, stub.requestBetas(), "not answered")
			for _, text := range sentTexts(tg.sent) {
				assert.Contains(t, []string{ownClearedNotice, "Your chat history has been cleared."}, text, "nothing said but the clear's own confirmation")
			}
		})
	}
}

// HC2-60: one photo of an album is deleted as its upload's journal entry
// is written (its tombstone). That photo alone is dropped, as a deletion
// during its download drops it: it is not uploaded, its entry is closed,
// and the rest of the album is kept, with no failure, as uploadPhotoItems
// tells the deleted item by the refusal uploadItemImage returns as it is
// (errItemDeleted). At dce4e22 it was uploaded.
func TestJournal_AnAlbumItemDeletedAsItsEntryIsWrittenLeavesTheRest(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	stub.numberFiles = true
	b, tg := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	b.getOrCreateChatMemory(shopChat)
	items := []*models.Message{shopPhoto(55, "alb", "ALBUM"), shopPhoto(56, "alb", "")}
	row, err := b.storeMediaArrival(items[0], shopTarget, 55, []int{55, 56})
	require.NoError(t, err)
	onJournalEntry(t, b, "-56-", func() { deleteItem(b, "tombstone", 56) })

	up, err := b.uploadPhotoItems(context.Background(), items, row, shopTarget)
	require.NoError(t, err, "the album is not failed")

	assert.Equal(t, 1, stub.uploadCount(), "item 56 is not uploaded")
	assert.Empty(t, stub.deletedFiles(), "nothing was uploaded to delete again")
	assert.Equal(t, []int{55}, up.messageIDs, "item 55 is kept")
	assert.Equal(t, "ALBUM", up.caption)
	for _, name := range journalNames(t, b) {
		assert.NotContains(t, name, "-56-", "item 56's entry closed")
	}
	assert.Empty(t, sentTexts(tg.sent), "nothing said")
}

// HC2-60's pin: a photo nothing takes is uploaded once, as before, and its
// journal entry is closed once its upload is recorded.
func TestJournal_AnItemNothingTakesIsUploadedOnceAndItsEntryClosed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _ := journalPhotoBot(t)
	var entries atomic.Int32
	name := "test:count_journal_entries"
	require.NoError(t, b.db.Callback().Create().Before("gorm:begin_transaction").Register(name, func(db *gorm.DB) {
		if db.Statement.Table == "upload_journals" {
			entries.Add(1)
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Create().Remove(name) })

	b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: shopPhoto(70, "", "PHOTO: my card, front side")})
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 10*time.Second, 5*time.Millisecond, "answered")
	waitAlbumsDone(t, b)

	assert.EqualValues(t, 1, entries.Load(), "one journal entry written")
	assert.Equal(t, 1, stub.uploadCount(), "uploaded once")
	assert.Empty(t, stub.deletedFiles())
	assert.Zero(t, openEntries(t, b), "its entry closed once its upload is recorded")
}

// journalPhotoBot is a bot for a Business photo: its model is stub, its
// Telegram downloads succeed, its rate limit lets the test through.
func journalPhotoBot(t *testing.T) (*Bot, *anthropicStub, telegramRecord) {
	t.Helper()
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	b.getOrCreateChatMemory(shopChat)
	return b, stub, tg
}

// R2-3 (the scoped F2 reviewer's sc_photo_live_no_ctx): an album photo
// whose album's context ends (the album failed, or was cleared) as its
// upload's journal entry is written, the photo itself still live: it is
// not uploaded (an upload started then would only be deleted again), and
// its entry is closed. uploadPhotoFromItem's check after the entry asks
// the album's context as well as mediaItemLive.
func TestJournal_AnItemWhoseAlbumEndsAsItsEntryIsWrittenIsNotUploaded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	b, tg := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	b.getOrCreateChatMemory(shopChat)
	items := []*models.Message{shopPhoto(55, "alb", "ALBUM"), shopPhoto(56, "alb", "")}
	row, err := b.storeMediaArrival(items[0], shopTarget, 55, []int{55, 56})
	require.NoError(t, err)
	album, end := context.WithCancel(context.Background())
	defer end()
	onJournalEntry(t, b, "-56-", end)

	_, err = b.uploadPhotoFromItem(album, items[1], row)

	assert.ErrorIs(t, err, context.Canceled, "its album's end")
	assert.Zero(t, stub.uploadCount(), "not uploaded")
	assert.Empty(t, stub.deletedFiles(), "so nothing to delete again")
	assert.Zero(t, openEntries(t, b), "its entry closed")
	assert.Empty(t, sentTexts(tg.sent), "nothing said")
}
