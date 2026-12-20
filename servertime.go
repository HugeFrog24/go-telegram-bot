package main

import (
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/go-telegram/bot/models"
)

// The host's clock decides what the retention sweep deletes for good, so a
// clock set or jumped forward would delete messages that are not that old
// (blind H-B1 #7). Before each run the sweep checks the host's clock
// against Telegram's (clockAhead): the Date of the latest answers of
// Telegram's Bot API (getUpdates answers at least once a minute), and the
// dates of the updates the bot handles, carried forward by a clock no one
// sets, the monotonic one (serverTime). A run is skipped, and logged, while
// the host's clock is more than clockAheadBound ahead of that, or while no
// such time has been seen yet.

// clockAheadBound is how far the host's clock may be ahead of Telegram's
// before the retention sweep waits: a few minutes, far past the second a
// Telegram date is rounded to and the time an update or an answer takes to
// arrive, and far below the period of any retention.
const clockAheadBound = 5 * time.Minute

// monotonicClock is a Clock with a reading no one sets, that only moves on
// at a steady pace: a monotonic clock's.
type monotonicClock interface {
	Monotonic() time.Duration
}

// processStart is the moment the process started, with its monotonic
// reading.
var processStart = time.Now()

// Monotonic is how long the process has run, by the monotonic clock.
func (RealClock) Monotonic() time.Duration {
	return time.Since(processStart)
}

// dateSamples is how many of the latest Bot API answers' Dates Telegram's
// tracked time is the median of (serverTime): a handful of polls, minutes
// at most.
const dateSamples = 7

// serverTime is what Telegram's servers said the time was, carried forward
// by the monotonic clock: each time they said, less the monotonic reading it
// arrived at, is a base, and base plus a monotonic reading is their time at
// that reading. It is the median of the bases of the latest dateSamples
// answers' Dates (the lower one of an even count), so no one answer moves it
// (scoped H-B1 r2 F4, blind r2 #7): an answer dated far ahead, as a
// TLS-intercepting proxy or a gateway with a bad clock could serve, is one
// sample among honest ones, and moves it no further than they say. It is
// never earlier than the latest base of a message's date (floor): a date
// Telegram's servers give an update, which no user sets, and which is no
// later than the true time it arrived at. No sample is capped at the host's
// clock, so a host clock days behind learns the true time (E3). Guarded by
// mu.
type serverTime struct {
	mu sync.Mutex
	// dates are the bases of the latest answers' Dates, oldest first; base
	// their median, as of the latest.
	dates []time.Time
	base  time.Time
	// floor is the latest base of a message's date, floorKnown whether one
	// was seen.
	floor      time.Time
	floorKnown bool
}

// noteDate records that a Bot API answer said it was server when the
// monotonic clock read mono.
func (s *serverTime) noteDate(server time.Time, mono time.Duration) {
	if server.IsZero() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dates = append(s.dates, server.Add(-mono))
	if over := len(s.dates) - dateSamples; over > 0 {
		s.dates = slices.Delete(s.dates, 0, over)
	}
	sorted := slices.SortedFunc(slices.Values(s.dates), time.Time.Compare)
	s.base = sorted[(len(sorted)-1)/2]
}

// noteMessage records that Telegram dated a message server, when the
// monotonic clock read mono: a lower bound of its time.
func (s *serverTime) noteMessage(server time.Time, mono time.Duration) {
	if server.IsZero() {
		return
	}
	base := server.Add(-mono)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.floorKnown || base.After(s.floor) {
		s.floor, s.floorKnown = base, true
	}
}

// at is Telegram's time (serverTime) carried forward to when the monotonic
// clock reads mono; known is false while Telegram said none.
func (s *serverTime) at(mono time.Duration) (now time.Time, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	base, known := s.base, len(s.dates) > 0
	if s.floorKnown && (!known || s.floor.After(base)) {
		base, known = s.floor, true
	}
	return base.Add(mono), known
}

// monotonic is the bot's clock's monotonic reading, or its wall time where
// it has none: then a jump of its wall clock goes unseen, but not a clock
// that was already ahead when Telegram's time arrived.
func (b *Bot) monotonic() time.Duration {
	if m, ok := b.clock.(monotonicClock); ok {
		return m.Monotonic()
	}
	return b.clock.Now().Sub(time.Unix(0, 0))
}

// noteServerTime records that an answer of Telegram's Bot API said it was
// server, now (its Date).
func (b *Bot) noteServerTime(server time.Time) {
	b.serverTime.noteDate(server, b.monotonic())
}

// noteUpdateTime records the date of update's message, or of its edit, as
// a time Telegram said it was at least.
func (b *Bot) noteUpdateTime(update *models.Update) {
	for _, m := range []*models.Message{update.Message, update.BusinessMessage, update.EditedMessage, update.EditedBusinessMessage} {
		if m == nil {
			continue
		}
		if date := max(m.Date, m.EditDate); date > 0 {
			b.serverTime.noteMessage(time.Unix(int64(date), 0), b.monotonic())
		}
	}
}

// noteAnswerDate records the Date of an HTTP answer of Telegram's.
func (b *Bot) noteAnswerDate(resp *http.Response) {
	if date, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
		b.noteServerTime(date)
	}
}

// clockAhead is how far the bot's clock is ahead of Telegram's time
// (serverTime); known is false while Telegram has said no time.
func (b *Bot) clockAhead() (ahead time.Duration, known bool) {
	server, known := b.serverTime.at(b.monotonic())
	return b.clock.Now().Sub(server), known
}

// clockTrusted reports whether the bot's clock may decide what a retention
// run deletes (clockAhead), logging why not: once while no Telegram time is
// known, each time it is too far ahead. waiting is set while no time is
// known.
func (b *Bot) clockTrusted() (trusted, waiting bool) {
	ahead, known := b.clockAhead()
	switch {
	case !known:
		if b.clockUnknownLogged.CompareAndSwap(false, true) {
			InfoLogger.Printf("[%s] retention sweep waits: no time from Telegram yet to check the host clock against", b.config.ID)
		}
		return false, true
	case ahead > clockAheadBound:
		ErrorLogger.Printf("[%s] retention sweep skipped: the host clock is %v ahead of Telegram's (more than %v); it deletes no row until the clock is set right, "+
			"while videos, uploads and journal entries still go by the earlier clock, the video jobs' leftover directories by the host's, and a row kept for its uploads once they are gone",
			b.config.ID, ahead.Round(time.Second), clockAheadBound)
		return false, false
	}
	return true, false
}

// One clock rule (blind H-B1 r3 #1, scoped r3 F1, F3, F5): either clock
// may be the wrong one, the host's set or jumped, or Telegram's forged
// ahead by what serves its answers (a TLS-intercepting proxy, a gateway
// with a bad clock: the median of the Dates does not help when every one
// passes through it). So a decision that deletes or strips data goes by the
// earlier of the two (earlierNow), and is made only once Telegram's time is
// known; a stamp that protects data takes the later (laterNow, guardedNow):
// neither a host clock jumped forward nor a Telegram time forged ahead ever
// makes anything look older than it is, and either only keeps it longer.

// earlierNow is the earlier of the bot's clock and Telegram's time
// (serverTime): the time a decision that deletes or strips data goes by
// (the steward's absence test, the expiry strip, the stale journal drop).
// known is false while Telegram has said no time, and no such decision is
// made then.
func (b *Bot) earlierNow() (now time.Time, known bool) {
	host := b.clock.Now()
	server, known := b.serverTime.at(b.monotonic())
	if known && server.Before(host) {
		return server, true
	}
	return host, known
}

// laterNow is the later of the bot's clock and Telegram's time: the time a
// stamp that protects data takes (a bot's last_seen_at, the steward's first
// sight of a bot). known is false while Telegram has said no time, and no
// such stamp is written then.
func (b *Bot) laterNow() (now time.Time, known bool) {
	host := b.clock.Now()
	server, known := b.serverTime.at(b.monotonic())
	if known && server.After(host) {
		return server, true
	}
	return host, known
}

// telegramNow is Telegram's time, or the bot's clock while Telegram has
// said none: the time an upload's journal entry is made at (openJournal).
func (b *Bot) telegramNow() time.Time {
	if server, known := b.serverTime.at(b.monotonic()); known {
		return server
	}
	return b.clock.Now()
}

// clockBehindLogEvery is how often, at most, a bot logs that the host's
// clock is behind Telegram's (guardedNow).
const clockBehindLogEvery = time.Hour

// guardedNow is the bot's clock, or Telegram's time (serverTime) while the
// bot's clock is more than clockAheadBound behind it: the later of the two
// but for that bound, the time a row is created at as the retention sweep
// ages it, and its uploads' expiry counted from (blind H-B1 r2 #2, scoped
// r2 F5). A host that boots with its clock behind (no
// real-time clock, a VM restored from a snapshot, before NTP syncs) would
// otherwise create the backlog Telegram delivers then days old, and the
// sweep would delete it once the clock is set right. Logged, at most once
// every clockBehindLogEvery.
func (b *Bot) guardedNow() time.Time {
	now := b.clock.Now()
	server, known := b.serverTime.at(b.monotonic())
	if !known || server.Sub(now) <= clockAheadBound {
		return now
	}
	b.logClockBehind(server.Sub(now))
	return server
}

// logClockBehind logs that the host's clock is behind Telegram's by
// behind, unless that was logged within clockBehindLogEvery.
func (b *Bot) logClockBehind(behind time.Duration) {
	mono := b.monotonic()
	last := b.clockBehindLogged.Load() // a monotonic reading plus one; 0 for none yet
	if last != 0 && mono-time.Duration(last-1) < clockBehindLogEvery {
		return
	}
	if b.clockBehindLogged.CompareAndSwap(last, int64(mono)+1) {
		WarnLogger.Printf("[%s] the host clock is %v behind Telegram's (more than %v): rows are created at Telegram's time until it is set right",
			b.config.ID, behind.Round(time.Second), clockAheadBound)
	}
}
