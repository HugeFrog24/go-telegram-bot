package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// L1 (H3): the limiter maps are bounded, and an entry is evicted only when
// evicting it is lossless, so no limited or banned sender is ever let
// through sooner.

// limiterSizes is how many entries b's limiter maps hold.
func limiterSizes(b *Bot) (users, commands, posters int) {
	b.userLimitersMu.Lock()
	defer b.userLimitersMu.Unlock()
	return len(b.userLimiters), len(b.commandLimiters), len(b.posterLimiters)
}

func TestLimiters_ALimitedOrBannedSenderIsNeverLetThroughSooner(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	require.Equal(t, 5, b.config.MessagePerHour)
	for i := 0; i < 5; i++ {
		require.True(t, b.checkRateLimits(1001), "message %d", i) // at its hourly limit
	}
	for i := 0; i < 6; i++ {
		b.checkRateLimits(1002) // over it: banned for an hour
	}
	require.True(t, b.checkRateLimits(1003)) // one message: not full again for a while
	b.sweepLimiters()
	users, _, _ := limiterSizes(b)
	assert.Equal(t, 3, users, "none is lossless: all kept")
	assert.False(t, b.checkRateLimits(1001), "still at its limit")
	assert.False(t, b.checkRateLimits(1002), "still banned")

	advance(b, 3*time.Hour) // the ban over, one message's tokens back
	b.sweepLimiters()
	b.userLimitersMu.Lock()
	_, kept1003 := b.userLimiters[1003]
	_, kept1002 := b.userLimiters[1002]
	b.userLimitersMu.Unlock()
	assert.False(t, kept1003, "full again and unbanned: evicted")
	assert.True(t, kept1002, "its day's tokens not back yet: kept")
}

func TestLimiters_TheMapsAreBoundedByLosslessEviction(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	b.limiterCap = 10
	for u := int64(1); u <= 20; u++ {
		require.True(t, b.checkRateLimits(5000+u))
		allowed, _ := b.allowCommand(limitKey{user: 5000 + u})
		require.True(t, allowed)
	}
	users, commands, _ := limiterSizes(b)
	assert.Equal(t, 20, users, "past the cap only with entries that each hold someone back")
	assert.Equal(t, 20, commands)

	advance(b, 3*time.Hour) // all full again
	require.True(t, b.checkRateLimits(6000))
	allowed, _ := b.allowCommand(limitKey{user: 6000})
	require.True(t, allowed)
	users, commands, _ = limiterSizes(b)
	assert.LessOrEqual(t, users, 10, "the lossless ones went as the map grew past its cap")
	assert.LessOrEqual(t, commands, 10)
}

func TestLimiters_ACommandLimitWithANoticeOwedIsKept(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	for i := 0; i < commandsPerMinute+1; i++ {
		b.allowCommand(limitKey{user: 7001}) // the last refused, its notice sent
	}
	advance(b, 5*time.Second)
	b.sweepLimiters()
	_, commands, _ := limiterSizes(b)
	assert.Equal(t, 1, commands, "not full: kept")
	allowed, notify := b.allowCommand(limitKey{user: 7001})
	assert.False(t, allowed)
	assert.False(t, notify, "no second notice within the minute")

	advance(b, 2*time.Hour)
	b.sweepLimiters()
	_, commands, _ = limiterSizes(b)
	assert.Zero(t, commands, "full again: evicted")
}

func TestLimiters_APostersEntryIsEvictedOnlyWhenLossless(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	for c := int64(1); c <= 6; c++ {
		b.admitMessage(limitKey{user: -1000000000000 - c, posterChat: groupChatID}) // the sixth runs it dry
	}
	b.sweepLimiters()
	_, _, posters := limiterSizes(b)
	assert.Equal(t, 1, posters, "run dry: kept")
	allowed, notify := b.admitMessage(limitKey{user: -1000000000099, posterChat: groupChatID})
	assert.False(t, allowed, "still dry")
	assert.False(t, notify, "told once")

	advance(b, 25*time.Hour)
	b.admitMessage(limitKey{user: -1000000000098, posterChat: groupChatID}) // a token taken: no longer dry
	advance(b, 25*time.Hour)
	b.sweepLimiters()
	_, _, posters = limiterSizes(b)
	assert.Zero(t, posters, "full and not dry: evicted")
}

// A ban longer than the limits take to fill again keeps its entry while it
// is in force: evicted, its sender would be let through at once.
func TestLimiters_ABanInForceKeepsItsEntryWithItsLimitsFull(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	b.config.TempBanDuration = "48h"
	for i := 0; i < 6; i++ {
		b.checkRateLimits(1101) // the sixth bans for two days
	}
	advance(b, 25*time.Hour) // both limits renewed full
	b.sweepLimiters()
	users, _, _ := limiterSizes(b)
	assert.Equal(t, 1, users, "banned: kept")
	assert.False(t, b.checkRateLimits(1101), "still banned")
}

// An hourly limit not full keeps its entry though the daily one is due to
// be renewed full.
func TestLimiters_AnHourlyLimitNotFullKeepsItsEntry(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	b.config.MessagePerHour = 1
	require.True(t, b.checkRateLimits(1201))
	advance(b, 23*time.Hour+30*time.Minute)
	require.True(t, b.checkRateLimits(1201)) // its hour renewed, its one token taken
	advance(b, 40*time.Minute)               // the day due to be renewed; the hour not
	b.sweepLimiters()
	users, _, _ := limiterSizes(b)
	assert.Equal(t, 1, users, "its hour not full: kept")
	assert.False(t, b.checkRateLimits(1201), "its hour's token not back yet")
}
