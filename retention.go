package main

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"gorm.io/gorm"
)

// Retention (B1-2): each bot keeps a message retention_days days at most
// (90 by default; 0 keeps every message for good). An hourly sweep deletes,
// for good, every row of the bot's stamped before that (sweepRetention),
// whatever it is: a user's message, a reply, a notice, the business owner's
// message, an aside row, a row a /clear deleted softly, a row stored before
// rows carried their conversation (a NULL connection). It goes by the rows'
// age: a row is swept once both its creation (CreatedAt, set as it is
// stored, by the bot's clock) and its stamp (Message.Timestamp) are older
// than the period. The stamp alone is no age: it orders the conversation,
// and a message placed before others that joined after it (mediaSlot) is
// stamped right after the message before its slot (replyStamp), in a quiet
// chat months before it was sent (blind HB1 #2). Either is UTC, or the zone
// of the time it was stored in, which the comparison reads (julianday).
//
// What is linked to a swept row goes with it, or is left, so:
//
//   - its Files API uploads are handed to the cleanup job (FileCleanup),
//     which deletes them, and then the row: until then the row is kept,
//     soft-deleted, with its text gone, holding only their ids, as a row
//     kept for its uploads is (S14);
//   - a row already kept for its uploads (one a cleanup of its names) is not
//     swept again: the cleanup job finishes it;
//   - a user record goes once its user has no message left (user decision
//     D8, pruneUsers), unless it is more than a plain user's;
//   - in-memory state (a clear's cutoffs and marks, tombstones, the owner's
//     last hand reply in a conversation) holds no message content, and ends
//     on its own (tombstones) or with the process.
//
// Memory follows the database: a swept message leaves every conversation's
// memory, in the same step for each chunk, after its row is soft-deleted, so
// no reload brings it back. A turn that already read it goes on and files
// its reply, as a turn does whose context the window trimmed: its reply is
// new, and kept, and answers what it answered, those swept included, which
// are gone with their rows. A turn that reads memory after the sweep, or a
// waiting batch's flush, finds what is left: one left with nothing to answer
// ends silently, as when a /clear took its messages (I2). The sweep never
// restores, re-answers or re-marks anything: it only deletes, and a reply
// swept before its question never makes the question unanswered (its row
// is marked answered).

// The sweep runs every sweepInterval, a minute after the bot starts, and
// deletes at most sweepChunks chunks of sweepChunk rows a run; a run that
// stops at that bound has the next one sooner (sweepCatchUp), until it has
// caught up.
const (
	sweepInterval = time.Hour
	sweepCatchUp  = time.Minute
	sweepChunk    = deletionChunk
	sweepChunks   = 20
)

// maxStampOffset is the furthest a stamp's zone is ahead of UTC (UTC+14):
// a row's stamp, as text, is at most that far past the UTC time it names.
const maxStampOffset = 14 * time.Hour

// sweepRetention is one run of the retention sweep: it deletes the bot's
// rows older than its retention period, sweepChunk at a time, at most
// sweepChunks chunks (sweepRows). It returns how many it swept, and whether
// it stopped at its bound with more to sweep. Nothing is swept while the
// host's clock is not known to be right (clockTrusted): more is then set
// while no Telegram time is known yet, so the next run comes soon.
func (b *Bot) sweepRetention(ctx context.Context) (swept int, more bool) {
	days := b.config.retentionDays()
	if days == 0 {
		return 0, false
	}
	if trusted, waiting := b.clockTrusted(); !trusted {
		return 0, waiting // a clock not known to be right deletes nothing (blind H-B1 #7)
	}
	cutoff := wallUTC(b.clock.Now()).AddDate(0, 0, -days)
	for range sweepChunks {
		if ctx.Err() != nil {
			return swept, true
		}
		rows, err := b.expiredRows(cutoff, sweepChunk)
		if err != nil {
			ErrorLogger.Printf("[%s] retention sweep: reading the rows older than %d days: %v", b.config.ID, days, err)
			return swept, false
		}
		if len(rows) == 0 {
			break
		}
		b.sweepRows(rows)
		swept += len(rows)
		if len(rows) < sweepChunk {
			break
		}
	}
	more = swept == sweepChunk*sweepChunks
	if swept > 0 {
		InfoLogger.Printf("[%s] retention sweep: %d message row(s) older than %d days deleted", b.config.ID, swept, days)
	}
	b.pruneUsers()
	return swept, more
}

// pruneInterval is how often, at most, a bot's users are pruned
// (pruneUsers): its sweep runs a minute apart while it catches up, and the
// prune reads every plain user of the bot's (scoped H-B1 r2 F9). A record
// made or changed within it is kept too.
const pruneInterval = time.Hour

// pruneSchedule is when a bot's users were last pruned: a monotonic
// reading, set once one was. Guarded by mu.
type pruneSchedule struct {
	mu   sync.Mutex
	at   time.Duration
	done bool
}

// due reports whether a prune is due at monotonic reading now, and notes
// one made then when it is.
func (p *pruneSchedule) due(now time.Duration) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done && now-p.at < pruneInterval {
		return false
	}
	p.at, p.done = now, true
	return true
}

// pruneUsers deletes, for good, the records of the bot's plain users who
// have no message left (user decision D8), as a retention run ends, at most
// once every pruneInterval (b.prunes; a bot with none prunes at each run).
// A record counts as a plain user's when it is not the owner's (is_owner)
// and its role is "user", the role a user's record is made with; a message
// of theirs is any row of the bot's with their ID as its sender (user_id),
// deleted or not: a row a /clear deleted softly, an aside row; not a row
// kept for its uploads, which keeps no sender (keepForFileCleanup). Kept
// are the owner, an admin, a user of any other role, a user a rate-limit
// ban holds now (rate limits live in the bot's memory only), and a record
// made or changed (a promotion) within pruneInterval, by the bot's clock:
// its user's first message may be on its way to its row. The delete checks
// all of that (prunable) again, and the bans as they are then, so nothing
// that lands between its read and its delete (a role change, as
// promoteUserToAdmin makes, which only tests call today; a message; a ban)
// is lost. A user deleted so is made again, as a plain user, by their next
// message (getOrCreateUser).
func (b *Bot) pruneUsers() {
	if b.prunes != nil && !b.prunes.due(b.monotonic()) {
		return
	}
	role, err := b.getRoleByName("user")
	if err != nil {
		ErrorLogger.Printf("[%s] retention sweep: reading the user role: %v", b.config.ID, err)
		return
	}
	settled := b.clock.Now().Add(-pruneInterval)
	var plain []User
	if err := b.prunable(b.db.Unscoped().Where("bot_id = ?", b.botID), role.ID, settled).Find(&plain).Error; err != nil {
		ErrorLogger.Printf("[%s] retention sweep: reading the users with no message left: %v", b.config.ID, err)
		return
	}
	ids := make([]uint, 0, len(plain))
	for _, u := range plain {
		ids = append(ids, u.ID)
	}
	var pruned int64
	err = deleteRowsByID(ids, func(chunk []uint) error {
		query := b.prunable(b.db.Unscoped().Where("id IN ?", chunk), role.ID, settled)
		if banned := b.bannedIDs(); len(banned) > 0 {
			query = query.Where("telegram_id NOT IN ?", banned)
		}
		result := query.Delete(&User{})
		pruned += result.RowsAffected
		return result.Error
	})
	if err != nil {
		ErrorLogger.Printf("[%s] retention sweep: deleting %d user record(s) with no message left: %v", b.config.ID, len(ids), err)
	}
	if pruned > 0 {
		b.markErased()
		InfoLogger.Printf("[%s] retention sweep: %d user record(s) with no message left deleted", b.config.ID, pruned)
	}
}

// prunable is query narrowed to the records the prune may delete: a plain
// user's (not the owner's, of role roleID) made and last changed before
// settled, whose user has no message left.
func (b *Bot) prunable(query *gorm.DB, roleID uint, settled time.Time) *gorm.DB {
	return query.Where("is_owner = ? AND role_id = ?", false, roleID).
		Where("julianday(created_at) < julianday(?) AND julianday(updated_at) < julianday(?)", settled, settled).
		Where(noMessageLeft)
}

// bannedIDs is the Telegram IDs of the users a rate-limit ban holds now.
func (b *Bot) bannedIDs() []int64 {
	banned := b.bannedUsers()
	ids := make([]int64, 0, len(banned))
	for id := range banned {
		ids = append(ids, id)
	}
	return ids
}

// noMessageLeft is a users row whose user has no row in messages of its
// bot's, looked up by the index on the sender: without it SQLite picks the
// one on the bot, and reads every row of the bot's for each user.
const noMessageLeft = `NOT EXISTS (SELECT 1 FROM messages INDEXED BY idx_messages_user_id
	WHERE messages.user_id = users.telegram_id AND messages.bot_id = users.bot_id)`

// bannedUsers is the users a rate-limit ban holds now.
func (b *Bot) bannedUsers() map[int64]bool {
	b.userLimitersMu.Lock()
	defer b.userLimitersMu.Unlock()
	now := b.clock.Now()
	banned := make(map[int64]bool)
	for id, limiter := range b.userLimiters {
		if now.Before(limiter.banUntil) {
			banned[id] = true
		}
	}
	return banned
}

// expiredRows is up to n of the bot's rows, deleted or not, created and
// stamped before cutoff, oldest stamp first, but no row kept for uploads
// the cleanup job is deleting (a kept row's FileCleanup names it). The text
// bound, widened by maxStampOffset, has the query search a range of the
// index on (bot_id, timestamp), in its order, so it reads only rows stamped
// before the bound, and sorts none (scoped H-B1 M3, blind #6); julianday
// compares the instants, whatever zone each was written in. A row with no
// creation time (none should have one) goes by its stamp alone.
func (b *Bot) expiredRows(cutoff time.Time, n int) ([]Message, error) {
	var rows []Message
	err := b.expiredQuery(cutoff).Limit(n).Find(&rows).Error
	return rows, err
}

// expiredQuery is the query of expiredRows, unbounded.
func (b *Bot) expiredQuery(cutoff time.Time) *gorm.DB {
	return b.db.Unscoped().Model(&Message{}).
		Where("bot_id = ? AND timestamp < ? AND julianday(timestamp) < julianday(?)", b.botID, cutoff.Add(maxStampOffset), cutoff).
		Where("julianday(COALESCE(created_at, timestamp)) < julianday(?)", cutoff).
		Where("NOT EXISTS (SELECT 1 FROM file_cleanups WHERE file_cleanups.message_id = messages.id AND file_cleanups.kept_row)").
		Order("timestamp")
}

// sweepRows deletes rows, a chunk the sweep found expired: soft first, so no
// reload brings them back; then out of memory (sweepFromMemory); then the
// rows with uploads are kept, blank, their uploads handed to the cleanup job
// (which deletes them, then the row), and the others deleted for good. No
// lock is held across a database call.
func (b *Bot) sweepRows(rows []Message) {
	ids := make([]uint, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	if err := deleteRowsByID(ids, func(chunk []uint) error {
		return b.db.Where("id IN ?", chunk).Delete(&Message{}).Error
	}); err != nil {
		ErrorLogger.Printf("[%s] retention sweep: deleting %d row(s): %v", b.config.ID, len(ids), err)
		return
	}
	b.sweepFromMemory(rows)
	b.dropVideosOf(ids, "the retention sweep deleted their messages") // A3, A6: those kept for their uploads too
	var gone, kept []uint
	var later []FileCleanup
	for _, row := range rows {
		if len(row.ImageFileIDs) == 0 {
			gone = append(gone, row.ID)
			continue
		}
		kept = append(kept, row.ID)
		for _, fid := range row.ImageFileIDs {
			later = append(later, FileCleanup{FileID: fid, MessageID: row.ID, KeptRow: true})
		}
	}
	if err := b.queueFileCleanups(later); err != nil {
		// The rows stay soft-deleted with their uploads' ids: the next
		// sweep finds them again.
		ErrorLogger.Printf("[%s] retention sweep: handing %d upload(s) to the cleanup job: %v", b.config.ID, len(later), err)
	}
	b.keepForFileCleanup(kept)
	if err := deleteRowsByID(gone, func(chunk []uint) error {
		return b.db.Unscoped().Where("id IN ?", chunk).Delete(&Message{}).Error
	}); err != nil {
		ErrorLogger.Printf("[%s] retention sweep: deleting %d row(s) for good: %v", b.config.ID, len(gone), err)
	}
	b.markErased()
}

// sweepFromMemory takes swept rows out of the memory of each conversation
// that holds them, under chatMemoriesMu, nothing else: a turn or a batch
// that holds them goes on with what is left (see above).
func (b *Bot) sweepFromMemory(rows []Message) {
	byConv := make(map[convKey]map[uint]bool)
	for _, row := range rows {
		k := row.conv()
		if byConv[k] == nil {
			byConv[k] = make(map[uint]bool)
		}
		byConv[k][row.ID] = true
	}
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	for k, swept := range byConv {
		if mem := b.chatMemories[k]; mem != nil {
			mem.Messages = slices.DeleteFunc(mem.Messages, func(m Message) bool { return swept[m.ID] })
		}
	}
}

// firstSweepCountCap is the most rows the first-sweep count counts
// (logFirstSweep): past it, the log says "at least" so many, so the count
// never holds the database's only connection long, whatever the backlog
// (scoped H-B1 r2 F9).
const firstSweepCountCap = 100000

// countExpired is how many of the bot's rows its retention sweep would
// delete now (expiredQuery), counted up to limit at most, -1 when they
// cannot be counted (logged).
func (b *Bot) countExpired(limit int) int64 {
	days := b.config.retentionDays()
	if days == 0 {
		return 0
	}
	var n int64
	expired := b.expiredQuery(wallUTC(b.clock.Now()).AddDate(0, 0, -days)).Select("messages.id").Limit(limit)
	if err := b.db.Table("(?) AS expired", expired).Count(&n).Error; err != nil {
		ErrorLogger.Printf("[%s] retention: counting the rows older than %d days: %v", b.config.ID, days, err)
		return -1
	}
	return n
}

// logFirstSweep logs, as the bot's background jobs start, how many message
// rows its first retention sweep will delete: a count, nothing of them, up
// to firstSweepCountCap (b.firstSweepCap where set), "at least" past it.
func (b *Bot) logFirstSweep() {
	days := b.config.retentionDays()
	if days == 0 {
		return
	}
	limit := firstSweepCountCap
	if b.firstSweepCap > 0 {
		limit = b.firstSweepCap
	}
	n := b.countExpired(limit)
	count := fmt.Sprint(n)
	if n >= int64(limit) {
		count = "at least " + count
	}
	InfoLogger.Printf("[%s] retention: the first sweep will delete %s message row(s) older than %d days (at most %d a run, a run a minute until done)",
		b.config.ID, count, days, sweepChunk*sweepChunks)
}
