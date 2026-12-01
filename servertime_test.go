package main

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureWarnings records WarnLogger for the rest of the test.
func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logged bytes.Buffer
	prev := WarnLogger
	WarnLogger = log.New(&logged, "", 0)
	t.Cleanup(func() { WarnLogger = prev })
	return &logged
}

// noteDates notes n Bot API answers dated at, one a second apart on the
// monotonic clock, as getUpdates answers arrive.
func noteDates(b *Bot, n int, at func() time.Time) {
	clock := b.clock.(*MockClock)
	for range n {
		clock.Advance(time.Second)
		b.noteServerTime(at())
	}
}

// Scoped H-B1 r2 F4 and blind r2 #7 inverted: one Bot API answer dated far
// ahead (a TLS-intercepting proxy, a gateway with a bad clock) does not move
// Telegram's tracked time, the median of the latest answers' Dates: a later
// forward jump of the host clock to match it still sweeps nothing. Nor does
// one in a full window of honest answers; only a run of them, most of the
// window, moves it.
func TestServerTime_OneFutureDateDoesNotBlindTheGuard(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("after getMe's", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		_ = captureErrors(t)
		clock := b.clock.(*MockClock)
		recent := rowAged(t, b, shopChat, customer.ID, "30 days old", 30*day, nil)
		b.noteServerTime(clock.Now().Add(365 * day)) // one answer dated a year ahead
		clock.Jump(365 * day)                        // later the host clock jumps a year forward

		swept, _ := b.sweepRetention(context.Background())

		assert.Zero(t, swept)
		requireKept(t, b, recent)
	})
	t.Run("in a full window", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		_ = captureErrors(t)
		clock := b.clock.(*MockClock)
		noteDates(b, dateSamples, clock.Now)
		b.noteServerTime(clock.Now().Add(365 * day))
		ahead, known := b.clockAhead()
		require.True(t, known)
		assert.Less(t, ahead.Abs(), clockAheadBound, "one outlier among honest answers moves nothing")

		noteDates(b, dateSamples/2-1, func() time.Time { return clock.Now().Add(365 * day) })
		ahead, _ = b.clockAhead()
		assert.Less(t, ahead.Abs(), clockAheadBound, "nor do fewer than half the window")
		noteDates(b, 1, func() time.Time { return clock.Now().Add(365 * day) })
		ahead, _ = b.clockAhead()
		assert.InDelta(t, float64(-365*day), float64(ahead), float64(time.Minute), "most of the window does")
	})
}

// E4: a run of answers that all say the host clock is days behind is
// Telegram's time all the same: no sample is capped at the host's clock, so
// a host that boots days slow still learns the true time (E3).
func TestServerTime_AConsistentRunAheadOfASlowHostIsAccepted(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	b.serverTime = &serverTime{}
	clock := b.clock.(*MockClock)
	truly := clock.Now()
	clock.Jump(-3 * day) // the host boots three days slow

	noteDates(b, dateSamples, func() time.Time { return clock.Now().Add(3 * day) })

	ahead, known := b.clockAhead()
	require.True(t, known)
	assert.InDelta(t, float64(-3*day), float64(ahead), float64(time.Second))
	server, _ := b.serverTime.at(b.monotonic())
	assert.WithinDuration(t, truly.Add(dateSamples*time.Second), server, time.Second)
}

// A message's date is Telegram's own (no user sets it): it is a lower bound
// of Telegram's time, whatever the answers' Dates say.
func TestServerTime_AMessageDateIsALowerBound(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	b.serverTime = &serverTime{}
	clock := b.clock.(*MockClock)
	noteDates(b, dateSamples, func() time.Time { return clock.Now().Add(-time.Hour) }) // answers an hour slow
	b.handleUpdate(context.Background(), nil, telegramDated(clock.Now()))

	ahead, known := b.clockAhead()
	require.True(t, known)
	assert.Less(t, ahead.Abs(), time.Second, "the message's date counts")

	b.handleUpdate(context.Background(), nil, telegramDated(clock.Now().Add(-2*day)))
	ahead, _ = b.clockAhead()
	assert.Less(t, ahead.Abs(), time.Second, "an older one says nothing new")
}

// Blind H-B1 r2 #2 (P7) and scoped r2 F5 inverted: the host boots with its
// clock behind (no real-time clock, a VM restored from a snapshot, before
// NTP syncs) and Telegram delivers the backlog. Telegram's time is known
// (getMe's Date), so a row stored then is created at Telegram's time, not
// the host's: once the clock is set right, the sweep keeps those fresh
// rows. The stamp is left alone: it orders the conversation, and the sweep
// needs both to be old.
func TestServerTime_AHostClockBehindAtBootKeepsTheFreshBacklog(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, behind := range []time.Duration{100 * day, 3 * day} {
		t.Run(behind.String(), func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t))
			logs := captureWarnings(t)
			clock := b.clock.(*MockClock)
			truly := clock.Now()
			days := 1 // a short retention: a skew of days is enough
			b.config.RetentionDays = &days
			clock.Jump(-behind)     // boot: the host clock is behind
			b.noteServerTime(truly) // Telegram's time is right
			fresh := b.createMessage(shopChat, customer.ID, "c", "user", "FRESH backlog message", true)
			fresh.Timestamp = clock.Now() // as time.Now() reads the host clock in production
			require.NoError(t, b.storeMessage(&fresh))
			second := b.createMessage(shopChat, customer.ID, "c", "user", "another", true)
			require.NoError(t, b.storeMessage(&second))

			assert.WithinDuration(t, truly, fresh.CreatedAt, time.Second, "created at Telegram's time")
			assert.WithinDuration(t, clock.Now(), fresh.Timestamp, time.Second, "its stamp is left alone")
			assert.Equal(t, 1, strings.Count(logs.String(), "behind Telegram's"), "logged once, rate-limited")
			clock.Advance(clockBehindLogEvery)
			third := b.createMessage(shopChat, customer.ID, "c", "user", "an hour later", true)
			require.NoError(t, b.storeMessage(&third))
			assert.Equal(t, 2, strings.Count(logs.String(), "behind Telegram's"), "and again an hour later")

			clock.Jump(behind) // NTP sets the clock right
			b.noteServerTime(clock.Now())
			swept, _ := b.sweepRetention(context.Background())

			assert.Zero(t, swept)
			requireKept(t, b, fresh, second, third)
		})
	}
}

// Scoped r2 F5 (TestRV2_ShowsHostClockBehindAtWriteSweptOnCorrection)
// inverted: a host clock 100 days behind while a message is stored, with
// Telegram's time known throughout, does not get it swept once the clock is
// set right.
func TestServerTime_AHostClockBehindAtWriteIsNotSweptOnCorrection(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureWarnings(t)
	clock := b.clock.(*MockClock)
	clock.Jump(-100 * day) // the host clock is 100 days behind Telegram's
	m := b.createMessage(shopChat, customer.ID, "customer", "user", "sent today, stored with a clock 100 days slow", true)
	m.Timestamp = clock.Now()
	require.NoError(t, b.storeMessage(&m))
	clock.Jump(100 * day) // NTP sets it right

	b.sweepRetention(context.Background())

	stored, _ := rowExists(t, b, m.ID)
	assert.True(t, stored, "a message sent today is not deleted once the host clock is set right")
}

// Within the bound the host's clock is kept: a host a minute behind stamps
// its own time, as a host on time does, and logs nothing.
func TestServerTime_AHostClockWithinTheBoundIsKept(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	logs := captureWarnings(t)
	clock := b.clock.(*MockClock)
	clock.Jump(-clockAheadBound + time.Second)
	m := b.createMessage(shopChat, customer.ID, "c", "user", "x", true)
	require.NoError(t, b.storeMessage(&m))

	assert.Equal(t, wallUTC(clock.Now()), m.CreatedAt)
	assert.NotContains(t, logs.String(), "behind Telegram's")

	b.serverTime = &serverTime{} // and with no Telegram time known at all
	clock.Jump(-day)
	unknown := b.createMessage(shopChat, customer.ID, "c", "user", "y", true)
	require.NoError(t, b.storeMessage(&unknown))
	assert.Equal(t, wallUTC(clock.Now()), unknown.CreatedAt)
}
