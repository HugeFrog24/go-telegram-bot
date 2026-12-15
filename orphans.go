package main

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Retention covers every bot whose rows the database holds, not only those
// this process runs (scoped H-B1 M7, blind #5). One running bot, the first
// to run its retention sweep (the steward), also sweeps, after its own and
// in the same runs, the bots this process does not run, each by the first
// of these that holds (user decision D9, retentionFor):
//
//  1. a bot this process runs sweeps its own rows (sweepRetention);
//  2. a bot last seen within seenElsewhere (BotModel.LastSeenAt, which
//     every running bot refreshes: heartbeat) is run by another process on
//     the same database, which sweeps it: it is left alone;
//  3. a bot whose config here does not pass validation is left alone, as
//     nothing says what it would keep (held);
//  4. a bot whose config here is inactive is swept at that config's own
//     retention_days, range-checked as an active one's (out of range: held);
//     0 keeps its every message and user record;
//  5. a bot with no config here is swept at the default 90 days
//     (defaultRetentionDays), but only once it has not been seen for more
//     than absentBeforeSwept: one never seen (no LastSeenAt) is seen now,
//     the steward recording it, which starts that count.
//
// And while a config file cannot be read at all, no bot this process does
// not run has its rows swept, nor is one first seen: it may be that one's.
// A swept bot's users are pruned as any bot's (pruneUsers). Its uploads go
// to the cleanup job as anyone's, but only a bot running with its own API
// key can delete them: they wait, recorded, until that bot runs again.
// Before the first sweep of each such bot the steward logs, once a
// process, which bot it sweeps, why, at what retention, and how many of
// its uploads wait.
//
// Whatever a bot's verdict by those rules, and while a config file cannot
// be read too, the steward also runs the video sweep of each bot no
// process runs (rules 1 and 2 alone, a bot configured here whose start
// failed for good counting as not run here: videosUnrun), and of each bot the
// video store names that no row does: a bot's videos go at their own
// expiry (retention_hours), not its retention_days (ruling R1), and a
// directory in the store of a bot no bot record names (a database reset)
// goes once no live video holds it (sweepOrphanVideos).
//
// The absence test goes by the earlier of the steward's clock and
// Telegram's time (earlierNow), and the stamps it reads and writes, a
// running bot's (heartbeat) and its own first sight of one (seeFirst), by
// the later (laterNow); it sweeps only once Telegram's time is known, and
// sweeps no bot's rows, nor records a first sight, while its clock is more
// than clockAheadBound ahead of it (clockAhead), though the video sweeps
// still run, by the earlier clock (sweepOrphanBots). So neither a host clock
// jumped either way nor a Telegram time forged ahead makes a bot look
// absent: either only keeps a bot longer.
type orphanSweep struct {
	running    map[string]bool // the identifiers of the configs this process runs
	held       map[string]bool // those of the configs it found and leaves alone
	inactive   map[string]int  // those of the inactive configs it found, with their retention_days
	unreadable bool            // a config file could not be read

	// failed holds the identifiers of the configs this process runs whose
	// bot failed to start for good (startFailed): main's goroutines record
	// them, the steward's reads them, under failedMu, a leaf.
	failedMu sync.Mutex
	failed   map[string]bool

	steward atomic.Pointer[Bot]
	// logged holds the bots the steward logged as not run here, prunes
	// when it last pruned each one's users, and tombstonesAfter where each
	// one's tombstones' sweep goes on (videoTombstoneAfter, for its next
	// stand-in); only the steward's goroutine uses them.
	logged          map[uint]bool
	prunes          map[uint]*pruneSchedule
	tombstonesAfter map[uint]uint64
	// unreadableLogged is whether the steward logged, once, that a config
	// file could not be read: that it sweeps the rows of no bot this
	// process does not run, while their videos still go at their own
	// expiry (sweepOrphanBots).
	unreadableLogged bool
}

const (
	// seenElsewhere is how recently a bot must have been seen for the
	// steward to leave it to the process that runs it: a few of its
	// heartbeats (heartbeatInterval).
	seenElsewhere = 3 * time.Hour
	// absentBeforeSwept is how long a bot with no config must have gone
	// unseen before the steward sweeps it.
	absentBeforeSwept = 30 * 24 * time.Hour
)

// newOrphanSweep is the sweep of the bots a process running configs does
// not run, with the configs it found and does not run.
func newOrphanSweep(configs []BotConfig, notRun configsNotRun) *orphanSweep {
	o := &orphanSweep{running: make(map[string]bool), held: notRun.held, inactive: notRun.inactive,
		unreadable: notRun.unreadable, failed: make(map[string]bool), logged: make(map[uint]bool), prunes: make(map[uint]*pruneSchedule),
		tombstonesAfter: make(map[uint]uint64)}
	for _, c := range configs {
		o.running[c.ID] = true
	}
	if o.held == nil {
		o.held = make(map[string]bool)
	}
	if o.inactive == nil {
		o.inactive = make(map[string]int)
	}
	return o
}

// claim reports whether b is the steward: the first bot to ask is.
func (o *orphanSweep) claim(b *Bot) bool {
	return o.steward.CompareAndSwap(nil, b) || o.steward.Load() == b
}

// orphanBot is a bot of the database's: its ID, the identifier its bot
// record gives it ("" for none, or no record), when it was last seen (nil
// for never, or no record), and whether it has a bot record at all.
type orphanBot struct {
	id         uint
	identifier string
	lastSeen   *time.Time
	recorded   bool
}

// botsWithRows is every bot ID the database's messages or users name, each
// read off its index (a skip scan, a lookup a bot), with what its bot
// record says of it.
func (b *Bot) botsWithRows() ([]orphanBot, error) {
	ids, err := b.botIDsIn("messages", "users")
	if err != nil {
		return nil, err
	}
	return b.botsOf(ids)
}

// botIDsIn is every bot ID the tables name in their bot_id, each read off
// its index (a skip scan, a lookup a bot), soft-deleted rows included.
func (b *Bot) botIDsIn(tables ...string) ([]uint, error) {
	var ids []uint
	for _, table := range tables {
		var found []uint
		query := fmt.Sprintf(`WITH RECURSIVE ids(id) AS (SELECT MIN(bot_id) FROM %[1]s
			UNION ALL SELECT (SELECT MIN(bot_id) FROM %[1]s WHERE bot_id > ids.id) FROM ids WHERE ids.id IS NOT NULL)
			SELECT id FROM ids WHERE id IS NOT NULL`, table)
		if err := b.db.Raw(query).Scan(&found).Error; err != nil {
			return nil, err
		}
		ids = append(ids, found...)
	}
	return ids, nil
}

// botsOf is the bots ids, sorted and once each, with what their bot
// records say of them.
func (b *Bot) botsOf(ids []uint) ([]orphanBot, error) {
	slices.Sort(ids)
	ids = slices.Compact(ids)
	var models []BotModel
	if err := b.db.Unscoped().Where("id IN ?", ids).Find(&models).Error; err != nil {
		return nil, err
	}
	bots := make([]orphanBot, 0, len(ids))
	for _, id := range ids {
		bot := orphanBot{id: id}
		if at := slices.IndexFunc(models, func(m BotModel) bool { return m.ID == id }); at >= 0 {
			bot.identifier, bot.lastSeen, bot.recorded = models[at].Identifier, models[at].LastSeenAt, true
		}
		bots = append(bots, bot)
	}
	return bots, nil
}

// unrun reports whether no process runs bot, as far as the steward can
// tell at now: no config this process runs names it, and it was not seen
// within seenElsewhere (rules 1 and 2).
func (o *orphanSweep) unrun(bot orphanBot, now time.Time) bool {
	return !o.runsHere(bot) && !seenWithin(bot, now)
}

// videosUnrun is unrun for the video pass (sweepOrphanVideos, R1), which
// goes by this alone: a bot configured here whose start failed for good
// (startFailed) counts as not run here too, as it is never retried and no
// sweep of its own runs (blind r2 #4b); one another process runs is still
// seen within seenElsewhere. Its rows keep unrun's rule. A bot whose
// Telegram init is still being tried is not marked, so it counts as run
// here: nothing of it is swept until it starts and sweeps its own.
func (o *orphanSweep) videosUnrun(bot orphanBot, now time.Time) bool {
	return (!o.runsHere(bot) || o.failedToStart(bot.identifier)) && !seenWithin(bot, now)
}

// runsHere reports whether a config this process runs names bot.
func (o *orphanSweep) runsHere(bot orphanBot) bool {
	return bot.identifier != "" && o.running[bot.identifier]
}

// seenWithin reports whether bot was seen within seenElsewhere of now.
func seenWithin(bot orphanBot, now time.Time) bool {
	return bot.lastSeen != nil && now.Sub(*bot.lastSeen) < seenElsewhere
}

// startFailed records that the bot of the config this process runs with
// identifier id failed to start for good (processBots.newBot), and so never
// runs here (videosUnrun): never one whose Telegram init is still being
// tried, nor one whose start the process's stop ended. Any goroutine may
// call it.
func (o *orphanSweep) startFailed(id string) {
	o.failedMu.Lock()
	defer o.failedMu.Unlock()
	o.failed[id] = true
}

// failedToStart reports whether the bot of the config with identifier id
// failed to start here (startFailed).
func (o *orphanSweep) failedToStart(id string) bool {
	o.failedMu.Lock()
	defer o.failedMu.Unlock()
	return o.failed[id]
}

// orphanVerdict is what the steward does with a bot not run here
// (retentionFor): leave it alone, sweep it at days, or record that it was
// first seen now.
type orphanVerdict struct {
	sweep     bool
	days      int
	why       string // why it is swept, for the log
	firstSeen bool
}

// retentionFor is what the steward does now with bot, which this process
// does not run, by the rules above (orphanSweep), 1 to 5 in order.
func (o *orphanSweep) retentionFor(bot orphanBot, now time.Time) orphanVerdict {
	named := bot.identifier != ""
	switch days, inactive := o.inactive[bot.identifier]; {
	case !o.unrun(bot, now):
		return orphanVerdict{} // this process runs it, or another one does
	case named && o.held[bot.identifier]:
		return orphanVerdict{}
	case named && inactive:
		return orphanVerdict{sweep: days > 0, days: days, why: "its config here is inactive"}
	case bot.lastSeen == nil:
		return orphanVerdict{firstSeen: true}
	case now.Sub(*bot.lastSeen) > absentBeforeSwept:
		return orphanVerdict{sweep: true, days: defaultRetentionDays,
			why: fmt.Sprintf("no config here names it, and it was last seen %d days ago", int(now.Sub(*bot.lastSeen)/(24*time.Hour)))}
	}
	return orphanVerdict{}
}

// sweepOrphanBots is the steward's run of the retention sweep for the bots
// this process does not run (orphanSweep), after its own, with its clock:
// each such bot's rows older than its retention, within a run's bound a
// bot (its open journal entries go at their own DropAfter, any bot's, with
// the stale journal drop's: dropStaleJournal), and each such bot's video
// sweep when no process runs it (sweepOrphanVideos). While a config file
// cannot be read, no row goes and no first sight is recorded (it may be
// that file's bot), but the video sweeps still run: they need no config,
// a video going at its own expiry (R1; scoped r2 I-2, blind r2 #4a). So
// too while the host clock is ahead of Telegram's time by more than
// clockAheadBound: no row goes and no first sight is recorded, but the
// video sweeps run, by the earlier clock, so no video goes early (HC2-45).
// Nothing runs before Telegram's time is known. Which bots may hold
// videos it reads once a run (readVideoHolders), for every stand-in it
// makes. It reports whether one stopped at its bound with more to sweep.
func (b *Bot) sweepOrphanBots(ctx context.Context) (more bool) {
	o := b.orphans
	if o.unreadable && !o.unreadableLogged {
		o.unreadableLogged = true
		InfoLogger.Printf("[%s] retention: a config file could not be read, so no bot this process does not run has its rows swept; "+
			"their videos still go at their own expiry", b.config.ID)
	}
	ahead, known := b.clockAhead()
	if !known {
		return false // logged by the steward's own sweep (clockTrusted), unless its retention_days is 0
	}
	rows := !o.unreadable && ahead <= clockAheadBound // the host clock ahead: logged likewise
	bots, err := b.botsWithRows()
	if err != nil {
		ErrorLogger.Printf("[%s] retention: reading which bots the database holds: %v", b.config.ID, err)
		return false
	}
	held := b.readVideoHolders()
	earlier, _ := b.earlierNow()
	later, _ := b.laterNow()
	now, seen := wallUTC(earlier), wallUTC(later)
	for _, bot := range bots {
		if ctx.Err() != nil {
			return true
		}
		if rows && b.sweepOrphanRows(ctx, bot, now, seen, held) {
			more = true
		}
		if o.videosUnrun(bot, now) {
			b.sweepOrphanVideos(bot, held) // R1: each video at its own expiry, whatever the verdict
		}
	}
	return b.sweepVideoOnlyBots(ctx, bots, held, now) || more
}

// sweepOrphanRows carries out the steward's verdict on bot's rows
// (retentionFor), bot not run here, at now: its first sight recorded at
// seen, or its rows swept (sweepRetention), by a stand-in that may hold
// videos as held says. It reports whether that sweep stopped at its bound
// with more to sweep.
func (b *Bot) sweepOrphanRows(ctx context.Context, bot orphanBot, now, seen time.Time, held *videoHolders) (more bool) {
	o := b.orphans
	verdict := o.retentionFor(bot, now)
	if verdict.firstSeen {
		b.seeFirst(bot, seen)
	}
	if !verdict.sweep {
		return false
	}
	orphan := b.orphan(bot, verdict.days)
	orphan.videosKept.Store(held.holds(bot.id))
	orphan.prunes = o.prunesOf(bot.id)
	o.logOrphan(orphan, verdict)
	_, more = orphan.sweepRetention(ctx)
	return more
}

// sweepVideoOnlyBots is sweepOrphanVideos for each bot the video store
// names, by its records (tombstones too) or its directories (storeBotIDs),
// as the run read them (held), that withRows, the bots the database's rows
// name, does not: a bot whose rows have all gone, or one no record names
// any more, as a database reset leaves its directory. It reports whether
// ctx ended first.
func (b *Bot) sweepVideoOnlyBots(ctx context.Context, withRows []orphanBot, held *videoHolders, now time.Time) bool {
	if held.recordErr != nil {
		ErrorLogger.Printf("[%s] video sweep of bots not run here: reading which bots the videos table holds: %v", b.config.ID, held.recordErr)
		return false
	}
	if held.listErr != nil {
		ErrorLogger.Printf("[%s] video sweep of bots not run here: listing the video store: %v", b.config.ID, held.listErr)
	}
	ids := slices.DeleteFunc(append(slices.Clone(held.recorded), storeBotIDs(held.names)...), func(id uint) bool {
		return slices.ContainsFunc(withRows, func(bot orphanBot) bool { return bot.id == id })
	})
	if len(ids) == 0 {
		return false
	}
	bots, err := b.botsOf(ids)
	if err != nil {
		ErrorLogger.Printf("[%s] video sweep of bots not run here: reading their bot records: %v", b.config.ID, err)
		return false
	}
	for _, bot := range bots {
		if ctx.Err() != nil {
			return true
		}
		if b.orphans.videosUnrun(bot, now) {
			b.sweepOrphanVideos(bot, held)
		}
	}
	return false
}

// sweepOrphanVideos runs the video sweep (sweepVideos) of bot, which no
// process runs (videosUnrun), if it may hold videos (held.holds, the run's
// one read of what holdsVideos reads: its records, tombstones too, or its
// directory in the store): each of its videos goes
// at its own expiry, whatever the bot's retention (R1), and what any
// delete of its missed goes too (A4). A bot no record names (a database
// reset) then loses its directory, once no live video of its holds it
// (removeUnownedVideoDir). Its tombstones' sweep goes on where its last
// stand-in's stopped (tombstonesAfter). It takes none of the steward's
// locks: the stand-in's videoRefMu is its own.
func (b *Bot) sweepOrphanVideos(bot orphanBot, held *videoHolders) {
	orphan := b.orphan(bot, 0)
	orphan.videosKept.Store(held.holds(bot.id))
	if !orphan.mayHoldVideos() {
		return
	}
	orphan.videoTombstoneAfter.Store(b.orphans.tombstonesAfter[bot.id])
	orphan.sweepVideos()
	b.orphans.tombstonesAfter[bot.id] = orphan.videoTombstoneAfter.Load()
	if !bot.recorded {
		orphan.removeUnownedVideoDir()
	}
}

// seeFirst records that the steward first saw bot, which no process it
// knows of runs and no config here names, at now: its absence is counted
// from then (absentBeforeSwept). A bot with no record left is given one, by
// its ID, with no identifier, to hold it. The stamp is a sight like any
// other: for seenElsewhere after it the bot looks seen (seenWithin), and its
// video sweep is skipped (videosUnrun), though the run that records it
// still sweeps its videos (by the bot as read, with no stamp). So a bot
// first seen has its expired videos swept up to three hours late, once (and
// later by as far as the later clock, which stamps it, is ahead of the
// earlier, which reads it: HC2-45, the stamp left as it is).
func (b *Bot) seeFirst(bot orphanBot, now time.Time) {
	err := b.db.Exec(`INSERT INTO bot_models (id, created_at, updated_at, last_seen_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET last_seen_at = excluded.last_seen_at WHERE bot_models.last_seen_at IS NULL`,
		bot.id, now, now, now).Error
	if err != nil {
		ErrorLogger.Printf("[%s] retention: recording that bot %d was first seen not run here: %v", b.config.ID, bot.id, err)
		return
	}
	InfoLogger.Printf("[%s] retention: bot %d is not run here and no config here names it: if it stays unseen %d days, its messages older than %d days are deleted for good",
		b.config.ID, bot.id, int(absentBeforeSwept/(24*time.Hour)), defaultRetentionDays)
}

// prunesOf is when the steward last pruned the users of bot id, which this
// process does not run (pruneUsers). Only the steward's goroutine calls it.
func (o *orphanSweep) prunesOf(id uint) *pruneSchedule {
	if o.prunes[id] == nil {
		o.prunes[id] = &pruneSchedule{}
	}
	return o.prunes[id]
}

// orphan is a Bot that stands for bot, which this process does not run, to
// sweep its rows at days: its database, its ID, the steward's clock and
// Telegram time. It runs no turn, holds no memory, and calls no API.
// Whether it may hold videos (videosKept) is its caller's to set: the
// steward's, from what it read once a run (videoHolders), not a read of
// the stand-in's own (holdsVideos) each (HC2-46).
func (b *Bot) orphan(bot orphanBot, days int) *Bot {
	name := bot.identifier
	if name == "" {
		name = fmt.Sprintf("#%d", bot.id)
	}
	o := &Bot{
		db:           b.db,
		botID:        bot.id,
		config:       BotConfig{ID: name, RetentionDays: &days},
		clock:        b.clock,
		serverTime:   b.serverTime,
		chatMemories: make(map[convKey]*ChatMemory),
		userLimiters: make(map[int64]*userLimiter),
		videoRoot:    b.videoRoot, // its swept rows' videos go too (A3), beneath its own bot directory
	}
	return o
}

// logOrphan logs, once a bot, before its first sweep here, that orphan is
// not run here: why it is swept, at what retention, and how many of its
// uploads wait for it to run again. Only the steward's goroutine calls it.
func (o *orphanSweep) logOrphan(orphan *Bot, verdict orphanVerdict) {
	if o.logged[orphan.botID] {
		return
	}
	o.logged[orphan.botID] = true
	var waiting int64
	if err := orphan.db.Model(&FileCleanup{}).Where("bot_id = ?", orphan.botID).Count(&waiting).Error; err != nil {
		ErrorLogger.Printf("[%s] retention: counting the uploads waiting for bot %d: %v", orphan.config.ID, orphan.botID, err)
	}
	InfoLogger.Printf("[%s] retention: bot %d does not run here (%s): its messages older than %d days are deleted for good, and its users pruned; "+
		"%d upload(s) of its wait for it to run again, with its API key, to be deleted",
		orphan.config.ID, orphan.botID, verdict.why, verdict.days, waiting)
}
