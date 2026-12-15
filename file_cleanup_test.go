package main

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

// B1-3 (H3, EXT-6): every Files API delete that fails is recorded
// (FileCleanup) and retried by the cleanup job, with a bounded backoff, on
// a context of its own, until it goes through or the file is found gone (a
// 404 counts as deleted). The record survives a restart.

// liftFilesPace lets b's background jobs call the Files API without waiting
// for the process's pace.
func liftFilesPace(b *Bot) { b.filesPace = rate.NewLimiter(rate.Inf, 1) }

// pendingDeletes is b's cleanup records, in the order they were made.
func pendingDeletes(t *testing.T, b *Bot) []FileCleanup {
	t.Helper()
	var due []FileCleanup
	require.NoError(t, b.db.Where("bot_id = ?", b.botID).Order("id").Find(&due).Error)
	return due
}

// advance moves b's mock clock on by d.
func advance(b *Bot, d time.Duration) { b.clock.(*MockClock).Advance(d) }

// The compensating delete after a failed upload (an album whose second
// photo cannot be downloaded once the first is uploaded) fails: it is
// recorded, not retried before its backoff, and then retried to success.
func TestCleanup_AFailedCompensatingDeleteIsRecordedAndRetried(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	stub.numberFiles, stub.failDeletes = true, true
	b, tg := historyTestBot(t, stub)
	liftFilesPace(b)
	_ = captureErrors(t)
	mock := b.tgBot.(*MockTelegramClient)
	serveTelegramFiles(t, mock, nil)
	download := mock.GetFileFunc
	mock.GetFileFunc = func(ctx context.Context, p *bot.GetFileParams) (*models.File, error) {
		if p.FileID != "p11" {
			return download(ctx, p)
		}
		for deadline := time.Now().Add(5 * time.Second); stub.uploadCount() == 0 && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond) // until the other photo is uploaded
		}
		return nil, errors.New("telegram: 502 bad gateway")
	}
	user := &models.User{ID: 8601, Username: "album"}
	for _, id := range []int{10, 11} {
		b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: id,
			Chat: models.Chat{ID: user.ID, Type: models.ChatTypePrivate}, From: user, MediaGroupID: "alb",
			Photo: []models.PhotoSize{{FileID: "p" + strconv.Itoa(id), Width: 1, Height: 1}}}})
	}
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAllIdle(t, b)
	require.Contains(t, sentTexts(tg.sent), "Sorry, I couldn't process one of your images.")
	require.Equal(t, []string{"/v1/files/file_stub_1"}, stub.deletedFiles(), "the compensating delete was tried, and failed")

	due := pendingDeletes(t, b)
	require.Len(t, due, 1, "the failed delete is recorded")
	assert.Equal(t, "file_stub_1", due[0].FileID)
	assert.Equal(t, 1, due[0].Attempts)
	assert.Zero(t, due[0].MessageID, "no row holds it")

	stub.answerDeletes(false, false)
	b.runFileCleanup(context.Background())
	assert.Len(t, stub.deletedFiles(), 1, "not before its backoff")
	advance(b, cleanupBackoffMin)
	done, failed := b.runFileCleanup(context.Background())
	assert.Equal(t, 1, done)
	assert.Zero(t, failed)
	assert.Equal(t, []string{"/v1/files/file_stub_1", "/v1/files/file_stub_1"}, stub.deletedFiles(), "retried to success")
	assert.Empty(t, pendingDeletes(t, b), "and the record is gone")
}

// A 404 counts as deleted: inline, nothing is recorded; in the job, the
// record goes.
func TestCleanup_A404CountsAsDeleted(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	stub.goneFiles = true
	b, _ := historyTestBot(t, stub)
	liftFilesPace(b)

	b.compensatingDelete(context.Background(), 0, []string{"file_gone"})
	assert.Empty(t, pendingDeletes(t, b), "a file already gone needs no retry")

	require.NoError(t, b.queueFileCleanups([]FileCleanup{{FileID: "file_gone_later"}}))
	done, failed := b.runFileCleanup(context.Background())
	assert.Equal(t, 1, done)
	assert.Zero(t, failed)
	assert.Empty(t, pendingDeletes(t, b))
}

// The backoff doubles from a minute and stops at six hours, however many
// tries failed; the job never tries a delete before its time, and each
// failure pushes the next try out by the backoff, never further.
func TestCleanup_TheBackoffIsBounded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for attempts, want := range map[int]time.Duration{
		0: time.Minute, 1: time.Minute, 2: 2 * time.Minute, 3: 4 * time.Minute, 9: 256 * time.Minute,
		10: 6 * time.Hour, 64: 6 * time.Hour, 1 << 20: 6 * time.Hour,
	} {
		assert.Equal(t, want, cleanupBackoff(attempts), "after %d failures", attempts)
	}

	stub := newAnthropicStub(t)
	stub.failDeletes = true
	b, _ := historyTestBot(t, stub)
	liftFilesPace(b)
	_ = captureErrors(t)
	require.NoError(t, b.queueFileCleanups([]FileCleanup{{FileID: "file_stuck"}}))
	for try := 1; try <= 12; try++ {
		before := len(stub.deletedFiles())
		b.runFileCleanup(context.Background())
		require.Equal(t, before+1, len(stub.deletedFiles()), "try %d is made when due", try)
		due := pendingDeletes(t, b)
		require.Len(t, due, 1, "a delete that keeps failing is never given up")
		assert.Equal(t, try, due[0].Attempts)
		wait := due[0].NextAttemptAt.Sub(b.clock.Now())
		assert.InDelta(t, float64(cleanupBackoff(try)), float64(wait), float64(time.Second))
		assert.LessOrEqual(t, wait, cleanupBackoffMax)

		b.runFileCleanup(context.Background())
		require.Equal(t, before+1, len(stub.deletedFiles()), "not again before its backoff")
		advance(b, wait)
	}
}

// One run makes at most cleanupBatch deletes: the rest waits for the next.
func TestCleanup_ARunIsBounded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	liftFilesPace(b)
	var many []FileCleanup
	for i := range cleanupBatch + 7 {
		many = append(many, FileCleanup{FileID: "file_" + strconv.Itoa(i)})
	}
	require.NoError(t, b.queueFileCleanups(many))

	done, _ := b.runFileCleanup(context.Background())
	assert.Equal(t, cleanupBatch, done)
	assert.Len(t, stub.deletedFiles(), cleanupBatch)
	assert.Len(t, pendingDeletes(t, b), 7)
	done, _ = b.runFileCleanup(context.Background())
	assert.Equal(t, 7, done)
	assert.Empty(t, pendingDeletes(t, b))
}

// A deleted photo whose upload could not be deleted is kept, soft-deleted
// and blank (S14), with its delete recorded; after a restart, the cleanup
// job of the bot started again deletes the upload, then the row.
func TestCleanup_APendingDeleteSurvivesARestart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	stub.failDeletes = true
	b, _ := historyTestBot(t, stub)
	_ = captureErrors(t)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	b.handleUpdate(context.Background(), nil, rv2Photo(10, "PHOTO-SECRET: my passport"))
	waitAllIdle(t, b)
	row := storedRow(t, b, customer.ID, "PHOTO-SECRET: my passport")
	require.Equal(t, []string{"file_stub"}, row.ImageFileIDs)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10))
	due := pendingDeletes(t, b)
	require.Len(t, due, 1, "the failed delete is recorded")
	assert.Equal(t, row.ID, due[0].MessageID)
	assert.True(t, due[0].KeptRow)
	stored, live := rowExists(t, b, row.ID)
	require.True(t, stored && !live, "the row is kept, soft-deleted, for its upload")

	// The process restarts: a new bot on the same database, the Files API
	// back.
	restarted, err := NewBot(context.Background(), b.db, b.config, b.clock, b.tgBot)
	require.NoError(t, err)
	useAnthropicStub(restarted, stub)
	liftFilesPace(restarted)
	stub.answerDeletes(false, false)
	advance(restarted, cleanupBackoffMin)
	done, failed := restarted.runFileCleanup(context.Background())

	assert.Equal(t, 1, done)
	assert.Zero(t, failed)
	assert.Equal(t, []string{"/v1/files/file_stub", "/v1/files/file_stub"}, stub.deletedFiles())
	assert.Empty(t, pendingDeletes(t, b))
	stored, _ = rowExists(t, b, row.ID)
	assert.False(t, stored, "the kept row is deleted for good once its upload is")
}

// A kept row with two uploads, one deleted at once and one not, is deleted
// for good only once the second is; the job never deletes a row that is
// not kept for its uploads.
func TestCleanup_AKeptRowGoesOnlyWithItsLastUpload(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	liftFilesPace(b)
	kept := b.createMessage(shopChat, customer.ID, customer.Username, "user", "", true)
	kept.ImageFileIDs, kept.TelegramMessageIDs = []string{"fa", "fb"}, []int{20, 21}
	require.NoError(t, b.storeMessage(&kept))
	require.NoError(t, b.db.Delete(&Message{}, kept.ID).Error)
	live := b.createMessage(shopChat, customer.ID, customer.Username, "user", "a live photo", true)
	live.ImageFileIDs = []string{"fc"}
	require.NoError(t, b.storeMessage(&live))
	require.NoError(t, b.queueFileCleanups([]FileCleanup{
		{FileID: "fa", MessageID: kept.ID, KeptRow: true},
		{FileID: "fc", MessageID: live.ID},
	}))

	b.runFileCleanup(context.Background())
	stored, _ := rowExists(t, b, kept.ID)
	assert.True(t, stored, "its other upload is still to delete")
	assert.Equal(t, []string{"fb"}, albumRow(t, b, kept.ID).ImageFileIDs, "the deleted upload left it")
	assert.Equal(t, []int{21}, albumRow(t, b, kept.ID).TelegramMessageIDs, "with its message")
	stored, alive := rowExists(t, b, live.ID)
	assert.True(t, stored && alive, "a row not kept for its uploads stays")

	require.NoError(t, b.queueFileCleanups([]FileCleanup{{FileID: "fb", MessageID: kept.ID, KeptRow: true}}))
	b.runFileCleanup(context.Background())
	stored, _ = rowExists(t, b, kept.ID)
	assert.False(t, stored, "it goes with its last upload")
}

// The Files API's rate limit (a 429) ends a run of the cleanup job at once:
// the delete it refused waits its backoff, the others the next run.
func TestCleanup_TheRateLimitEndsARun(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	stub.limitDeletes = true
	b, _ := historyTestBot(t, stub)
	liftFilesPace(b)
	_ = captureErrors(t)
	require.NoError(t, b.queueFileCleanups([]FileCleanup{{FileID: "f1"}, {FileID: "f2"}, {FileID: "f3"}}))

	done, failed := b.runFileCleanup(context.Background())

	assert.Zero(t, done)
	assert.Equal(t, 1, failed)
	assert.Len(t, stub.deletedFiles(), 1, "no delete after the 429")
	due := pendingDeletes(t, b)
	require.Len(t, due, 3)
	assert.Equal(t, 1, due[0].Attempts, "the refused one waits its backoff")
	assert.Zero(t, due[1].Attempts, "the others were not tried")
}
