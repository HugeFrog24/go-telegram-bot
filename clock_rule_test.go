package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// G1 (blind H-B1 r3 #1; scoped r3 F1, F3, F5): one clock rule. A decision
// that deletes or strips data (the steward's absence test, the expiry
// strip, the stale journal drop) goes by the earlier of the host's clock
// and Telegram's time, and is made only once Telegram's time is known; a
// stamp that protects data (a row's created_at, a bot's last_seen_at, the
// steward's first sight of a bot) takes the later of the two, and the
// heartbeat and first-seen writes wait for Telegram's time. A journal
// entry is made at Telegram's time when known. One test per scenario: the
// host clock jumped ahead, the host clock behind, Telegram's time forged
// ahead, Telegram's time unknown.

// stewardSweeps has b, made the steward of the bots not run here (no config
// here names one) if it is none yet, run its sweep of them.
func stewardSweeps(t *testing.T, b *Bot) {
	t.Helper()
	if b.orphans == nil {
		b.orphans = newOrphanSweep([]BotConfig{b.config}, configsNotRun{})
		require.True(t, b.orphans.claim(b))
	}
	b.sweepOrphanBots(context.Background())
}

// expiringBot is a bot whose Anthropic API is stub, keeping messages a day
// (its uploads expire two days after they are made).
func expiringBot(t *testing.T, stub *expiringFiles) *Bot {
	t.Helper()
	b, _ := historyTestBot(t, nil)
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL(stub.serve(t)), option.WithAPIKey("test"), option.WithMaxRetries(0))
	one := 1
	b.config.RetentionDays = &one
	return b
}

// imagesOf is the uploads row id holds now.
func imagesOf(t *testing.T, b *Bot, id uint) []string {
	t.Helper()
	var row Message
	require.NoError(t, b.db.Unscoped().First(&row, id).Error)
	return row.ImageFileIDs
}

// Scenario 1: the host clock jumped ahead, Telegram's time honest. No fresh
// image is stripped (scoped r3 F1, TestRV3_ShowsAForwardJumpedClock-
// StripsFreshUploads), a journal entry keeps its bound either way (F3,
// TestRV3_ShowsAJournalEntryMadeOnAFastClockOutlivesItsBound), and no bot
// looks absent.
func TestClockRule_AHostClockJumpedAhead(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("no fresh image is stripped", func(t *testing.T) {
		stub := &expiringFiles{}
		b := expiringBot(t, stub)
		_ = captureErrors(t)
		expiry, ok := b.uploadExpiry()
		require.True(t, ok)
		const chatID = int64(7931)
		album := storeAlbum(t, b, chatID, "file_fresh", 2, b.uploadsExpireAt(b.clock.Now()))
		storeUserText(t, b, chatID, "what is in these?")
		b.clock.(*MockClock).Jump(expiry) // the host clock jumps two days forward

		b.respondToChat(textReq(chatID))

		requests := stub.requests()
		require.Len(t, requests, 1)
		assert.Len(t, imagesOf(t, b, album.ID), 2, "uploads made a minute ago, valid two more days by Telegram's time, stay on their row")
		assert.Contains(t, requests[0], "file_fresh_0", "and are sent")
	})
	t.Run("a journal entry keeps its bound", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		_ = captureErrors(t)
		_ = captureInfo(t)
		clock := b.clock.(*MockClock)
		journaled(t, b, time.Minute, upload(b, customer.ID, 8)) // made a minute ago, the clock right
		clock.Jump(365 * day)                                   // the host clock is a year ahead
		_, err := b.openJournal(upload(b, customer.ID, 9))
		require.NoError(t, err)

		b.dropStaleJournal()
		assert.Len(t, journalNames(t, b), 2, "neither entry is stale by Telegram's time")

		clock.Jump(-365 * day) // set right
		advance(b, uploadJournalLife+day)
		b.dropStaleJournal()
		assert.Empty(t, journalNames(t, b), "31 days on by Telegram's time, both are gone")
	})
	t.Run("no bot looks absent", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		_ = captureErrors(t)
		logs := captureInfo(t)
		orphanBotRecord(t, b, 50, "removed_bot")
		old := rowOfBot(t, b, 50, "removed: OLD", 100*day)
		seenAgo(t, b, 50, day)
		b.clock.(*MockClock).Jump(40 * day)

		stewardSweeps(t, b)

		requireKept(t, b, old)
		assert.NotContains(t, logs.String(), "bot 50 does not run here")
	})
}

// Scenario 2: the host clock behind, Telegram's time honest. A row's
// created_at, a bot's last_seen_at and the steward's first sight of a bot
// are Telegram's time, and no bot looks absent: not by its own stamp once
// the clock is set right, nor to a steward whose clock is behind.
func TestClockRule_AHostClockBehind(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("the stamps are fresh", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		_ = captureWarnings(t)
		_ = captureInfo(t)
		clock := b.clock.(*MockClock)
		truly := clock.Now()
		orphanBotRecord(t, b, 50, "removed_bot")
		rowOfBot(t, b, 50, "removed: OLD", 100*day)
		clock.Jump(-40 * day)

		m := b.createMessage(shopChat, customer.ID, "c", "user", "fresh", true)
		require.NoError(t, b.storeMessage(&m))
		b.heartbeat()
		stewardSweeps(t, b) // bot 50 first seen

		assert.WithinDuration(t, truly, m.CreatedAt, time.Second, "created_at")
		for _, id := range []uint{b.botID, 50} {
			seen := lastSeenOf(t, b, id)
			require.NotNil(t, seen, "bot %d", id)
			assert.WithinDuration(t, truly, *seen, time.Second, "bot %d's last_seen_at", id)
		}
	})
	t.Run("no bot looks absent", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		_ = captureWarnings(t)
		logs := captureInfo(t)
		clock := b.clock.(*MockClock)
		orphanBotRecord(t, b, 50, "removed_bot")
		orphanBotRecord(t, b, 51, "other_process_bot")
		gone := rowOfBot(t, b, 50, "removed: OLD", 100*day)
		other := rowOfBot(t, b, 51, "elsewhere: OLD", 100*day)
		seenAgo(t, b, 51, time.Hour)
		clock.Jump(-40 * day)
		stewardSweeps(t, b) // bot 50 first seen, by a steward whose clock is behind
		requireKept(t, b, gone, other)

		// Bot 51's own process, its host clock 40 days behind, records that
		// it runs.
		elsewhere := &Bot{db: b.db, botID: 51, clock: &MockClock{currentTime: clock.Now()}, serverTime: b.serverTime,
			config: BotConfig{ID: "other_process_bot"}}
		elsewhere.heartbeat()
		clock.Jump(40 * day) // the steward's clock is set right
		advance(b, seenElsewhere-time.Hour)
		stewardSweeps(t, b)

		requireKept(t, b, gone, other)
		assert.NotContains(t, logs.String(), "does not run here (")
	})
}

// Scenario 3: Telegram's time forged ahead (every Bot API Date a
// TLS-intercepting proxy or a gateway with a bad clock serves, or the only
// one at start), the host clock honest (blind r3 P1, P1b). No bot another
// process heartbeats looks absent, no live upload is stripped, and no fresh
// journal entry is dropped: a forged-ahead time only keeps rows and
// entries longer.
func TestClockRule_ATelegramTimeForgedAhead(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name  string
		forge func(b *Bot)
	}{
		{"all seven latest Dates forged", func(b *Bot) {
			noteDates(b, dateSamples, func() time.Time { return b.clock.Now().Add(40 * day) })
		}},
		{"the only Date at start forged", func(b *Bot) {
			b.serverTime = &serverTime{}
			b.noteServerTime(b.clock.Now().Add(40 * day))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			files := &filesListing{}
			b := reconcileBot(t, files)
			_ = captureWarnings(t)
			_ = captureErrors(t)
			logs := captureInfo(t)
			orphanBotRecord(t, b, 50, "process_b_bot")
			seenAgo(t, b, 50, time.Hour) // process B heartbeats it
			old := rowOfBot(t, b, 50, "B-KEEPS-FOREVER: 100 days old", 100*day)
			journaled(t, b, 10*time.Minute, upload(b, customer.ID, 5))
			held := holdUpload(t, b, chatKey(customer.ID), "photo, uploads expire in 20 days", "file_live_20d")
			expires := wallUTC(b.clock.Now().Add(20 * day))
			require.NoError(t, b.db.Model(&Message{}).Where("id = ?", held.ID).Update("uploads_expire_at", expires).Error)
			held.UploadsExpireAt = &expires

			c.forge(b)
			trusted, _ := b.clockTrusted()
			require.True(t, trusted, "a Telegram time ahead makes the host clock look behind")
			stewardSweeps(t, b)
			b.buildContextMessages([]Message{held})
			b.dropStaleJournal()

			requireKept(t, b, old)
			assert.NotContains(t, logs.String(), "bot 50 does not run here")
			assert.Equal(t, []string{"file_live_20d"}, imagesOf(t, b, held.ID), "uploads live 20 more days stay on their row")
			assert.Len(t, journalNames(t, b), 1, "an entry made 10 minutes ago is kept")
		})
	}
}

// Scenario 4: Telegram's time unknown (an answer with no Date, before any
// update). The heartbeat writes nothing, logged once (scoped r3 F5,
// TestRV3_ShowsAHeartbeatBeforeTelegramTimeOnASlowClockLooksAbsent), and
// nothing is stripped, dropped or found absent.
func TestClockRule_NoTelegramTimeYet(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("no heartbeat", func(t *testing.T) {
		steward, _ := historyTestBot(t, nil)
		logs := captureInfo(t)
		orphanBotRecord(t, steward, 70, "process_a_bot")
		old := rowOfBot(t, steward, 70, "A keeps every message: 100 days old", 100*day)
		a := &Bot{db: steward.db, botID: 70, clock: &MockClock{currentTime: steward.clock.Now().Add(-40 * day)},
			serverTime: &serverTime{}, config: BotConfig{ID: "process_a_bot"}}

		a.heartbeat() // A runs, in its own process, its clock behind, no Telegram time yet
		a.heartbeat()

		assert.Nil(t, lastSeenOf(t, steward, 70), "nothing recorded")
		assert.Equal(t, 1, strings.Count(logs.String(), "[process_a_bot] recording that the bot runs waits"), "logged once")
		stewardSweeps(t, steward)
		requireKept(t, steward, old)
	})
	t.Run("no strip, no stale drop, no absence", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		_ = captureErrors(t)
		logs := captureInfo(t)
		const chatID = int64(7932)
		album := storeAlbum(t, b, chatID, "file_old", 2, at(b, -time.Hour))
		journaled(t, b, uploadJournalLife+day, upload(b, customer.ID, 6))
		orphanBotRecord(t, b, 50, "removed_bot")
		orphanBotRecord(t, b, 52, "never_seen_bot")
		old := rowOfBot(t, b, 50, "removed: OLD", 100*day)
		neverSeen := rowOfBot(t, b, 52, "never seen: OLD", 100*day)
		seenAgo(t, b, 50, absentBeforeSwept+10*day)
		b.serverTime = &serverTime{} // a process that has heard no time from Telegram

		b.buildContextMessages([]Message{album})
		b.dropStaleJournal()
		stewardSweeps(t, b)

		assert.Len(t, imagesOf(t, b, album.ID), 2, "nothing stripped")
		assert.Len(t, journalNames(t, b), 1, "nothing dropped")
		requireKept(t, b, old, neverSeen)
		assert.Nil(t, lastSeenOf(t, b, 52), "nor first seen")
		assert.NotContains(t, logs.String(), "does not run here")
	})
}
