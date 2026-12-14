package main

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// L5 (Task B r2 carry): a deletion in a Business chat restarts the running
// turn that read, or answers, a message it takes (stopForRemovalLocked; not
// a reply it takes only on a guess, HC2-72 F1), at no cost to the customer, who can delete and resend at will; so does
// the customer's own /clear there (HC2-64: a business owner's commands in a
// Business chat are never run), which they can send and resend too, as
// often as their command limit lets them (commandAllowed: no one is exempt
// in a Business chat).
// Such restarts are bounded: per conversation, restartsPerConv in
// restartWindow, and per customer across their conversations,
// restartsPerUser. Past either bound the turn is still cancelled, before
// the deleted or cleared messages leave memory, so nothing written from
// them is ever sent; its rerun waits until both budgets give a token again,
// on a timer of its own (deferRestart), unless an earlier flush of the
// conversation (a message's batch or turn, an edit's rerun) answers its
// messages first, as each reads all of memory; the rerun then finds nothing
// to answer. A clear's restarts elsewhere (a group's, a private chat's, an
// admin's /clear <user_id> anywhere) are not bounded.
//
// The per-customer budget spans that customer's chats with every business
// one bot serves, by design: one person deleting and resending across
// several businesses is still one person's load. The deferral's delay is
// computed when the budgets are reserved (takeRestart, at the deletion or
// the clear), but its timer starts only when the cancelled turn closes
// (closeTurn, deferRestart), so the rerun can come a little later than the
// budgets allow.
const (
	restartWindow   = 10 * time.Minute
	restartsPerConv = 3
	restartsPerUser = 6
)

// restartRules are the budgets' sizes: each conversation's and each
// customer's restarts, and how often one comes back.
type restartRules struct {
	convBurst, userBurst int
	convEvery, userEvery time.Duration
}

// rules is the bot's restart budgets (restartBudget, a field so tests can
// shrink them), or the production ones.
func (b *Bot) rules() restartRules {
	if b.restartBudget.convBurst > 0 {
		return b.restartBudget
	}
	return restartRules{
		convBurst: restartsPerConv, convEvery: restartWindow / restartsPerConv,
		userBurst: restartsPerUser, userEvery: restartWindow / restartsPerUser,
	}
}

// takeRestart takes a restart of conversation k's running turn, which a
// deletion or the customer's own clear drives, from its budgets, the
// conversation's and its customer's (k.chatID: in a Business chat, the
// customer's own ID). It reports whether the turn restarts now; if not,
// the budgets are reserved for its rerun, which waits for delay. restartsMu
// is taken under turnsMu, and takes only leaves: holdsMu (deferRestart's
// hold, stopDeferredRestarts' release) and deferredRuns' mu.
func (b *Bot) takeRestart(k convKey) (delay time.Duration, now bool) {
	b.restartsMu.Lock()
	defer b.restartsMu.Unlock()
	rules := b.rules()
	if b.restartBudgets == nil {
		b.restartBudgets = make(map[convKey]*rate.Limiter)
		b.userRestartBudgets = make(map[int64]*rate.Limiter)
	}
	at := b.clock.Now()
	conv := b.restartBudgets[k]
	if conv == nil {
		evictLossless(b.restartBudgets, b.limiterLimit(), func(l *rate.Limiter) bool { return full(l, at) })
		conv = rate.NewLimiter(rate.Every(rules.convEvery), rules.convBurst)
		b.restartBudgets[k] = conv
	}
	user := b.userRestartBudgets[k.chatID]
	if user == nil {
		evictLossless(b.userRestartBudgets, b.limiterLimit(), func(l *rate.Limiter) bool { return full(l, at) })
		user = rate.NewLimiter(rate.Every(rules.userEvery), rules.userBurst)
		b.userRestartBudgets[k.chatID] = user
	}
	convRes, userRes := conv.ReserveN(at, 1), user.ReserveN(at, 1)
	delay = max(convRes.DelayFrom(at), userRes.DelayFrom(at))
	return delay, delay == 0
}

// sweepRestartBudgets evicts the restart budgets that are full: as a fresh
// one, nothing is lost (L1).
func (b *Bot) sweepRestartBudgets() {
	now := b.clock.Now()
	lossless := func(l *rate.Limiter) bool { return full(l, now) }
	sweepLossless(&b.restartsMu, func() map[convKey]*rate.Limiter { return b.restartBudgets }, lossless)
	sweepLossless(&b.restartsMu, func() map[int64]*rate.Limiter { return b.userRestartBudgets }, lossless)
}

// deferredRestart is a rerun waiting for its budget (deferRestart): its
// timer, and the hold that keeps its conversation in flight meanwhile.
type deferredRestart struct {
	timer   *time.Timer
	release func()
}

// deferRestart runs req, the rerun of a turn a deletion or the customer's
// own clear cancelled past its restart budget, after delay, as a flush of
// its conversation k (respondToChat), holding k in flight until then (L1's
// pending restart). Nothing is deferred once the bot stops
// (stopDeferredRestarts), and a rerun whose update's context ended returns
// at once. respondToChat reads the conversation's memory generation afresh,
// so a clear during the deferral does not drop the rerun: it finds nothing
// left to answer, or answers what came after the clear.
func (b *Bot) deferRestart(k convKey, req turnRequest, delay time.Duration) {
	b.restartsMu.Lock()
	defer b.restartsMu.Unlock()
	if b.restartsStopped {
		return
	}
	d := &deferredRestart{release: b.hold(k)}
	if b.deferredRestarts == nil {
		b.deferredRestarts = make(map[*deferredRestart]bool)
	}
	b.deferredRestarts[d] = true
	b.deferredRuns.Add(1)
	InfoLogger.Printf("[%s] turn for chat %v: past its restart budget, its rerun waits %v", b.config.ID, k, delay.Round(time.Second))
	d.timer = time.AfterFunc(delay, func() {
		defer b.deferredRuns.Done()
		defer d.release()
		if !b.takeDeferred(d) || req.ctx.Err() != nil {
			return
		}
		defer b.recoverPanic("deferred restart")
		b.respondToChat(req)
	})
}

// takeDeferred takes d off the bot's deferred reruns as its timer fires,
// and reports whether it is still to run: not once the bot stopped.
func (b *Bot) takeDeferred(d *deferredRestart) bool {
	b.restartsMu.Lock()
	defer b.restartsMu.Unlock()
	delete(b.deferredRestarts, d)
	return !b.restartsStopped
}

// stopDeferredRestarts stops the deferred reruns as the bot stops (A3): no
// timer fires from then on, each one stopped releases its conversation's
// hold, and a rerun already running is waited for, within at most.
func (b *Bot) stopDeferredRestarts(within time.Duration) bool {
	func() {
		b.restartsMu.Lock()
		defer b.restartsMu.Unlock()
		b.restartsStopped = true
		for d := range b.deferredRestarts {
			if d.timer.Stop() {
				d.release()
				b.deferredRuns.Done()
			}
			delete(b.deferredRestarts, d)
		}
	}()
	return waitWithin(&b.deferredRuns, within)
}

// runGroup counts work under way, as a sync.WaitGroup does, but a wait for
// it can give up and leave nothing behind (waitWithin, M10): a WaitGroup's
// Wait cannot be given up, so a timed wait on one leaves a goroutine
// blocked until the work ends. Its mu is a leaf.
type runGroup struct {
	mu   sync.Mutex
	n    int
	idle chan struct{} // closed as n drops to 0; nil while none runs
}

// Add adds delta, which may be negative, to the work under way.
func (g *runGroup) Add(delta int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.n == 0 && delta > 0 {
		g.idle = make(chan struct{})
	}
	if g.n += delta; g.n < 0 {
		panic("runGroup: negative count")
	}
	if g.n == 0 && g.idle != nil {
		close(g.idle)
		g.idle = nil
	}
}

// Done ends one piece of work.
func (g *runGroup) Done() { g.Add(-1) }

// waitWithin waits until no work of g is under way, at most within, and
// reports whether none is. Giving up leaves nothing waiting.
func waitWithin(g *runGroup, within time.Duration) bool {
	g.mu.Lock()
	idle := g.idle
	g.mu.Unlock()
	if idle == nil {
		return true
	}
	timer := time.NewTimer(within)
	defer timer.Stop()
	select {
	case <-idle:
		return true
	case <-timer.C:
		return false
	}
}
