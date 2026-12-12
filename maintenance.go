package main

import (
	"context"
	"sync"
	"time"
)

// jobSchedule is when the background jobs run: maintain's cleanup job
// every cleanup; the retention sweep first after catchUp, then every
// hourly, or after catchUp again while a run stopped at its bound; the
// reconcile first after catchUp, then every reconcile, on a timer of its
// own (scoped H-B1 M1); beat's heartbeat at the start, then every
// heartbeat, or every catchUp until one is recorded; tidy's sweeps of
// what the bot keeps in memory every tidy (A2); and the video sweep at the
// start, then every videos (sweepVideosEvery). A zero field takes the
// production value.
type jobSchedule struct {
	cleanup, hourly, catchUp, reconcile, heartbeat, tidy, videos time.Duration
}

// tidyInterval is how often a running bot sweeps what it keeps in memory
// (tidy).
const tidyInterval = time.Minute

// sweepVideosEvery runs the video sweep (sweepVideos) as the bot starts,
// then every videoSweepInterval, until ctx ends: on a goroutine and a
// ticker of its own, which no Files API call holds up. It is one of the
// bot's background jobs: stop waits for it.
func (b *Bot) sweepVideosEvery(ctx context.Context) {
	b.maintenanceStep("video sweep", b.sweepVideos)
	ticker := time.NewTicker(b.jobs.withDefaults().videos)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.maintenanceStep("video sweep", b.sweepVideos)
		}
	}
}

// heartbeatInterval is how often a running bot records that it was seen
// (heartbeat): well within the steward's seenElsewhere, so a bot another
// process runs is never taken for one run by none.
const heartbeatInterval = 30 * time.Minute

// heartbeat records on the bot's record that a process runs it, now, by the
// later of the bot's clock and Telegram's time (laterNow): the steward of
// another process sharing the database leaves the bot to this one (user
// decision D9, orphanSweep). While Telegram has said no time it records
// nothing, logged once: a host clock behind would make the bot look gone
// (scoped H-B1 r3 F5). It reports whether it recorded it.
func (b *Bot) heartbeat() (recorded bool) {
	now, known := b.laterNow()
	if !known {
		if b.heartbeatWaitLogged.CompareAndSwap(false, true) {
			InfoLogger.Printf("[%s] recording that the bot runs waits: no time from Telegram yet to stamp it with", b.config.ID)
		}
		return false
	}
	if err := b.db.Model(&BotModel{}).Where("id = ?", b.botID).UpdateColumn("last_seen_at", wallUTC(now)).Error; err != nil {
		ErrorLogger.Printf("[%s] recording that the bot runs: %v", b.config.ID, err)
		return false
	}
	return true
}

// withDefaults is s with the production value for each zero field:
// cleanupInterval, sweepInterval, sweepCatchUp, reconcileInterval,
// heartbeatInterval.
func (s jobSchedule) withDefaults() jobSchedule {
	if s.cleanup <= 0 {
		s.cleanup = cleanupInterval
	}
	if s.hourly <= 0 {
		s.hourly = sweepInterval
	}
	if s.catchUp <= 0 {
		s.catchUp = sweepCatchUp
	}
	if s.reconcile <= 0 {
		s.reconcile = reconcileInterval
	}
	if s.heartbeat <= 0 {
		s.heartbeat = heartbeatInterval
	}
	if s.tidy <= 0 {
		s.tidy = tidyInterval
	}
	if s.videos <= 0 {
		s.videos = videoSweepInterval
	}
	return s
}

// tidy sweeps what the bot keeps in memory (sweepState) every minute,
// until ctx ends: on a goroutine and a ticker of its own, so no run of the
// cleanup job or the reconcile, which take minutes while the Files API is
// slow or hangs, ever holds it up (A2). It is one of the bot's background
// jobs: stop waits for it.
func (b *Bot) tidy(ctx context.Context) {
	ticker := time.NewTicker(b.jobs.withDefaults().tidy)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.maintenanceStep("in-memory sweeps", func() { b.sweepStateIn(ctx) })
		}
	}
}

// sweepState is sweepStateIn with no context of its own to end with.
func (b *Bot) sweepState() { b.sweepStateIn(context.Background()) }

// sweepStateIn is one run of tidy's sweeps, ctx the tick's (the bot's):
// first those of memory alone, the conversation memories idle for an hour
// (sweepIdleMemories), the cap pass let run again (rearmCapPass, M9), the
// clears' state that decides nothing any more (sweepClears), the limiters
// and restart budgets that hold no one back (sweepLimiters,
// sweepRestartBudgets), so no database wait can delay them (N3); then the
// writes conversations owe, a tick's bounded worth (payDebtsIn: no Files
// API call; each payment checks ctx before it starts, and a batch's or a
// settle's statements take it, so a stop ends them; a trim's, an unread
// deletion's and a hard part's writes do not take it, the hard part's
// compensation running to its own timeout so its uploads are recorded
// whatever: at most one such payment runs on past a stop), the
// restorations of what the owner's deleted hand replies answered whose
// reads failed, a few conversations a tick (retryHandReplies, HC2-57: off
// the tick, as a payment's restoration is), the rows whose blanking failed
// with no cleanup record to find them by (reblankFailed), and last the
// truncation of the database's log, once a tick for all the bots sharing it
// (checkpointErased), here so a Files API that hangs, holding the cleanup
// job up, never delays it (blind H-B1 r5b #4).
func (b *Bot) sweepStateIn(ctx context.Context) {
	// Each on its own: one that panics skips none of the others (SR3-7).
	b.maintenanceStep("idle memories", func() { b.sweepIdleMemories() })
	b.maintenanceStep("cap pass", b.rearmCapPass)
	b.maintenanceStep("clears", b.sweepClears)
	b.maintenanceStep("limiters", func() { b.sweepLimiters() })
	b.maintenanceStep("restart budgets", b.sweepRestartBudgets)
	b.maintenanceStep("owed writes", func() { b.payDebtsIn(ctx) })
	b.maintenanceStep("hand replies again", func() { b.retryHandReplies(ctx) })
	b.maintenanceStep("blankings again", b.reblankFailed)
	b.maintenanceStep("log truncation", b.checkpointErased)
}

// beat records that the bot runs (heartbeat) as Start starts it, then every
// half hour, until ctx ends: on a goroutine and a ticker of its own, so no
// run of the cleanup job or the reconcile, which take minutes while the
// Files API is slow, holds it up past the steward's seenElsewhere (blind
// H-B1 r3 #3). Until a heartbeat is first recorded (one skipped while
// Telegram's time is not known, or whose write failed), it tries again at
// the catch-up pace, a minute, not half an hour on (scoped H-B1 r4 F5). It
// is one of the bot's background jobs: stop waits for it.
func (b *Bot) beat(ctx context.Context) {
	when := b.jobs.withDefaults()
	recorded := false
	beat := func() { recorded = b.heartbeat() || recorded }
	b.maintenanceStep("heartbeat", beat)
	pace := func() time.Duration {
		if recorded {
			return when.heartbeat
		}
		return when.catchUp
	}
	every := pace()
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.maintenanceStep("heartbeat", beat)
			if next := pace(); next != every {
				every = next
				ticker.Reset(every)
			}
		}
	}
}

// maintain runs the bot's background jobs but the heartbeat (beat) until
// ctx ends (Start), once it has blanked the rows kept before kept rows
// were (blankOldKeptRows; what its bound leaves, before each retention
// sweep until done; and all of them again, from the first, at the sweep
// tick after a kept row's blanking failed: keptBlankFailed), and logged
// what the first retention sweep will delete (logFirstSweep): the cleanup
// job every minute (runFileCleanup) (the truncation of the database's log
// runs on tidy's ticker, so a hung Files API never delays it); the
// retention sweep (sweepRetention),
// and the steward's of the bots not run here (sweepOrphanBots), a minute
// after the start, then every hour, or a minute
// after a run that stopped at its bound, until it has caught up; and the
// reconcile (reconcileUploads) a minute after the start, then every hour,
// whatever the sweep does (jobSchedule), and, while the stale journal drop
// it starts with stopped at its bound, that drop again a minute after each
// run, until it has caught up (dropStaleJournal). Each run is a panic
// boundary of its own, so one that panics leaves the next to run.
func (b *Bot) maintain(ctx context.Context) {
	keptLeft := true
	blankKept := func() { keptLeft = b.blankOldKeptRows() }
	b.maintenanceStep("old kept rows", blankKept)
	b.maintenanceStep("first sweep count", b.logFirstSweep)
	when := b.jobs.withDefaults()
	cleanup := time.NewTicker(when.cleanup)
	defer cleanup.Stop()
	sweep := time.NewTimer(when.catchUp)
	defer sweep.Stop()
	reconcile := time.NewTimer(when.catchUp)
	defer reconcile.Stop()
	journal := time.NewTimer(when.catchUp) // the stale journal drop's catch-up, while a backlog is left
	journal.Stop()
	defer journal.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-cleanup.C:
			b.maintenanceStep("cleanup job", func() { b.runFileCleanup(ctx) })
		case <-sweep.C:
			next := when.hourly
			if b.keptBlankFailed().Swap(false) { // a row kept since kept its text (scoped H-B1 r5 F1)
				b.keptCursor, keptLeft = 0, true
			}
			if keptLeft {
				b.maintenanceStep("old kept rows", blankKept)
				if keptLeft {
					next = when.catchUp
				}
			}
			b.maintenanceStep("retention sweep", func() {
				if _, more := b.sweepRetention(ctx); more {
					next = when.catchUp
				}
			})
			if b.orphans != nil && b.orphans.claim(b) {
				b.maintenanceStep("retention sweep of bots not run here", func() {
					if b.sweepOrphanBots(ctx) {
						next = when.catchUp
					}
				})
			}
			sweep.Reset(next)
		case <-reconcile.C:
			b.maintenanceStep("reconcile", func() { b.reconcileUploads(ctx) })
			reconcile.Reset(when.reconcile)
			if b.journalLeft.Load() {
				journal.Reset(when.catchUp)
			}
		case <-journal.C:
			b.maintenanceStep("stale journal drop", func() { b.dropStaleJournal() })
			if b.journalLeft.Load() {
				journal.Reset(when.catchUp)
			}
		}
	}
}

// maintenanceStep runs step, one run of a background job (what), inside a
// panic boundary.
func (b *Bot) maintenanceStep(what string, step func()) {
	defer b.recoverPanic(what)
	step()
}

// shutdownGrace is how long main waits at most, at shutdown, for each
// bot's video jobs to end their work with their downloads, its status lines
// to be removed and its background jobs to stop, all together (stop):
// within Docker's default stop timeout of ten seconds.
const shutdownGrace = 5 * time.Second

// openCount counts what a bot has open that a shutdown waits for (stop):
// its status lines, from start until close has finished, and its video
// jobs, from taking a slot until their work with their downloads is done
// (videoJobsAtWork). Unlike a sync.WaitGroup's, its count may rise again
// while one waits (await).
type openCount struct {
	mu   sync.Mutex
	n    int
	idle chan struct{} // closed once n drops to zero; nil while nobody waits
}

func (o *openCount) add() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.n++
}

func (o *openCount) done() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.n--
	if o.n == 0 && o.idle != nil {
		close(o.idle)
		o.idle = nil
	}
}

// whenIdle returns a channel that is closed once nothing is open.
func (o *openCount) whenIdle() <-chan struct{} {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.idle == nil {
		o.idle = make(chan struct{})
	}
	idle := o.idle
	if o.n == 0 {
		close(idle)
		o.idle = nil
	}
	return idle
}

// open is how many are open.
func (o *openCount) open() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.n
}

// await waits until nothing is open, at most within, and returns how many
// still were then: 0 once all closed, as the time ran out or before.
func (o *openCount) await(within time.Duration) int {
	idle := o.whenIdle()
	timer := time.NewTimer(within)
	defer timer.Stop()
	select {
	case <-idle:
		return 0
	case <-timer.C:
	}
	select {
	case <-idle:
		return 0 // closed as the time ran out
	default:
		return o.open()
	}
}

// shutdownDeadline is the one deadline of a process's shutdown: the first
// bot to ask, as the shutdown starts, sets it shutdownGrace on.
type shutdownDeadline struct {
	once sync.Once
	at   time.Time
}

// deadline is the shutdown's deadline, set by the first call.
func (d *shutdownDeadline) deadline() time.Time {
	d.once.Do(func() { d.at = time.Now().Add(shutdownGrace) })
	return d.at
}

// stop waits, once Start's context has ended, until deadline at most:
// first for the bot's video jobs to end their work with their downloads
// (videoJobsAtWork: each job's directory, its download in it, removed, or
// its removal tried, and its slot freed, which their update's context's
// end set going), then for its status lines to be removed
// (waitForStatusLines), then for its background jobs, the heartbeat's
// among them, to stop (awaitJobs), all sharing the one deadline (scoped
// H-B1 r2 F8, scoped Task 5 r2 F1). A video job still at work then is
// logged by count; its directory is left to the stale-job sweep
// (sweepStaleVideoJobs). Each background job is idempotent, so one cut off
// by the exit only leaves its work to the next start. It reports whether
// the background jobs stopped. The bot's connections leave the process's
// registry of peers first: it serves them no more (A4); and its deferred
// reruns stop, one already running waited for within the deadline (A3).
func (b *Bot) stop(deadline time.Time) bool {
	b.peers.leave(b)
	left := func() time.Duration { return max(time.Until(deadline), 0) }
	if n := b.videoJobsAtWork.await(left()); n > 0 {
		ErrorLogger.Printf("[%s] shutdown: %d video job(s) had not removed their downloads by the deadline", b.config.ID, n)
	}
	if !b.stopDeferredRestarts(left()) { // no deferred rerun outlives it (A3)
		InfoLogger.Printf("Bot %s: a deferred rerun did not end by the shutdown's deadline", b.config.ID)
	}
	b.waitForStatusLines(left())
	if !b.awaitJobs(left()) {
		InfoLogger.Printf("Bot %s: its background jobs did not stop by the shutdown's deadline", b.config.ID)
		return false
	}
	return true
}

// awaitJobs waits for the bot's background jobs (maintain) to stop, once
// Start's context has ended, at most within; it reports whether they did.
func (b *Bot) awaitJobs(within time.Duration) bool {
	done := make(chan struct{})
	go func() {
		b.maintaining.Wait()
		close(done)
	}()
	timer := time.NewTimer(within)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		select {
		case <-done:
			return true // they stopped as the time ran out
		default:
			return false
		}
	}
}
