package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"golang.org/x/time/rate"
	"gorm.io/gorm"
)

// fileNotFoundPrefixes are what the Files API puts before the ID of a file
// it no longer has, in its 404's message: "File not found: <id>" today, and
// "File `<id>` not found." in its docs (Files API, "Error handling").
var fileNotFoundPrefixes = []string{"File not found: ", "File `"}

// formatUploadFilename is the Files API name of an upload of bot botID's,
// of this install's (install, the database's marker: Install), for the
// photo of Telegram message tgMessageID in chat chatID, made with nonce
// (newUploadNonce): tg-<install>-<bot>-<chat>-<message>-<nonce>.<ext>. The
// reconcile takes only files named with this install's and this bot's
// prefix (uploadPrefix), each only on an open journal entry of exactly its
// name (journaledUploads), and reads the chat back from the name
// (uploadChat). The nonce makes the name the one upload's alone: another
// upload of the same photo (Telegram delivering it again, a copy of the
// database handling it too) is named apart, so no entry is ever another
// upload's (blind H-B1 r4 #1, #3; scoped r4 F6). Uploads named from round
// 2 to round 4 of H-B1 carry no nonce (<prefix><chat>-<message>.<ext>),
// and are still read so.
func formatUploadFilename(install string, botID uint, chatID int64, tgMessageID int, nonce, ext string) string {
	return fmt.Sprintf("%s%d-%d-%s.%s", uploadPrefix(install, botID), chatID, tgMessageID, nonce, ext)
}

// uploadNonceBytes is how many random bytes an upload's nonce holds: 16 hex
// digits (newUploadNonce).
const uploadNonceBytes = 8

// newUploadNonce is a fresh nonce for an upload's name
// (formatUploadFilename): uploadNonceBytes from crypto/rand, as lowercase
// hex.
func newUploadNonce() (string, error) {
	random := make([]byte, uploadNonceBytes)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("making the upload's nonce: %w", err)
	}
	return hex.EncodeToString(random), nil
}

// isUploadNonce reports whether s is an upload's nonce, as newUploadNonce
// makes them: 2 * uploadNonceBytes lowercase hex digits.
func isUploadNonce(s string) bool {
	if len(s) != 2*uploadNonceBytes {
		return false
	}
	return !strings.ContainsFunc(s, func(r rune) bool { return (r < '0' || r > '9') && (r < 'a' || r > 'f') })
}

// uploadPrefix is how every upload name of bot botID of install starts,
// with a nonce or without one. A name from before installs had a marker
// (tg-<bot>-<chat>-<message>) does not start so: its first field would have
// to be this install's marker, 16 hex digits, and its second this bot's ID.
func uploadPrefix(install string, botID uint) string {
	return fmt.Sprintf("tg-%s-%d-", install, botID)
}

// uploadExpiryMargin is how long before its uploads expire a row is sent
// without them (contentBlocksForMessage): a request that reads one may
// reach the Files API after it is gone.
const uploadExpiryMargin = time.Hour

// maxUploadExpiry is the latest expiry the Files API takes for an upload
// (expires_in_seconds: an hour to ninety days; Files API docs, "Upload
// File").
const maxUploadExpiry = 90 * 24 * time.Hour

// uploadExpiry is how long after its upload a file of the bot's expires, a
// backstop for an upload no row records that the reconcile cannot delete
// (ruling R-h): a day after the retention sweep would take the message
// holding it, retention_days + 1 days. With no retention (0) there is none;
// nor for 90 days or more, past what the Files API allows, as an upload
// expiring before its message is swept would leave the conversation without
// its image. So it is two to ninety days, within the Files API's range.
// ok is false for none.
func (b *Bot) uploadExpiry() (expiry time.Duration, ok bool) {
	days := b.config.retentionDays()
	expiry = time.Duration(days+1) * 24 * time.Hour
	if days == 0 || expiry > maxUploadExpiry {
		return 0, false
	}
	return expiry, true
}

// uploadsExpireAt is when uploads started at started expire at the latest
// (uploadExpiry), nil for none: recorded on their row (recordMediaRow).
func (b *Bot) uploadsExpireAt(started time.Time) *time.Time {
	expiry, ok := b.uploadExpiry()
	if !ok {
		return nil
	}
	at := wallUTC(started.Add(expiry))
	return &at
}

// uploadImageToAnthropic sends data to the Files API as filename, in one
// request: the SDK's retries never send it again (HC2-76: they would send
// the same name, and a second file could be stored under it, one no journal
// entry names), as uploadItemImage does that itself, under a name of its
// own; nothing else sends it again once the Files API may have taken it
// (upload_retry.go). opts are the call's own (uploadAnswer's watch). An
// answer that names no file fails it (errNoFileID).
func (b *Bot) uploadImageToAnthropic(ctx context.Context, data []byte, filename, contentType string, opts ...option.RequestOption) (string, error) {
	params := anthropic.FileUploadParams{File: anthropic.File(bytes.NewReader(data), filename, contentType)}
	if expiry, ok := b.uploadExpiry(); ok {
		params.ExpiresInSeconds = anthropic.Int(int64(expiry / time.Second))
	}
	resp, err := b.anthropicClient.Files.Upload(ctx, params, append(slices.Clip(opts), option.WithMaxRetries(0))...)
	if err != nil {
		return "", fmt.Errorf("anthropic files upload: %w", err)
	}
	if resp == nil || !strings.HasPrefix(resp.JSON.ID.Raw(), `"`) || resp.ID == "" {
		return "", fmt.Errorf("anthropic files upload: %w", errNoFileID)
	}
	return resp.ID, nil
}

// errNoFileID is an upload's 2xx answer that names no file: no body (null),
// or an id absent, empty, or not a JSON string (blind hc2h F1). The SDK's
// decoder reads an id of another type into the string loosely ({"id":5}
// reads "5", and its field counts as Valid), so the id's raw JSON is what
// tells: a JSON string's starts with its quote. An id is taken whatever its
// form otherwise: its format may change. Such an answer may follow a store,
// so it is a failed attempt like any other (uploadItemImage): its entry
// stays open for the reconcile, and nothing records the id.
var errNoFileID = errors.New("the answer names no file id")

func (b *Bot) deleteFileFromAnthropic(ctx context.Context, fileID string) error {
	_, err := b.anthropicClient.Files.Delete(ctx, fileID, anthropic.FileDeleteParams{})
	if err == nil {
		return nil
	}
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		return nil
	}
	return fmt.Errorf("anthropic files delete %s: %w", fileID, err)
}

// inlineFilesPace paces the Files API deletes the bots of the process make
// inline, outside the background jobs: a /clear_hard's, a Business
// deletion's, an album trim's and a compensation's (L7). Four a second,
// eight at once, shared by every bot of the process: with the background
// jobs' pace (backgroundFilesPace) the process stays near eight a second,
// about 480 a minute, under the Files API's limit of about 500 a minute.
// Process-wide by ruling 9.2: one tenant's mass delete can use it up, and
// another bot's inline deletes meanwhile go to the cleanup job instead.
var inlineFilesPace = rate.NewLimiter(rate.Every(250*time.Millisecond), 8)

// inlineFilesWait bounds how long one batch of inline deletes waits for its
// turns at the pace: a delete whose turn would come later, and every one
// after it in the batch, is handed to the cleanup job instead (FileCleanup),
// which makes it at its own pace, a minute on at the latest.
const inlineFilesWait = 5 * time.Second

// inlineDeletes is one batch of inline Files API deletes: the pace it waits
// on and the deadline its waits end by. Spent once a delete's turn would
// come past that, or the batch's context ended: every later delete of the
// batch is handed to the cleanup job.
type inlineDeletes struct {
	pace     *rate.Limiter
	deadline time.Time
	spent    bool
}

// inlineBatch starts a batch of inline deletes, on the process's pace, or
// the bot's own (inlinePace, inlineWait: fields so tests can use their own).
func (b *Bot) inlineBatch() *inlineDeletes {
	pace, wait := b.inlinePace, b.inlineWait
	if pace == nil {
		pace = inlineFilesPace
	}
	if wait <= 0 {
		wait = inlineFilesWait
	}
	return &inlineDeletes{pace: pace, deadline: time.Now().Add(wait)}
}

// turn waits for the next delete's turn at the pace, and reports whether
// that delete goes now: false, for it and every later one of the batch,
// once its turn would come past the batch's deadline or ctx ended.
func (d *inlineDeletes) turn(ctx context.Context) bool {
	if d.spent || ctx.Value(filesQueuedKey{}) != nil {
		d.spent = true
		return false
	}
	now := time.Now()
	r := d.pace.ReserveN(now, 1)
	wait := r.DelayFrom(now)
	if !r.OK() || now.Add(wait).After(d.deadline) {
		r.CancelAt(now)
		d.spent = true
		return false
	}
	if wait == 0 {
		return true
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		r.Cancel()
		d.spent = true
		return false
	}
}

// queuedCleanup is the cleanup record of a delete of upload fileID, held by
// row (0 for none, kept for it when kept), that an inline batch handed to
// the cleanup job untried (inlineDeletes): due now, no attempt made.
func queuedCleanup(fileID string, row uint, kept bool) FileCleanup {
	return FileCleanup{FileID: fileID, MessageID: row, KeptRow: kept}
}

// compensatingDelete deletes Files API uploads that no message will hold:
// row's (0 for none: no row names them), which they then leave
// (forgetUploads), so it keeps no id of an upload that is gone. A row's
// videos go with them (A3): its media message was refused, its media
// with it.
//
// The deletes run detached from ctx, which a /clear may have cancelled with
// the photo's turn, under a bounded timeout of their own, at the inline
// pace (inlineDeletes). A delete that fails is logged with its file id
// only, and recorded for the cleanup job to try again (FileCleanup,
// EXT-6), which takes it out of row once done; one past the pace's wait is
// recorded for the job untried.
// The journal entries of the uploads deleted, or recorded so, close
// (closeJournal): one whose record failed too stays open, for the
// reconcile, and the bot lets it go (takeJournal).
func (b *Bot) compensatingDelete(ctx context.Context, row uint, fileIDs []string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), compensatingDeleteTimeout)
	defer cancel()
	var later []FileCleanup
	gone := make(map[string]bool, len(fileIDs))
	settled := make([]string, 0, len(fileIDs))
	batch, queued := b.inlineBatch(), 0
	for _, fid := range fileIDs {
		if !batch.turn(ctx) {
			later = append(later, queuedCleanup(fid, row, false))
			queued++
			continue
		}
		if err := b.deleteFileFromAnthropic(ctx, fid); err != nil {
			ErrorLogger.Printf("[%s] compensating delete for %s failed, to be retried: %s", b.config.ID, fid, loggedError(err))
			later = append(later, b.retryLater(fid, row, false))
			continue
		}
		gone[fid] = true
		settled = append(settled, fid)
	}
	logQueued(b.config.ID, queued)
	if b.recordCleanups(later) == nil { // logged: a compensation has no one to tell
		for _, c := range later {
			settled = append(settled, c.FileID)
		}
	}
	b.closeJournal(settled)
	b.takeJournal(fileIDs) // those whose delete and record both failed: their entries are the reconcile's now
	b.forgetUploads(row, gone)
	if row != 0 {
		b.dropVideosOf([]uint{row}, "its media message was refused")
	}
}

// forgetUploads takes the uploads gone, deleted from the Files API or found
// already gone there, out of row (0: none), soft-deleted or not, so no row
// keeps the id of an upload that is gone (stripUploads; H-A carry). A
// failure is logged: the row then keeps ids of uploads that are gone, which
// a request reading it heals (selfHeal).
func (b *Bot) forgetUploads(row uint, gone map[string]bool) {
	if row == 0 || len(gone) == 0 {
		return
	}
	if _, err := b.stripUploads(row, gone); err != nil {
		ErrorLogger.Printf("[%s] taking %d deleted upload(s) out of row %d: %v", b.config.ID, len(gone), row, err)
	}
}

// recordCleanupAttempts is how many times recordCleanups tries to store a
// batch of cleanups, recordCleanupPause apart (scoped H-B1 M4).
const (
	recordCleanupAttempts = 3
	recordCleanupPause    = 50 * time.Millisecond
)

// recordCleanups stores the deletes that failed for the cleanup job, trying
// again, recordCleanupAttempts times in all, when the store fails. It
// returns the last failure, logged with their count: those deletes are then
// recorded nowhere. A row deleted for good that keeps their uploads is owed
// a delete for good by its caller, which the tidy tick tries again every
// minute (deleteForGood, HC2-55). A compensating delete that names no row
// (compensatingDelete(ctx, 0, ...)) is of uploads held by no row: one an
// open upload journal entry still names (an upload whose outcome the bot
// never recorded) is left to the reconcile (takeJournal), which deletes
// only those; an album's photos a trim took out, whose entries closed as
// the album was recorded (unless that close failed), are deleted by
// nothing but their expiry, if they have one. One that names its row (a
// photo, a video's sheet or a sticker the bot does not get to answer:
// answerMedia, dropStickerSheet) leaves that row the ids whose delete and
// record both failed, as forgetUploads takes off only those deleted, for a
// later sweep or clear of the row to delete.
func (b *Bot) recordCleanups(later []FileCleanup) error {
	var err error
	for attempt := range recordCleanupAttempts {
		if attempt > 0 {
			time.Sleep(recordCleanupPause)
		}
		if err = b.queueFileCleanups(later); err == nil {
			return nil
		}
	}
	ErrorLogger.Printf("[%s] recording %d failed upload delete(s) for the cleanup job: %v", b.config.ID, len(later), err)
	return err
}

// undeleted are the Files API uploads a deletion could not delete yet, by
// their file ids: pending, whose delete failed, recorded for the cleanup
// job, which tries it again later; queued, handed to the job untried, past
// the inline pace's wait (inlineDeletes); lost, whose record could not be
// stored either (recordCleanups).
//
// unblanked marks rows kept for their uploads whose blanking failed
// (keepForFileCleanup), left to the blanking retries.
type undeleted struct {
	pending, queued, lost []string
	unblanked             bool
}

// with is u and more together.
func (u undeleted) with(more undeleted) undeleted {
	return undeleted{pending: append(u.pending, more.pending...), queued: append(u.queued, more.queued...),
		lost: append(u.lost, more.lost...), unblanked: u.unblanked || more.unblanked}
}

// logQueued logs that an inline batch handed n deletes to the cleanup job,
// past the inline pace's wait; nothing for none.
func logQueued(botID string, n int) {
	if n > 0 {
		InfoLogger.Printf("[%s] %d Files API delete(s) handed to the cleanup job: past the inline pace's wait", botID, n)
	}
}

// compensatingDeleteTimeout bounds the deletes of one compensation.
const compensatingDeleteTimeout = 30 * time.Second

// extractMissingFileID is the Files API file a failed request's 404 says is
// gone (parseMissingFileIDFromBody), requested the file IDs the request
// names; "" for any other failure, and for a 404 that names no file (the
// model's).
func extractMissingFileID(err error, requested []string) string {
	if err == nil {
		return ""
	}
	var apiErr *anthropic.Error
	if !errors.As(err, &apiErr) {
		return ""
	}
	if apiErr.StatusCode != http.StatusNotFound {
		return ""
	}
	return parseMissingFileIDFromBody(apiErr.RawJSON(), requested)
}

// apiErrorBody is what the self-heal reads of a failed request's body: the
// Anthropic API's error object, its type and its message (API docs, "Error
// shapes": {"type":"error","error":{"type":...,"message":...},...}).
type apiErrorBody struct {
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// parseMissingFileIDFromBody is the file a 404's body raw says is gone. Only
// the API's own not-found error says so (blind H-B1 r4 #4): raw is its error
// JSON, of type not_found_error, and its message names the file: the first
// of the request's own files (requested) the message names, a whole ID,
// whatever the sentence around it (scoped H-B1 r3, blind r2 #4: the Files
// API's "File not found: <id>", its docs' "File `<id>` not found."); or,
// failing that, an ID either sentence names, a file the request does not
// hold. "" for any other body: one that is not that JSON, another type, a
// message that names no file (an ID elsewhere in the body, as a gateway
// echoing the request would put it, is not read).
func parseMissingFileIDFromBody(raw string, requested []string) string {
	var body apiErrorBody
	if json.Unmarshal([]byte(raw), &body) != nil || body.Error.Type != "not_found_error" {
		return ""
	}
	message := body.Error.Message
	notID := func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_'
	}
	for _, token := range strings.FieldsFunc(message, notID) {
		if slices.Contains(requested, token) {
			return token
		}
	}
	for _, prefix := range fileNotFoundPrefixes {
		if _, rest, found := strings.Cut(message, prefix); found {
			if end := strings.IndexFunc(rest, notID); end != 0 {
				if end < 0 {
					return rest
				}
				return rest[:end]
			}
		}
	}
	return ""
}

// requestedFiles is the Files API file IDs the image blocks of messages
// name.
func requestedFiles(messages []anthropic.BetaMessageParam) []string {
	var ids []string
	for _, m := range messages {
		if m.OfUser == nil {
			continue
		}
		for _, block := range m.OfUser.Content {
			if image := block.OfImage; image != nil && image.Source.OfFile != nil {
				ids = append(ids, image.Source.OfFile.FileID)
			}
		}
	}
	return ids
}

// hardDeleteScope permanently deletes the rows matching query that the
// clear reaches (clearReach), rows soft-deleted before included, with their
// Files API files. The rows are soft-deleted first, then their files
// deleted, then the rows hard-deleted (deleteForGood). It returns the files
// that could not be deleted yet (undeleted). A row kept for an upload whose
// cleanup record could not be stored (undeleted.lost) is owed a delete for
// good in its conversation, which the tidy tick records (payHardPart,
// HC2-55).
func (b *Bot) hardDeleteScope(ctx context.Context, reach clearReach, query string, args ...interface{}) (pending undeleted, err error) {
	scope := func() *gorm.DB { return reach.rows(b.db.Where(query, args...)) }
	var rows []Message
	if err := scope().Unscoped().Find(&rows).Error; err != nil {
		return undeleted{}, fmt.Errorf("scan rows: %w", err)
	}
	if len(rows) == 0 {
		return undeleted{}, nil
	}
	if err := scope().Delete(&Message{}).Error; err != nil {
		return undeleted{}, fmt.Errorf("soft delete: %w", err)
	}
	pending, err = b.deleteForGood(ctx, rows)
	if len(pending.lost) > 0 {
		for _, row := range rows {
			b.owe(row.conv(), owedDelete, rowsHolding([]Message{row}, pending.lost), owedWrite{hard: true})
		}
	}
	if err != nil {
		return pending, fmt.Errorf("hard delete: %w", err)
	}
	return pending, nil
}

// deleteForGood deletes rows, already soft-deleted, for good with the Files
// API uploads they hold, by their ids, deletionChunk at a time: any number of
// them can be. Their deletes are one inline batch, at the inline pace
// (inlineDeletes). A row whose uploads could not all be deleted stays
// soft-deleted, so their file ids are not lost, and loses its text
// (keepForFileCleanup); the deletes that failed, and those past the pace's
// wait, are recorded for the cleanup job, which deletes the row once its
// uploads are gone (FileCleanup). It returns the files whose deletes are
// pending or queued so, or lost when even their record could not be
// stored: the row then keeps their ids all the same, and its caller owes
// it a delete for good, whose payment the tidy tick tries every minute
// until the records are stored (payHardPart; HC2-55: the debt is kept in
// memory, so a restart before then leaves the row for a later sweep or
// clear to find).
//
// The rows' videos go too, whatever becomes of their uploads (A3): a row
// kept for its uploads is a deleted message all the same. That is best
// effort: a video that stays is logged and left to the sweep, and never
// fails or holds up the rows' deletion (A4).
func (b *Bot) deleteForGood(ctx context.Context, rows []Message) (u undeleted, err error) {
	var ids, kept []uint
	var later []FileCleanup
	var failedAll, queuedAll []string
	batch := b.inlineBatch()
	b.dropVideosOf(idsOfRows(rows), "their messages were deleted for good")
	for _, row := range rows {
		failed, queued := b.deleteRowFiles(ctx, row, batch)
		if len(failed)+len(queued) == 0 {
			ids = append(ids, row.ID)
			continue
		}
		kept = append(kept, row.ID)
		failedAll, queuedAll = append(failedAll, failed...), append(queuedAll, queued...)
		gone := make(map[string]bool, len(row.ImageFileIDs))
		for _, fid := range row.ImageFileIDs {
			gone[fid] = true
		}
		for _, fid := range failed {
			later = append(later, b.retryLater(fid, row.ID, true))
			delete(gone, fid)
		}
		for _, fid := range queued {
			later = append(later, queuedCleanup(fid, row.ID, true))
			delete(gone, fid)
		}
		b.forgetUploads(row.ID, gone) // the kept row holds only the uploads still to delete
	}
	logQueued(b.config.ID, len(queuedAll))
	if b.recordCleanups(later) != nil {
		u.lost = append(failedAll, queuedAll...)
	} else {
		u.pending, u.queued = failedAll, queuedAll
	}
	u.unblanked = !b.keepForFileCleanup(kept)
	defer b.markErased()
	if err := deleteRowsByID(ids, func(chunk []uint) error {
		return b.db.Unscoped().Where("id IN ?", chunk).Delete(&Message{}).Error
	}); err != nil {
		return u, &purgeError{ids: ids, err: err}
	}
	return u, nil
}

// purgeError is deleteForGood's failure to delete rows for good, their
// uploads gone: the ids of those rows.
type purgeError struct {
	ids []uint
	err error
}

func (e *purgeError) Error() string { return e.err.Error() }
func (e *purgeError) Unwrap() error { return e.err }

// filesQueuedKey marks a context whose inline Files API deletes are all
// handed to the cleanup job untried (queuedFiles).
type filesQueuedKey struct{}

// queuedFiles is ctx, its inline Files API deletes handed to the cleanup job
// untried, as past the inline pace's wait: for a write owed again on the
// tidy tick (payDebts), which a hung Files API must never hold up.
func queuedFiles(ctx context.Context) context.Context {
	return context.WithValue(ctx, filesQueuedKey{}, true)
}

// keepForFileCleanup is what becomes of rows deleted for good whose Files
// API uploads could not all be deleted (S14): each stays soft-deleted, so no
// conversation loads it, with the uploads' file ids, until the cleanup job
// has deleted them and then deletes the row (FileCleanup), or a /clear_hard
// of its conversation, which finds soft-deleted rows too, does. It keeps
// only what that needs (blind H-B1 #3): its id, its uploads' ids, its bot
// and conversation (bot_id, chat_id, business_connection_id, thread_id:
// the reconcile finds its uploads by its chat, unrecordedUploads), its
// stamps and flags. What else made it a message goes at once, as the rest
// of a deleted message does (D4): its text, its sender (ID, username and
// role), its sticker, its images' labels, its media notes, and the Telegram
// messages it stood for or answered.
// Its sender's record then counts it as no message of theirs (pruneUsers).
// A blanking that fails is logged, and its rows go into the database's set
// of blankings to try again (blankRetries), which the next tidy tick of any
// bot of this process sharing the database blanks by id, within the minute,
// and every tick after until that goes through (reblankFailed; blind H-B1
// r5b #1, scoped r5b F-A, F-D). That set is kept in memory only: a process
// that stops first leaves the row to the next start's pass
// (blankOldKeptRows), which finds a row by its kept_row cleanup, if that
// record was stored, or else to the retention sweep; with retention_days 0
// there is none (sweepRetention), and the row keeps its text until a
// /clear_hard of its conversation (hardDeleteScope; blind hc2h). The
// failure also marks the database (keptBlankFailed), and the next sweep
// tick of a bot of this process runs that pass again, from the first
// (maintain; scoped H-B1 r5 F1, blind r5 #1, r5b F-C).
//
// It reports whether the blanking went through.
func (b *Bot) keepForFileCleanup(ids []uint) bool {
	if err := deleteRowsByID(ids, func(chunk []uint) error {
		return b.db.Unscoped().Model(&Message{}).Where("id IN ?", chunk).Updates(keptRowBlank()).Error
	}); err != nil {
		ErrorLogger.Printf("[%s] blanking %d deleted message row(s) kept for their uploads: %v", b.config.ID, len(ids), err)
		b.keptBlankFailed().Store(true)
		b.blankRetries().add(ids)
		return false
	}
	if len(ids) > 0 {
		b.markErased()
	}
	return true
}

// keptRowBlank is what a row kept for its uploads loses (keepForFileCleanup):
// its images' labels, its media notes and its record of frame lookups too.
// It keeps the uploads' ids (image_file_ids) for the cleanup.
func keptRowBlank() map[string]any {
	return map[string]any{
		"text": "", "username": "", "user_id": 0, "user_role": "",
		"sticker_file_id": "", "sticker_png_file": "", "sticker_emoji": "",
		"telegram_message_id": 0, "telegram_message_ids": nil, "answers_telegram_id": 0, "stood_down_by": 0,
		"image_labels": nil, "media_notes": nil, "lookup_note": nil,
	}
}

// keptRowNotBlank is a row that keeps anything keptRowBlank takes: a NULL
// counts as blank.
const keptRowNotBlank = `COALESCE(text, '') != '' OR COALESCE(username, '') != '' OR COALESCE(user_id, 0) != 0 OR COALESCE(user_role, '') != ''
	OR COALESCE(sticker_file_id, '') != '' OR COALESCE(sticker_png_file, '') != '' OR COALESCE(sticker_emoji, '') != ''
	OR COALESCE(telegram_message_id, 0) != 0 OR telegram_message_ids IS NOT NULL OR COALESCE(answers_telegram_id, 0) != 0
	OR COALESCE(stood_down_by, 0) != 0 OR image_labels IS NOT NULL OR media_notes IS NOT NULL OR COALESCE(lookup_note, '') != ''`

// oldKeptRowsChunk selects the IDs of chunkRows (its second argument) of
// the rows blankOldKeptRows blanks, in order, after row ID its first: it
// reads the cleanups that keep a row through their partial index
// (idx_file_cleanups_kept) from that ID on, and each one's row by its ID,
// so a chunk reads its own rows and those it skips, never those before it.
// A row kept with several uploads is selected once for each.
const oldKeptRowsChunk = `SELECT messages.id FROM file_cleanups CROSS JOIN messages ON messages.id = file_cleanups.message_id
	WHERE file_cleanups.kept_row AND file_cleanups.message_id > ? AND messages.deleted_at IS NOT NULL
	AND (` + keptRowNotBlank + `) ORDER BY file_cleanups.message_id LIMIT ?`

// blankOldKeptRows blanks, as the bot's background jobs start, the rows
// kept for their uploads before such rows were blanked (scoped H-B1 r2
// F10), any bot's, as keepForFileCleanup blanks them: a row deleted, with
// a pending cleanup that keeps it, that still holds anything personal. It
// reads only those rows, through the partial index of the cleanups that
// keep a row (idx_file_cleanups_kept), and writes none already blank;
// chunkRows a statement, and chunkRowsPerRun a run (inChunks), each chunk
// going on after the last one's rows (keptCursor). more reports that rows
// may be left, for the next run (maintain), as after a failure. Every
// start runs it, and so does the next sweep tick after a row's blanking
// failed as it was kept (keptBlankFailed).
func (b *Bot) blankOldKeptRows() (more bool) {
	blanked, more, err := inChunks(func() ([]uint, error) {
		var ids []uint
		err := b.db.Raw(oldKeptRowsChunk, b.keptCursor, chunkRows).Scan(&ids).Error
		return ids, err
	}, func(ids []uint) error {
		if err := b.db.Unscoped().Model(&Message{}).Where("id IN ?", ids).Updates(keptRowBlank()).Error; err != nil {
			return err
		}
		b.keptCursor = ids[len(ids)-1]
		return nil
	})
	if blanked > 0 {
		b.markErased()
		InfoLogger.Printf("[%s] %d row(s) kept for their uploads blanked, as rows kept now are", b.config.ID, blanked)
	}
	if err != nil {
		ErrorLogger.Printf("[%s] blanking the rows kept for their uploads before they were blanked: %v", b.config.ID, err)
		return true
	}
	return more
}

// blankRetriesDBs holds, per database (its *sql.DB), the rows whose
// blanking failed as they were kept (keepForFileCleanup), by id, until a
// tidy tick of a bot of this process sharing the database blanks them
// (reblankFailed). In memory only: a process that ends first leaves them
// to the blanking pass of the next start, for those a kept_row cleanup
// names, or to the retention sweep (with retention_days 0, none: to a
// /clear_hard of their conversation, as keepForFileCleanup says).
var blankRetriesDBs sync.Map

// blankRetries is a set of rows to blank again, by id; guarded by mu, a
// leaf.
type blankRetries struct {
	mu  sync.Mutex
	ids map[uint]bool
}

// blankRetries is the bot's database's set of rows to blank again.
func (b *Bot) blankRetries() *blankRetries {
	return ofDB[blankRetries](&blankRetriesDBs, b.db)
}

// add puts ids into r.
func (r *blankRetries) add(ids []uint) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ids == nil {
		r.ids = make(map[uint]bool)
	}
	for _, id := range ids {
		r.ids[id] = true
	}
}

// pending is r's ids.
func (r *blankRetries) pending() []uint {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(maps.Keys(r.ids))
}

// drop takes ids out of r.
func (r *blankRetries) drop(ids []uint) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range ids {
		delete(r.ids, id)
	}
}

// reblankFailed blanks, by id and unscoped, the rows of the database whose
// blanking failed as they were kept (blankRetries), deletionChunk at a
// time, and drops from the set the ids of each chunk blanked: blank now,
// or gone. A chunk that fails stays, for the next tick.
func (b *Bot) reblankFailed() {
	retries := b.blankRetries()
	for chunk := range slices.Chunk(retries.pending(), deletionChunk) {
		if err := b.db.Unscoped().Model(&Message{}).Where("id IN ?", chunk).Updates(keptRowBlank()).Error; err != nil {
			ErrorLogger.Printf("[%s] blanking again %d row(s) kept for their uploads: %v", b.config.ID, len(chunk), err)
			continue
		}
		retries.drop(chunk)
		b.markErased()
		InfoLogger.Printf("[%s] %d row(s) kept for their uploads blanked again", b.config.ID, len(chunk))
	}
}

// keptBlankFailedDBs holds, per database (its *sql.DB), whether the blanking
// of a row kept for its uploads failed as it was kept (keepForFileCleanup)
// since a maintenance loop of this process last took the mark: one for all
// the bots sharing it, the steward's sweeps of the bots not run here
// included, as the pass that blanks them goes over any bot's kept rows.
var keptBlankFailedDBs sync.Map

// keptBlankFailed is the bot's database's mark that a kept row's blanking
// failed (keptBlankFailedDBs).
func (b *Bot) keptBlankFailed() *atomic.Bool {
	return ofDB[atomic.Bool](&keptBlankFailedDBs, b.db)
}

// deleteRowFiles deletes the Files API uploads row holds, in batch, and
// returns those whose delete failed, and those past the batch's wait at the
// inline pace, not tried (queued).
func (b *Bot) deleteRowFiles(ctx context.Context, row Message, batch *inlineDeletes) (failed, queued []string) {
	for _, fid := range row.ImageFileIDs {
		if !batch.turn(ctx) {
			queued = append(queued, fid)
			continue
		}
		if err := b.deleteFileFromAnthropic(ctx, fid); err != nil {
			ErrorLogger.Printf("[%s] anthropic delete %s (row %d), to be retried: %s", b.config.ID, fid, row.ID, loggedError(err))
			failed = append(failed, fid)
		}
	}
	return failed, queued
}

// markFilesPendingCleanup takes the uploads deadFileIDs, which the Files API
// no longer has (selfHeal), out of conversation k's live rows, the messages
// of the images with them while those are kept aligned (R2), their labels
// and those messages' notes (withoutImages), and returns how many rows it
// wrote. Each row is written as stripRow writes it: only these columns,
// only while the row is live (a Save of the copy read would bring back a
// row a /clear deleted since, its upsert, or insert it again after a
// /clear_hard), and only while it is as read, a compare-and-set, so a
// Business deletion's trim that lands between the read and the write is
// never undone (scoped r3 I-1): the deleted item's upload and message stay
// out of the row. A row it cannot strip (one that keeps changing under it,
// trimAttempts misses, or whose write fails) is left as it is, its dead
// upload with it: the failure is logged by its row, and the pass goes on to
// the next row (blind r4 Minor 1). A read of the rows that fails is logged
// too. Each failure is logged here once, and the errors are returned
// joined, or nil: a request that reads such a row later heals it again.
func (b *Bot) markFilesPendingCleanup(ctx context.Context, k convKey, deadFileIDs []string) (int, error) {
	if len(deadFileIDs) == 0 {
		return 0, nil
	}
	deadSet := make(map[string]struct{}, len(deadFileIDs))
	for _, id := range deadFileIDs {
		deadSet[id] = struct{}{}
	}
	scope, args := b.convScope(k)
	rows, stored, err := readStored(b.db.WithContext(ctx).Where(scope, args...).
		Where("image_file_ids IS NOT NULL"))
	if err != nil {
		err = fmt.Errorf("scan rows for cleanup: %w", err)
		ErrorLogger.Printf("[%s] mark files pending cleanup: %v", b.config.ID, err)
		return 0, err
	}
	now := time.Now()
	live := func() *gorm.DB { return b.db.WithContext(ctx) }
	updated := 0
	var errs []error
	for _, row := range rows {
		_, stripped, stray, err := stripRow(live, row, stored[row.ID], func(fid string) bool { _, dead := deadSet[fid]; return dead }, func() time.Time { return now })
		b.logStray(row.ID, stray)
		if err != nil {
			ErrorLogger.Printf("[%s] stripping dead uploads from message row %d: %v", b.config.ID, row.ID, err)
			errs = append(errs, fmt.Errorf("update row %d: %w", row.ID, err))
			continue
		}
		if stripped {
			updated++
		}
	}
	return updated, errors.Join(errs...)
}
