package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"golang.org/x/time/rate"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// FileCleanup is a Files API upload the bot still has to delete: one whose
// delete failed (EXT-6), wherever it was asked for (a /clear_hard, a
// Business deletion, a compensation after an upload no message holds, a
// retention sweep, a reconcile), or one a retention sweep handed straight to
// the cleanup job. The job (runFileCleanup) deletes it, with backoff, until
// the Files API deletes it or answers that it is gone (a 404, which counts as
// deleted), on a context of its own. It is the durable record of the delete:
// a restart picks it up again.
//
// MessageID is the row that held the upload, 0 for none. Once the upload is
// gone it leaves that row (stripUploads), so no row keeps the id of an
// upload that is gone. KeptRow marks a row kept, soft-deleted and with its
// text gone, only for its uploads (S14, keepForFileCleanup): once it holds
// none, the job deletes it for good. idx_file_cleanups_kept is the rows
// kept so (blankOldKeptRows).
type FileCleanup struct {
	ID            uint      `gorm:"primaryKey"`
	BotID         uint      `gorm:"not null;uniqueIndex:idx_file_cleanup_upload,priority:1;index:idx_file_cleanup_due,priority:1"`
	FileID        string    `gorm:"not null;uniqueIndex:idx_file_cleanup_upload,priority:2;index"`
	MessageID     uint      `gorm:"not null;default:0;uniqueIndex:idx_file_cleanup_upload,priority:3;index;index:idx_file_cleanups_kept,where:kept_row"`
	KeptRow       bool      `gorm:"not null;default:false"`
	Attempts      int       `gorm:"not null;default:0"`
	NextAttemptAt time.Time `gorm:"index:idx_file_cleanup_due,priority:2"`
	CreatedAt     time.Time
}

// The cleanup job: how often it runs, how many deletes one run makes at
// most, and its backoff. A delete that fails is tried again a minute later,
// then after twice as long each time, up to six hours between tries: it is
// never given up (a file the bot uploaded stays the bot's to delete), but it
// costs at most four calls a day once the Files API keeps refusing it.
const (
	cleanupInterval   = time.Minute
	cleanupBatch      = 50
	cleanupBackoffMin = time.Minute
	cleanupBackoffMax = 6 * time.Hour
)

// filesCallTimeout bounds one call of a background job to the Files API.
const filesCallTimeout = 30 * time.Second

// backgroundFilesPace paces the Files API calls of the background jobs of
// every bot in the process (the cleanup job, the reconcile): four a second
// at most, under half the Files API's limit of about 500 a minute (Files
// API docs, "Rate limits"), so a backlog never crowds out the uploads and
// deletes of the conversations themselves.
var backgroundFilesPace = rate.NewLimiter(rate.Every(250*time.Millisecond), 1)

// cleanupBackoff is how long a delete that failed for the attempts-th time
// waits before its next try: cleanupBackoffMin doubled for each failure
// before, at most cleanupBackoffMax.
func cleanupBackoff(attempts int) time.Duration {
	wait := cleanupBackoffMin
	for i := 1; i < attempts && wait < cleanupBackoffMax; i++ {
		wait *= 2
	}
	return min(wait, cleanupBackoffMax)
}

// retryLater is the cleanup record of a delete of upload fileID, held by row
// (0 for none, kept for it when kept), that just failed once.
func (b *Bot) retryLater(fileID string, row uint, kept bool) FileCleanup {
	return FileCleanup{FileID: fileID, MessageID: row, KeptRow: kept, Attempts: 1,
		NextAttemptAt: wallUTC(b.clock.Now().Add(cleanupBackoff(1)))}
}

// queueFileCleanups stores cleanups, for the cleanup job, deletionChunk at a
// time. A delete already recorded for the same upload and row keeps its
// schedule; it becomes a kept row's if the new record says so.
func (b *Bot) queueFileCleanups(cleanups []FileCleanup) error {
	if len(cleanups) == 0 {
		return nil
	}
	for i := range cleanups {
		cleanups[i].BotID = b.botID
		if cleanups[i].NextAttemptAt.IsZero() {
			cleanups[i].NextAttemptAt = wallUTC(b.clock.Now())
		}
	}
	return b.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "bot_id"}, {Name: "file_id"}, {Name: "message_id"}},
		DoUpdates: clause.Assignments(map[string]any{"kept_row": gorm.Expr("file_cleanups.kept_row OR excluded.kept_row")}),
	}).CreateInBatches(&cleanups, deletionChunk/5).Error
}

// paceFilesCall waits for the background jobs' turn at the Files API
// (backgroundFilesPace, or the bot's own pace when set), or until ctx ends.
func (b *Bot) paceFilesCall(ctx context.Context) error {
	pace := b.filesPace
	if pace == nil {
		pace = backgroundFilesPace
	}
	return pace.Wait(ctx)
}

// runFileCleanup is one run of the cleanup job: it tries the deletes that
// are due, oldest due first, at most cleanupBatch of them, each on a context
// of its own bounded by filesCallTimeout (ctx ends the run, at shutdown). A
// delete that goes through, or finds the upload gone, finishes its record
// (fileGone); one that fails waits its backoff. A 429 from the Files API
// ends the run: the rest waits for the next one. It returns how many deletes
// it finished and how many failed.
func (b *Bot) runFileCleanup(ctx context.Context) (done, failed int) {
	var due []FileCleanup
	if err := b.db.Where("bot_id = ? AND next_attempt_at <= ?", b.botID, wallUTC(b.clock.Now())).
		Order("next_attempt_at, id").Limit(cleanupBatch).Find(&due).Error; err != nil {
		ErrorLogger.Printf("[%s] cleanup job: reading the deletes due: %v", b.config.ID, err)
		return 0, 0
	}
	for _, c := range due {
		if b.paceFilesCall(ctx) != nil {
			return done, failed
		}
		call, cancel := context.WithTimeout(ctx, filesCallTimeout)
		err := b.deleteFileFromAnthropic(call, c.FileID)
		cancel()
		if err == nil {
			err = b.fileGone(c)
		}
		if err == nil {
			done++
			continue
		}
		if ctx.Err() != nil {
			return done, failed // the bot is stopping: not the delete's failure
		}
		failed++
		b.cleanupFailed(c, err)
		if limited(err) {
			return done, failed
		}
	}
	return done, failed
}

// limited reports whether err is the Files API's 429: its rate limit.
func limited(err error) bool {
	var apiErr *anthropic.Error
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusTooManyRequests
}

// cleanupFailed records that the delete of c failed once more, with err, and
// schedules its next try (cleanupBackoff).
func (b *Bot) cleanupFailed(c FileCleanup, err error) {
	attempts := c.Attempts + 1
	next := wallUTC(b.clock.Now().Add(cleanupBackoff(attempts)))
	ErrorLogger.Printf("[%s] cleanup job: deleting file %s failed (attempt %d), next try at %s: %s",
		b.config.ID, c.FileID, attempts, next.Format(time.RFC3339), loggedError(err))
	if updErr := b.db.Model(&FileCleanup{}).Where("id = ?", c.ID).
		Updates(map[string]any{"attempts": attempts, "next_attempt_at": next}).Error; updErr != nil {
		ErrorLogger.Printf("[%s] cleanup job: scheduling the next delete of file %s: %v", b.config.ID, c.FileID, updErr)
	}
}

// fileGone finishes cleanup c once its upload is gone from the Files API:
// the upload leaves the row that held it, a row kept only for its uploads
// that holds none any more is deleted for good, and the record goes. A
// failure leaves the record, for the next run to finish.
func (b *Bot) fileGone(c FileCleanup) error {
	if c.MessageID != 0 {
		left, err := b.stripUploads(c.MessageID, map[string]bool{c.FileID: true})
		if err != nil {
			return fmt.Errorf("taking file %s out of row %d: %w", c.FileID, c.MessageID, err)
		}
		if c.KeptRow && left == 0 {
			if err := b.db.Unscoped().Where("id = ? AND deleted_at IS NOT NULL", c.MessageID).Delete(&Message{}).Error; err != nil {
				return fmt.Errorf("deleting kept row %d for good: %w", c.MessageID, err)
			}
			b.markErased()
			b.dropVideosOf([]uint{c.MessageID}, "its kept row was deleted for good") // gone as it was kept, unless that failed (A3)
		}
	}
	return b.db.Delete(&FileCleanup{}, c.ID).Error
}

// stripUploads takes the uploads gone out of row, deleted or not, with the
// messages they came in while those are kept aligned, their labels and
// those messages' notes (withoutImages), and returns how many uploads the
// row holds then (0 once it is gone for good): stripRow, on the row whatever
// its state, read with its JSON columns as read (readStored).
func (b *Bot) stripUploads(row uint, gone map[string]bool) (left int, err error) {
	now, stored, err := readStored(b.db.Unscoped().Where("id = ?", row).Limit(1))
	if err != nil {
		return 0, err
	}
	if len(now) == 0 {
		return 0, nil
	}
	left, _, stray, err := stripRow(b.db.Unscoped, now[0], stored[now[0].ID], func(fid string) bool { return gone[fid] },
		func() time.Time { return wallUTC(b.clock.Now()) })
	b.logStray(row, stray)
	return left, err
}

// stripRow takes the uploads drop names out of row as read, with the
// messages they came in while those are kept aligned, their labels, and the
// notes of the items it takes out of the list (withoutImages), and writes
// that only while each of the four lists, and the row's own message, is
// still as read: a compare-and-set, as an album's trim is (trimAlbumRow), so
// a deletion's trim, another strip, an item recorded, or labels or notes
// written meanwhile are never undone, and the notes it keeps are judged
// against the own message the row has as written (noteCounts falls back to
// it once the list is empty; scoped Task 4 r2 #1). stored is the lists as
// read (readStored), which it compares byte for byte (col IS ?; HC2-31). On
// a miss it reads the row again, with them, and strips that: trimAttempts
// tries at most, each miss another write that went through, and then it
// gives up (errAlbumRowContended), having written no copy it read. db is
// where it reads and writes:
// unscoped, any row; in the default scope, a live row only, so a row a
// /clear deleted meanwhile is neither read again nor written. cleaned is
// when the row's last upload went, if it does. It returns how many uploads
// the row holds then (0 once it is gone), whether it wrote, and what of a
// writer's bug the write dropped (stray), for the caller to log once. A strip of
// an album video item's sheet takes the item, and so its video, with it
// (withoutImages; m-1, accepted: video Task 6's decision 2).
func stripRow(db func() *gorm.DB, row Message, stored storedJSON, drop func(fileID string) bool,
	cleaned func() time.Time) (left int, stripped bool, stray strayMedia, err error) {
	for try := range trimAttempts {
		if try > 0 {
			now, read, err := readStored(db().Where("id = ?", row.ID).Limit(1))
			if err != nil {
				return 0, false, strayMedia{}, err
			}
			if len(now) == 0 {
				return 0, false, strayMedia{}, nil
			}
			row, stored = now[0], read[now[0].ID]
		}
		cut := row
		stripped, stray = withoutImages(&cut, func(fid string, _ int) bool { return drop(fid) })
		if !stripped {
			return len(row.ImageFileIDs), false, strayMedia{}, nil
		}
		columns := []string{"ImageFileIDs", "TelegramMessageIDs", "ImageLabels", "MediaNotes"}
		if len(cut.ImageFileIDs) == 0 {
			at := cleaned()
			cut.ImageFileIDs, cut.FilesCleanedAt = nil, &at
			columns = append(columns, "FilesCleanedAt")
		}
		result := db().Model(&Message{}).
			Where("id = ? AND image_file_ids IS ? AND telegram_message_ids IS ? AND image_labels IS ? "+
				"AND media_notes IS ? AND telegram_message_id IS ?",
				row.ID, stored.imageFileIDs, stored.telegramMessageIDs, stored.imageLabels, stored.mediaNotes,
				row.TelegramMessageID).
			Select(columns).
			Updates(&Message{ImageFileIDs: cut.ImageFileIDs, TelegramMessageIDs: cut.TelegramMessageIDs, ImageLabels: cut.ImageLabels,
				MediaNotes: cut.MediaNotes, FilesCleanedAt: cut.FilesCleanedAt})
		if result.Error != nil {
			return 0, false, strayMedia{}, result.Error
		}
		if result.RowsAffected > 0 {
			return len(cut.ImageFileIDs), true, stray, nil
		}
	}
	return 0, false, strayMedia{}, errAlbumRowContended
}
