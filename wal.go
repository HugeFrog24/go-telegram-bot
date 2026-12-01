package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"gorm.io/gorm"
)

// Secure delete (openDB) zeroes what a statement deletes in the database
// file, but the write-ahead log keeps the frames written while the text was
// live until it is overwritten, which a quiet database may never do (scoped
// H-B1 r2 F3, blind r2 #3). So whatever deletes rows for good or blanks
// them marks the database erased (markErased): the retention sweep, the
// user prune, a deletion for good (a /clear_hard, a Business deletion), the
// blanking of a row kept for its uploads, the cleanup job finishing one, a
// notice that never went out (dropNotice), an edit's new text over the old,
// every delete of upload journal entries, whose names carry a chat and a
// message; and within a minute the tidy loop truncates the log
// (checkpointErased), at most once a tick for all the bots sharing the
// database (blind H-B1 r5 #3). The tick truncates the log whenever it
// holds anything, marked or not (scoped H-B1 r4 F4, F7): the mark is a
// process's own, so another process's erasure (one that shut down while
// this one read, its own truncation busy), and a path that marks nothing
// (a user's username changed), leave the log at the next tick too, or, once
// an unmarked try found another connection reading, unmarkedPauseTicks on
// (a long-lived reader elsewhere: a backup or replication tool, a sqlite3
// shell). The mark lives in memory only, so a process that ended
// uncleanly within that minute (killed, crashed, its power cut) leaves the
// text in the log: the next one truncates it as it opens the database
// (initDB), before any bot starts (blind H-B1 r3 #4). The log is also kept to journalSizeLimit after each checkpoint, and
// truncated, then the database closed, which checkpoints and removes the
// log, at shutdown (closeDB).

// journalSizeLimit is the most the write-ahead log keeps of its size once a
// checkpoint has reset it (PRAGMA journal_size_limit): 4 MiB, about what
// SQLite's own checkpoints let it grow to (a thousand pages of 4 KiB).
const journalSizeLimit = 4 << 20

// dbBusyTimeout is how long, in milliseconds, a statement waits for a lock
// another connection holds (the DSN's _busy_timeout).
const dbBusyTimeout = 5000

// checkpointWait is how long the truncating checkpoint waits for the
// readers of other connections (another process's) at most: it holds the
// bot's only connection meanwhile, and one that cannot finish is tried
// again a tick later.
const checkpointWait = 250 * time.Millisecond

// erasedDBs holds, per database (its *sql.DB), whether rows were deleted
// for good or blanked since its log was last truncated: one for all the
// bots sharing it.
var erasedDBs sync.Map

// walErased is the bot's database's erased mark (erasedDBs).
func (b *Bot) walErased() *atomic.Bool {
	return erasedMark(b.db)
}

// erasedMark is db's erased mark (erasedDBs).
func erasedMark(db *gorm.DB) *atomic.Bool {
	return ofDB[atomic.Bool](&erasedDBs, db)
}

// ofDB is db's value in m, a map keyed by each database's *sql.DB, so one
// for all the bots sharing it, made zero on its first use; a zero one, kept
// nowhere, for a db with no database.
func ofDB[T any](m *sync.Map, db *gorm.DB) *T {
	sqlDB, err := db.DB()
	if err != nil {
		return new(T)
	}
	value, _ := m.LoadOrStore(sqlDB, new(T))
	return value.(*T)
}

// markErased marks the bot's database erased: rows were just deleted for
// good or blanked, and their text may be in its log.
func (b *Bot) markErased() {
	b.walErased().Store(true)
}

// unmarkedPauseTicks is how many ticks the tries of a log that holds
// frames but is not marked erased pause after one found another
// connection reading (busy): ten minutes in production. A marked one is
// still tried every tick.
const unmarkedPauseTicks = 10

// logTruncations holds, per database (its *sql.DB), its ticks' tries to
// truncate its log (logTruncation): one for all the bots sharing it.
var logTruncations sync.Map

// logTruncation is when the maintenance ticks of the bots sharing a
// database last tried to truncate its log, and by which bot's tick, so
// they try once a tick between them (blind H-B1 r5 #3, scoped r5 F4): the
// bot whose tick tried last tries at each of its ticks, and another only
// once a tick has gone by since the last try ended (that bot stopped, or
// its tick is late). pausedTo is until when the unmarked tries wait, after
// one found another connection reading.
type logTruncation struct {
	mu       sync.Mutex
	by       weak.Pointer[Bot]
	at       time.Time
	pausedTo time.Time
}

// take reports whether b's tick, at now, its ticks every apart, tries the
// truncation, and notes it as the last try when it does.
func (l *logTruncation) take(b *Bot, now time.Time, every time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	me := weak.Make(b)
	if !l.at.IsZero() && l.by != me && now.Sub(l.at) < every {
		return false
	}
	l.by, l.at = me, now
	return true
}

// tried notes that the try take let through ended at now.
func (l *logTruncation) tried(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.at = now
}

// paused reports whether the unmarked tries wait at now.
func (l *logTruncation) paused(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return now.Before(l.pausedTo)
}

// pause has the unmarked tries wait until until.
func (l *logTruncation) pause(until time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pausedTo = until
}

// checkpointErased is the tidy tick's truncation of the bot's
// database's log: PRAGMA wal_checkpoint(TRUNCATE), waiting checkpointWait
// at most for other connections' readers, whenever the log holds anything
// (logHoldsFrames) or the database was marked erased, once a tick for all
// the bots sharing it (logTruncation). One that cannot finish (busy), or
// fails, is tried again at the next tick: a marked one keeps its mark (and
// one that fails never unmarks an erasure marked while it ran), and
// its busy wait is logged; after an unmarked one that was busy (logged,
// once for the pause), the unmarked tries pause unmarkedPauseTicks.
func (b *Bot) checkpointErased() {
	every := b.jobs.withDefaults().tidy
	tries := ofDB[logTruncation](&logTruncations, b.db)
	now := time.Now()
	if !tries.take(b, now, every) {
		return // another bot's tick tried within a tick
	}
	erased := b.walErased()
	marked := erased.Swap(false)
	if !marked && (tries.paused(now) || !logHoldsFrames(b.db)) {
		return
	}
	busy, err := truncateLog(b.db)
	tries.tried(time.Now())
	switch {
	case err != nil:
		if marked { // never false: an erasure marked while it ran keeps its mark (blind H-B1 r5b #2)
			erased.Store(true)
		}
		ErrorLogger.Printf("[%s] truncating the database's log: %v; tried again in a minute", b.config.ID, err)
	case busy && marked:
		erased.Store(true)
		InfoLogger.Printf("[%s] the database's log could not be truncated yet (another connection reads it); tried again in a minute", b.config.ID)
	case busy:
		pause := unmarkedPauseTicks * every
		tries.pause(now.Add(pause))
		InfoLogger.Printf("[%s] the database's log could not be truncated (another connection reads it: another process, a backup tool, a sqlite3 shell): "+
			"what it holds that was not marked erased waits %v for the next try; an erasure is still tried every minute", b.config.ID, pause)
	}
}

// logHoldsFrames reports whether db's write-ahead log (its main database's
// file, "-wal" added) exists and is not empty; false for a database in
// memory, which has none, and when the file cannot be told.
func logHoldsFrames(db *gorm.DB) bool {
	var databases []struct {
		Seq  int
		Name string
		File string
	}
	if err := db.Raw("PRAGMA database_list").Scan(&databases).Error; err != nil {
		return false
	}
	for _, d := range databases {
		if d.Name == "main" && d.File != "" {
			info, err := os.Stat(d.File + "-wal")
			return err == nil && info.Size() > 0
		}
	}
	return false
}

// truncateLog truncates db's log: PRAGMA wal_checkpoint(TRUNCATE), waiting
// checkpointWait at most for other connections' readers, and for its own
// connection as long as db's context lets it. busy reports that it could
// not finish, as another connection reads.
func truncateLog(db *gorm.DB) (busy bool, err error) {
	var blocked, frames, done int
	err = db.Connection(func(conn *gorm.DB) error {
		if err := conn.Exec(fmt.Sprintf("PRAGMA busy_timeout = %d", checkpointWait.Milliseconds())).Error; err != nil {
			return err
		}
		defer conn.Exec(fmt.Sprintf("PRAGMA busy_timeout = %d", dbBusyTimeout))
		return conn.Raw("PRAGMA wal_checkpoint(TRUNCATE)").Row().Scan(&blocked, &frames, &done)
	})
	return blocked != 0, err
}

// truncateAtStart truncates db's log once, as the process opens it (initDB),
// before any bot starts: what a process that ended uncleanly erased within
// its last minute is still in it. One that cannot finish yet leaves db
// marked erased (erasedMark), for the first maintenance tick.
func truncateAtStart(db *gorm.DB) {
	busy, err := truncateLog(db)
	switch {
	case err != nil:
		ErrorLogger.Printf("truncating the database's log at start: %v; tried again in a minute", err)
	case busy:
		InfoLogger.Printf("the database's log could not be truncated at start (another connection reads it); tried again in a minute")
	default:
		return
	}
	erasedMark(db).Store(true)
}

// closeWait bounds closeDB's truncation of the log, its wait for its
// connection included.
const closeWait = time.Second

// closeDB closes db, once nothing uses it any more (main, at shutdown),
// truncating its log first, within closeWait (best effort: one that cannot
// finish is logged): SQLite then checkpoints its log and removes it, as
// the last connection to it closes.
func closeDB(db *gorm.DB) {
	ctx, cancel := context.WithTimeout(context.Background(), closeWait)
	defer cancel()
	if busy, err := truncateLog(db.WithContext(ctx)); err != nil || busy {
		InfoLogger.Printf("closing the database: its log could not be truncated first (busy %v, %v)", busy, err)
	}
	sqlDB, err := db.DB()
	if err == nil {
		err = sqlDB.Close()
	}
	if err != nil {
		ErrorLogger.Printf("closing the database: %v", err)
	}
}

// onConnect is a connector of the driver gorm's SQLite dialector registers
// ("sqlite3") that runs pragmas on every connection it opens: settings the
// DSN cannot carry (journalSizeLimit), kept on a connection the pool opens
// anew.
type onConnect struct {
	driver  driver.Driver
	dsn     string
	pragmas []string
}

// sqliteConnector is an onConnect for dsn, running pragmas.
func sqliteConnector(dsn string, pragmas ...string) (driver.Connector, error) {
	probe, err := sql.Open("sqlite3", "") // opens no connection
	if err != nil {
		return nil, err
	}
	defer func() { _ = probe.Close() }()
	return &onConnect{driver: probe.Driver(), dsn: dsn, pragmas: pragmas}, nil
}

func (c *onConnect) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	exec, ok := conn.(driver.ExecerContext)
	if !ok {
		_ = conn.Close()
		return nil, errors.New("the SQLite driver's connection runs no statement")
	}
	for _, pragma := range c.pragmas {
		if _, err := exec.ExecContext(ctx, pragma, nil); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("%s: %w", pragma, err)
		}
	}
	return conn, nil
}

func (c *onConnect) Driver() driver.Driver { return c.driver }
