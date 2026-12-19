package main

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

type userLimiter struct {
	hourlyLimiter   *rate.Limiter
	dailyLimiter    *rate.Limiter
	lastHourlyReset time.Time
	lastDailyReset  time.Time
	banUntil        time.Time
	clock           Clock
}

// Handled commands have a limit of their own per user, apart from the message
// limit: 5 at once, refilled at 5 per minute; 30 at once, refilled at 30 per
// hour. A refused command gets a notice at most once a minute.
const (
	commandsPerMinute = 5
	commandsPerHour   = 30
	commandsLimited   = "Too many commands, try again later."
)

type commandLimiter struct {
	perMinute, perHour, notice *rate.Limiter
}

// newCommandLimiter is a command limit as a user's starts: full.
func newCommandLimiter() *commandLimiter {
	return &commandLimiter{
		perMinute: rate.NewLimiter(rate.Every(time.Minute/commandsPerMinute), commandsPerMinute),
		perHour:   rate.NewLimiter(rate.Every(time.Hour/commandsPerHour), commandsPerHour),
		notice:    rate.NewLimiter(rate.Every(time.Minute), 1),
	}
}

// reserve takes one command from both of l's limits when both have one free
// at now, and reports whether it did, with how to give it back; otherwise it
// takes none.
func (l *commandLimiter) reserve(now time.Time) (giveBack func(), ok bool) {
	perMinute, perHour := l.perMinute.ReserveN(now, 1), l.perHour.ReserveN(now, 1)
	giveBack = func() {
		perMinute.CancelAt(now)
		perHour.CancelAt(now)
	}
	if perMinute.DelayFrom(now) == 0 && perHour.DelayFrom(now) == 0 {
		return giveBack, true
	}
	giveBack()
	return nil, false
}

// limitKey is whose limits a message, an edit or a command takes from: its
// sender's own (user), and for a channel poster (profile.poster) the shared
// limits of the posters of its chat too (posterChat, 0 for none, L2).
type limitKey struct {
	user, posterChat int64
}

// limitIn is the limits p's message in the chat to takes from.
func (p profile) limitIn(to replyTarget) limitKey {
	k := limitKey{user: p.id}
	if p.poster {
		k.posterChat = to.chatID
	}
	return k
}

// posterLimiter is the limits every channel poster of one chat shares, on
// top of each one's own (L2, blind B r1 #8): one user's message limits, as
// renewed hourly and daily, and one user's command limits. One person
// posting as many channels is held to one user's worth in the chat. A
// poster it refuses is not banned: a ban there would silence every channel
// poster of the chat; msgDry and cmdDry mark it run dry, from the refusal
// that tells the poster (the one notice of each exhaustion) to the next
// token it gives.
type posterLimiter struct {
	msgs           *userLimiter
	cmds           *commandLimiter
	msgDry, cmdDry bool
}

// allowCommand takes one command from key's limits, and reports whether it
// may run and, if not, whether to send the notice: its sender's own (at
// most once a minute), and for a channel poster its chat's posters' shared
// ones too, both or neither (once each time they run dry).
func (b *Bot) allowCommand(key limitKey) (allowed, notify bool) {
	b.userLimitersMu.Lock()
	defer b.userLimitersMu.Unlock()
	if b.commandLimiters == nil {
		b.commandLimiters = make(map[int64]*commandLimiter)
	}
	now := b.clock.Now()
	limiter, exists := b.commandLimiters[key.user]
	if !exists {
		evictLossless(b.commandLimiters, b.limiterLimit(), func(l *commandLimiter) bool { return l.lossless(now) })
		limiter = newCommandLimiter()
		b.commandLimiters[key.user] = limiter
	}
	giveBack, ok := limiter.reserve(now)
	if !ok {
		return false, limiter.notice.AllowN(now, 1)
	}
	if key.posterChat == 0 {
		return true, false
	}
	shared := b.posterLimiterLocked(key.posterChat)
	if _, ok := shared.cmds.reserve(now); ok {
		shared.cmdDry = false
		return true, false
	}
	giveBack()
	notify = !shared.cmdDry
	shared.cmdDry = true
	return false, notify
}

// commandAllowed applies the command limit to user, from whom a handled
// command came, by key (allowCommand); owners and admins are exempt, but
// not in a Business chat, where every sender is an ordinary user (T8,
// hasScopeIn). A refused command is told so, aside, at most once a minute,
// or once its chat's posters' shared limit runs dry.
func (b *Bot) commandAllowed(ctx context.Context, to replyTarget, user User, key limitKey) bool {
	elevated := user.IsOwner || user.Role.Name == "admin" || user.Role.Name == "owner"
	if elevated && to.businessConnectionID == "" {
		return true
	}
	allowed, notify := b.allowCommand(key)
	if allowed {
		return true
	}
	InfoLogger.Printf("[%s] command from user %d refused: over the command limit", b.config.ID, user.TelegramID)
	if notify {
		if err := b.sendResponse(ctx, to, commandsLimited); err != nil {
			ErrorLogger.Printf("[%s] Error sending the command limit notice: %s", b.config.ID, loggedError(err))
		}
	}
	return false
}

// checkRateLimits is admitMessage for a caller that sends no notice.
func (b *Bot) checkRateLimits(userID int64) bool {
	allowed, _ := b.admitMessage(limitKey{user: userID})
	return allowed
}

// admitMessage takes one message from key's hourly and daily limits, and
// reports whether it may go on. A message over its sender's limits bans
// them for temp_ban_duration, and every message of theirs during the ban is
// refused. notify is set for the refusal that starts the ban only: the
// sender is told once per ban, in whichever chat that was, and not again
// for each message the ban refuses, anywhere (R4), so two bots, or two
// Business connections of one, that are each other's senders cannot keep
// each other busy with notices. A channel poster's message takes one from
// its chat's posters' shared limits too, both or neither (L2): refused
// there, the poster is not banned, and is told once each time they run dry.
func (b *Bot) admitMessage(key limitKey) (allowed, notify bool) {
	b.userLimitersMu.Lock()
	defer b.userLimitersMu.Unlock()
	limiter, now := b.limiterLocked(key.user)
	if now.Before(limiter.banUntil) {
		return false, false
	}
	giveBack, ok := limiter.reserve(now)
	if !ok {
		banDuration, err := time.ParseDuration(b.config.TempBanDuration)
		if err != nil {
			banDuration = 24 * time.Hour
		}
		limiter.banUntil = now.Add(banDuration)
		return false, true
	}
	if key.posterChat == 0 {
		return true, false
	}
	shared := b.posterLimiterLocked(key.posterChat)
	if _, ok := shared.msgs.reserve(now); ok {
		shared.msgDry = false
		return true, false
	}
	giveBack()
	notify = !shared.msgDry
	shared.msgDry = true
	return false, notify
}

// editToken takes one message from key's limits for an edit that would
// act (re-arm a quiet window, restart a turn), and reports whether one was
// free: its sender's own, and for a channel poster its chat's posters'
// shared ones too, both or neither. It never bans (R12): an edit over a
// limit, or during a ban, only corrects the record, and costs the sender
// nothing more.
func (b *Bot) editToken(key limitKey) bool {
	b.userLimitersMu.Lock()
	defer b.userLimitersMu.Unlock()
	limiter, now := b.limiterLocked(key.user)
	if now.Before(limiter.banUntil) {
		return false
	}
	giveBack, ok := limiter.reserve(now)
	if !ok || key.posterChat == 0 {
		return ok
	}
	shared := b.posterLimiterLocked(key.posterChat)
	if _, ok := shared.msgs.reserve(now); ok {
		shared.msgDry = false // a token given ends the dry spell: the next exhaustion is told (M7)
		return true
	}
	giveBack()
	return false
}

// albumItemToken takes one message from key's limits for an album's video
// item past what the album's own admission paid for (decision 1, round 2:
// prepareAlbumVideo), and reports whether one was free: as an edit's token
// is taken (editToken), its sender's own and, for a channel poster, its
// chat's posters' shared ones, both or neither. It never bans and tells no
// one: an item over the limit is only not watched.
func (b *Bot) albumItemToken(key limitKey) bool {
	return b.editToken(key)
}

// limiterLocked is userID's limiter, made on first use with its periods
// renewed when due, and the time now. The caller holds userLimitersMu.
func (b *Bot) limiterLocked(userID int64) (*userLimiter, time.Time) {
	limiter, exists := b.userLimiters[userID]
	if !exists {
		now := b.clock.Now()
		evictLossless(b.userLimiters, b.limiterLimit(), func(l *userLimiter) bool { return l.lossless(now) })
		limiter = b.newUserLimiter()
		b.userLimiters[userID] = limiter
	}
	return limiter, limiter.renewed(b.config.MessagePerHour, b.config.MessagePerDay)
}

// newUserLimiter is a sender's message limits as they start: full, their
// periods starting now.
func (b *Bot) newUserLimiter() *userLimiter {
	return &userLimiter{
		hourlyLimiter:   rate.NewLimiter(rate.Every(time.Hour/time.Duration(b.config.MessagePerHour)), b.config.MessagePerHour),
		dailyLimiter:    rate.NewLimiter(rate.Every(24*time.Hour/time.Duration(b.config.MessagePerDay)), b.config.MessagePerDay),
		lastHourlyReset: b.clock.Now(),
		lastDailyReset:  b.clock.Now(),
		clock:           b.clock,
	}
}

// renewed renews l's periods that are due, at most perHour and perDay, and
// returns the time now.
func (l *userLimiter) renewed(perHour, perDay int) time.Time {
	now := l.clock.Now()
	if now.Sub(l.lastHourlyReset) >= time.Hour {
		l.hourlyLimiter = rate.NewLimiter(rate.Every(time.Hour/time.Duration(perHour)), perHour)
		l.lastHourlyReset = now
	}
	if now.Sub(l.lastDailyReset) >= 24*time.Hour {
		l.dailyLimiter = rate.NewLimiter(rate.Every(24*time.Hour/time.Duration(perDay)), perDay)
		l.lastDailyReset = now
	}
	return now
}

// posterLimiterLocked is chat chatID's posters' shared limits, made on
// first use with its message periods renewed when due. The caller holds
// userLimitersMu.
func (b *Bot) posterLimiterLocked(chatID int64) *posterLimiter {
	if b.posterLimiters == nil {
		b.posterLimiters = make(map[int64]*posterLimiter)
	}
	shared, exists := b.posterLimiters[chatID]
	if !exists {
		now := b.clock.Now()
		evictLossless(b.posterLimiters, b.limiterLimit(), func(p *posterLimiter) bool { return p.lossless(now) })
		shared = &posterLimiter{msgs: b.newUserLimiter(), cmds: newCommandLimiter()}
		b.posterLimiters[chatID] = shared
	}
	shared.msgs.renewed(b.config.MessagePerHour, b.config.MessagePerDay)
	return shared
}

// reserve takes one message from both of l's limits when both have one free
// at now, and reports whether it did, with how to give it back; otherwise
// it takes none.
func (l *userLimiter) reserve(now time.Time) (giveBack func(), ok bool) {
	dailyRes := l.dailyLimiter.ReserveN(now, 1)
	hourlyRes := l.hourlyLimiter.ReserveN(now, 1)
	giveBack = func() {
		dailyRes.CancelAt(now)
		hourlyRes.CancelAt(now)
	}
	if dailyRes.DelayFrom(now) > 0 || hourlyRes.DelayFrom(now) > 0 {
		giveBack()
		return nil, false
	}
	return giveBack, true
}

// withinRateLimit is admitMessage for a message by key to to, telling the
// sender, once per ban (or each time its chat's posters run dry), that they
// are over the limit.
func (b *Bot) withinRateLimit(ctx context.Context, to replyTarget, key limitKey) bool {
	allowed, notify := b.admitMessage(key)
	if !allowed && notify {
		b.sendRateLimitExceededMessage(ctx, to)
	}
	return allowed
}

// commandAdmitted reports whether command, message's (not stored yet), from
// user to the conversation of to, by key, runs, before anything of it is
// stored (scoped H-B1 M5): a form that needs a scope no sender has in a
// Business chat never does (elevatedInBusiness), nor one over its sender's
// command limit (commandAllowed); neither is stored. One a deletion took
// whole before it arrived is let through at no cost to the limit, to be
// stored and to go as the deletion took it (discardIfDeleted); one a /clear
// sent after it took still runs (T1), and counts.
func (b *Bot) commandAdmitted(ctx context.Context, to replyTarget, user User, key limitKey, command string, message Message) bool {
	if b.elevatedInBusiness(to, command, message.Text, message.UserID) {
		InfoLogger.Printf("[%s] %s from user %d in Business chat %v needs a scope no sender has there: not stored, not run",
			b.config.ID, command, message.UserID, to.conv())
		b.noteRefused(to, message.TelegramMessageID)
		return false
	}
	if b.deletedOnArrival(message) || b.commandAllowed(ctx, to, user, key) {
		return true
	}
	b.noteRefused(to, message.TelegramMessageID)
	return false
}

// admitted is withinRateLimit for message, not stored yet, by key to the
// conversation of to: a message the rate limit refuses is refused before
// anything of it is stored, no row and no memory entry (B1-1, EXT-4). One a
// deletion or a /clear already took (goneOnArrival) is let through without a
// token, as before admission came first: it is stored, then goes as they took
// it (discardIfGone), and costs its sender nothing. A message refused is
// remembered as one (noteRefused).
func (b *Bot) admitted(ctx context.Context, to replyTarget, key limitKey, message Message) bool {
	if b.goneOnArrival(message) || b.withinRateLimit(ctx, to, key) {
		return true
	}
	b.noteRefused(to, append([]int{message.TelegramMessageID}, message.TelegramMessageIDs...)...)
	return false
}

// goneOnArrival reports whether message, not stored yet, was taken before it
// arrived: whole by a deletion handled first (its tombstones, R1), or by a
// /clear sent after it but handled first (siblingCleared, S12).
func (b *Bot) goneOnArrival(message Message) bool {
	if b.deletedOnArrival(message) {
		return true
	}
	_, cleared := b.clearedSibling(message)
	return cleared
}

// deletedOnArrival reports whether message, not stored yet, was deleted
// whole by a deletion handled before it arrived (its tombstones, R1).
func (b *Bot) deletedOnArrival(message Message) bool {
	gone := b.buriedOf(message)
	if len(gone) == 0 {
		return false
	}
	_, _, whole := cutRow(message, gone)
	return whole
}

// The limiters (L1, H3): a sender's message and command limits, and a
// chat's posters' shared ones, are evicted only when evicting them is
// lossless: every bucket full, no ban in force, no notice owed (lossless).
// One made again is then as a sender's limits start: full, its periods
// starting anew, so at least as strict: no one is let through sooner. The
// minute sweep evicts every lossless entry (sweepLimiters); past
// limiterCap entries a map evicts the lossless among a few of its entries
// as it grows (evictLossless), never another, so only entries that each
// hold someone back right now (and become lossless within a day, or as
// their ban ends) take a map past it.
const (
	limiterCap = 10000
	// limiterSample is how many entries a map past its cap looks at, as it
	// grows by one, for lossless ones to evict.
	limiterSample = 32
	// limiterSweepChunk is how many entries one hold of userLimitersMu
	// sweeps at most.
	limiterSweepChunk = 512
)

// lossless reports whether evicting l at now loses nothing: no ban in
// force, and both its limits full, or due to be renewed full.
func (l *userLimiter) lossless(now time.Time) bool {
	return !now.Before(l.banUntil) &&
		(now.Sub(l.lastHourlyReset) >= time.Hour || full(l.hourlyLimiter, now)) &&
		(now.Sub(l.lastDailyReset) >= 24*time.Hour || full(l.dailyLimiter, now))
}

// lossless reports whether evicting l at now loses nothing: both its limits
// and its notice's full. With the constants as they are (commandsPerMinute
// 5, commandsPerHour 30, a notice once a minute) the notice's term follows
// from the others (L1L-4): a notice is spent only at a refusal, when a
// limit is empty, and perMinute takes a minute to fill again from there, as
// long as the notice takes to come back (perHour longer). It is kept for
// other constants.
func (l *commandLimiter) lossless(now time.Time) bool {
	return full(l.perMinute, now) && full(l.perHour, now) && (l.notice == nil || full(l.notice, now))
}

// lossless reports whether evicting p at now loses nothing: its message
// and command limits full (M7). Run dry or not: full, its next refusal is
// a new exhaustion, told as a new limiter's would be.
func (p *posterLimiter) lossless(now time.Time) bool {
	return p.msgs.lossless(now) && p.cmds.lossless(now)
}

// full reports whether lim has all its tokens at now.
func full(lim *rate.Limiter, now time.Time) bool {
	return lim.TokensAt(now) >= float64(lim.Burst())
}

// limiterLimit is the bot's cap of each limiter map (a field so tests can
// shrink it), or limiterCap.
func (b *Bot) limiterLimit() int {
	if b.limiterCap > 0 {
		return b.limiterCap
	}
	return limiterCap
}

// evictLossless evicts the lossless entries among up to limiterSample of
// m's when m holds limit entries or more: one that grows past its cap. The
// caller holds the lock guarding m.
func evictLossless[K comparable, V any](m map[K]V, limit int, lossless func(V) bool) {
	if len(m) < limit {
		return
	}
	looked := 0
	for k, v := range m {
		if looked++; looked > limiterSample {
			return
		}
		if lossless(v) {
			delete(m, k)
		}
	}
}

// sweepLossless evicts every lossless entry of the map of(), under mu, a
// chunk of limiterSweepChunk keys a hold, and returns how many it evicted.
func sweepLossless[K comparable, V any](mu sync.Locker, of func() map[K]V, lossless func(V) bool) int {
	mu.Lock()
	keys := slices.Collect(maps.Keys(of()))
	mu.Unlock()
	evicted := 0
	for chunk := range slices.Chunk(keys, limiterSweepChunk) {
		func() {
			mu.Lock()
			defer mu.Unlock() // a panic leaves no lock held (SR3-7)
			m := of()
			for _, k := range chunk {
				if v, ok := m[k]; ok && lossless(v) {
					delete(m, k)
					evicted++
				}
			}
		}()
	}
	return evicted
}

// sweepLimiters evicts every lossless limiter entry (the minute sweep), and
// reports how many.
func (b *Bot) sweepLimiters() int {
	now := b.clock.Now()
	n := sweepLossless(&b.userLimitersMu, func() map[int64]*userLimiter { return b.userLimiters },
		func(l *userLimiter) bool { return l.lossless(now) })
	n += sweepLossless(&b.userLimitersMu, func() map[int64]*commandLimiter { return b.commandLimiters },
		func(l *commandLimiter) bool { return l.lossless(now) })
	n += sweepLossless(&b.userLimitersMu, func() map[int64]*posterLimiter { return b.posterLimiters },
		func(p *posterLimiter) bool { return p.lossless(now) })
	return n
}
