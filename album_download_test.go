package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// albumItem is item id of the owner's album g1 in their private chat, its
// photo the Telegram file fileID.
func albumItem(id int, fileID string) *models.Update {
	return &models.Update{Message: &models.Message{
		ID: id, Chat: models.Chat{ID: ownerChat, Type: models.ChatTypePrivate}, From: owner,
		MediaGroupID: "g1", Caption: "private scans",
		Photo: []models.PhotoSize{{FileID: fileID, Width: 1, Height: 1}}}}
}

// photoFilesBot is a bot whose Files API is files and whose Telegram
// downloads come from a local server, getFile running through route first
// for each file.
func photoFilesBot(t *testing.T, files *recordingFiles, route func(ctx context.Context, fileID string) error) (*Bot, func() []bot.SendMessageParams) {
	t.Helper()
	b, tg := setupBotForTest(t, ownerChat)
	sent := recordSends(tg)
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL(files.serve(t)), option.WithAPIKey("test"), option.WithMaxRetries(0))
	serveTelegramFiles(t, tg, nil)
	inner := tg.GetFileFunc
	tg.GetFileFunc = func(ctx context.Context, p *bot.GetFileParams) (*models.File, error) {
		if err := route(ctx, p.FileID); err != nil {
			return nil, err
		}
		return inner(ctx, p)
	}
	return b, sent
}

// H2 carry (blind prefill r5b #1, TestProbe6_ClearedAlbumWaitsOnAHungSibling
// Download): photo 1 of an album has uploaded, a /clear_hard lands, photo 3
// sees the clear, and photo 2's download hangs. The album's other downloads
// are cancelled at once (the uploads are not: they are detached), so the
// album returns without waiting for photo 2, and photo 1's upload is
// deleted.
func TestAlbum_AClearCancelsTheAlbumsHungDownloads(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &recordingFiles{}
	p2Entered, p3Entered, p3Gate := make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	b, sent := photoFilesBot(t, files, func(ctx context.Context, fileID string) error {
		switch fileID {
		case "p2": // hangs until its download is called off
			p2Entered <- struct{}{}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
				return errors.New("released at the end of the test")
			}
		case "p3":
			p3Entered <- struct{}{}
			<-p3Gate
		}
		return nil
	})
	for i, f := range []string{"p1", "p2", "p3"} {
		b.handleUpdate(context.Background(), nil, albumItem(9600+i, f))
	}
	done := make(chan struct{})

	go func() {
		defer close(done)
		b.flushAlbum(context.Background(), albumKey{conv: chatKey(ownerChat), mediaGroupID: "g1"})
	}() // before its timer
	require.Eventually(t, func() bool { return files.uploads() == 1 }, 5*time.Second, time.Millisecond, "photo 1 uploaded")
	<-p2Entered
	<-p3Entered
	b.handleUpdate(context.Background(), nil, privateCommand(owner, 9603, "/clear_hard"))
	close(p3Gate) // photo 3 finishes its download, and sees the clear

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the cleared album waited for its hung download")
	}
	waitIdle(t, b, ownerChat)
	assert.Equal(t, 1, files.uploads(), "only photo 1 was uploaded")
	assert.Equal(t, []string{"file_rec_1"}, files.deletes(), "and its upload is deleted")
	assert.Equal(t, []string{clearedNotice}, sentTexts(sent), "nothing is said about the album")
}

// H2 carry (prefill scoped r7 #1, probe S4): photo 2 of an album passes its
// clear check, then photo 1's download fails, which fails the album. Photo 2
// does not start its upload after that: its download's context ended. Each
// wait is bounded, so a hold that never fires fails the test, never hangs it.
func TestAlbum_AnItemPastItsCheckDoesNotUploadForAFailedAlbum(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &recordingFiles{}
	p1Fail, albumFailed := make(chan struct{}), make(chan struct{})
	var armed, fired atomic.Bool
	var failedOnce sync.Once
	b, sent := photoFilesBot(t, files, func(ctx context.Context, fileID string) error {
		switch fileID {
		case "p1": // fails once photo 2 has passed its check; bounded: a hold that never fires fails the test
			select {
			case <-p1Fail:
			case <-time.After(10 * time.Second):
			}
			return errors.New("telegram: the file is gone")
		case "p2":
			armed.Store(true) // its clear check is the next query on the messages
		case "p3": // waits for the album to fail, and tells; bounded too, past photo 1's bound
			select {
			case <-ctx.Done():
				failedOnce.Do(func() { close(albumFailed) })
				return ctx.Err()
			case <-time.After(20 * time.Second):
				return errors.New("the album did not fail")
			}
		}
		return nil
	})
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:fail_after_check", func(db *gorm.DB) {
		if db.Statement.Table == "messages" && armed.Load() && fired.CompareAndSwap(false, true) {
			close(p1Fail) // photo 1's download fails now, failing the album
			select {
			case <-albumFailed:
			case <-time.After(10 * time.Second): // bounded: the test fails on what it finds, never hangs
				t.Error("the album did not fail while photo 2 was checked")
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:fail_after_check") })
	for i, f := range []string{"p1", "p2", "p3"} {
		b.handleUpdate(context.Background(), nil, albumItem(9600+i, f))
	}

	b.flushAlbum(context.Background(), albumKey{conv: chatKey(ownerChat), mediaGroupID: "g1"})
	waitIdle(t, b, ownerChat)

	require.True(t, fired.Load(), "the album failed while photo 2 was checked")
	assert.Zero(t, files.uploads(), "photo 2 is not uploaded for an album that failed")
	assert.Equal(t, []string{"Sorry, I couldn't process one of your images."}, sentTexts(sent))
}

// I-13.7 (F2 round 2's sc_photo_live_no_ctx, alive on TestAlbum_): photo 2
// of an album passes its checks and writes its upload's journal entry, and
// photo 1's download fails as that entry is written, which fails the album.
// Photo 2, itself still live, is not uploaded: its check once the entry is
// committed asks the album's context as well as mediaItemLive
// (uploadPhotoFromItem's live, through uploadItemImage), and its entry is
// closed.
func TestAlbum_AnItemWhoseAlbumFailsAsItsEntryIsWrittenIsNotUploaded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &recordingFiles{}
	p1Fail, albumFailed := make(chan struct{}), make(chan struct{})
	var failedOnce sync.Once
	var fired atomic.Bool
	b, sent := photoFilesBot(t, files, func(ctx context.Context, fileID string) error {
		switch fileID {
		case "p1": // fails once photo 2's entry is written; bounded (R2-3): a hold that never fires fails the test
			select {
			case <-p1Fail:
			case <-time.After(10 * time.Second):
			}
			return errors.New("telegram: the file is gone")
		case "p3": // waits for the album to fail, and tells; bounded too, past photo 1's bound
			select {
			case <-ctx.Done():
				failedOnce.Do(func() { close(albumFailed) })
				return ctx.Err()
			case <-time.After(20 * time.Second):
				return errors.New("the album did not fail")
			}
		}
		return nil
	})
	onJournalEntry(t, b, "-9601-", func() {
		fired.Store(true)
		close(p1Fail) // photo 1's download fails now, failing the album
		select {
		case <-albumFailed:
		case <-time.After(10 * time.Second): // bounded: the test fails on what it finds, never hangs
			t.Error("the album did not fail as photo 2's entry was written")
		}
	})
	for i, f := range []string{"p1", "p2", "p3"} {
		b.handleUpdate(context.Background(), nil, albumItem(9600+i, f))
	}

	b.flushAlbum(context.Background(), albumKey{conv: chatKey(ownerChat), mediaGroupID: "g1"})
	waitIdle(t, b, ownerChat)

	require.True(t, fired.Load(), "the album failed as photo 2's entry was written")
	assert.Zero(t, files.uploads(), "photo 2 is not uploaded for an album that failed")
	assert.Zero(t, openEntries(t, b), "its entry closed")
	assert.Equal(t, []string{"Sorry, I couldn't process one of your images."}, sentTexts(sent))
}

// H1 carry (prefill scoped r7 #2, probe S3): a single photo whose upload
// finishes after its update's context ended (the bot is shutting down) is
// not answered by an error reply that never goes out: no turn runs for it,
// its row stays aside and unanswered, and its upload is deleted. The same
// when the context ends just after the upload, before its turn reads it.
func TestPhoto_AnUploadThatOutlivesItsUpdateIsDeleted(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, when := range []string{"during its upload", "as its upload is recorded"} {
		t.Run(when, func(t *testing.T) {
			files := &recordingFiles{}
			uploadStarted, releaseUpload := files.holdUploads(t)
			b, sent := photoFilesBot(t, files, func(context.Context, string) error { return nil })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if when == "as its upload is recorded" {
				var fired atomic.Bool
				require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:end_update", func(db *gorm.DB) {
					if db.Statement.Table == "messages" && fired.CompareAndSwap(false, true) {
						cancel()
					}
				}))
				t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:end_update") })
			}
			done := make(chan struct{})

			go func() {
				defer close(done)
				b.handleUpdate(ctx, nil, &models.Update{Message: &models.Message{
					ID: 9700, Chat: models.Chat{ID: ownerChat, Type: models.ChatTypePrivate}, From: owner,
					Caption: "a receipt", Photo: []models.PhotoSize{{FileID: "p", Width: 1, Height: 1}}}})
			}()
			<-uploadStarted
			if when == "during its upload" {
				cancel() // the update's context ends while the photo uploads
			}
			releaseUpload()
			<-done
			waitIdle(t, b, ownerChat)

			require.Error(t, ctx.Err())
			assert.Equal(t, 1, files.uploads())
			assert.Equal(t, []string{"file_rec_1"}, files.deletes(), "the upload is deleted")
			assert.Empty(t, sentTexts(sent), "nothing is said")
			row := storedRow(t, b, ownerChat, "a receipt")
			assert.True(t, row.Aside, "the photo never joins")
			assert.Nil(t, row.AnsweredOn, "and is not answered")
			assert.Empty(t, row.ImageFileIDs, "nor does its row name its deleted upload")
			var replies int64
			require.NoError(t, b.db.Model(&Message{}).Where("chat_id = ? AND is_user = ?", ownerChat, false).Count(&replies).Error)
			assert.Zero(t, replies, "no reply is stored")
		})
	}
}

// The same when the update's context ends during the photo's model call: the
// error reply cannot go out, so nothing is recorded, and the photo, which
// joined, stays unanswered for the next turn.
func TestPhoto_ATurnWhoseUpdateEndsLeavesThePhotoUnanswered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	b, tg := setupBotForTest(t, ownerChat)
	useAnthropicStub(b, stub)
	sent := recordSends(tg)
	serveTelegramFiles(t, tg, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)
		b.handleUpdate(ctx, nil, &models.Update{Message: &models.Message{
			ID: 9710, Chat: models.Chat{ID: ownerChat, Type: models.ChatTypePrivate}, From: owner,
			Caption: "a receipt", Photo: []models.PhotoSize{{FileID: "p", Width: 1, Height: 1}}}})
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, time.Millisecond)
	cancel() // the update's context ends while the model writes
	<-done
	open()
	waitIdle(t, b, ownerChat)

	assert.Empty(t, sentTexts(sent), "the error reply never went out")
	row := storedRow(t, b, ownerChat, "a receipt")
	assert.Nil(t, row.AnsweredOn, "the photo is not answered by it")
	var replies int64
	require.NoError(t, b.db.Model(&Message{}).Where("chat_id = ? AND is_user = ?", ownerChat, false).Count(&replies).Error)
	assert.Zero(t, replies, "and nothing is recorded")
}
