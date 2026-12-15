package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// User decision D9: the steward sweeps a bot this process does not run by
// the first rule that holds (orphanSweep): run here (its own sweep), seen
// within the last three hours (another process's), held (an invalid
// config), an inactive config here (its own retention_days), no config here
// (90 days, once unseen for 30 days; never seen starts that count).

// writeBotConfig writes a config file named file into dir for bot id, with
// token, active or not, and retention_days as written in JSON ("" leaves
// the key out).
func writeBotConfig(t *testing.T, dir, file, id, token string, active bool, retention string) {
	t.Helper()
	key := ""
	if retention != "" {
		key = `,"retention_days":` + retention
	}
	body := fmt.Sprintf(`{"id":%q,"active":%v,"telegram_token":%q,"owner_telegram_id":1,
		"model":"claude-haiku-4-5","messages_per_hour":5,"messages_per_day":10,"memory_size":10%s}`, id, active, token, key)
	require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(body), 0o600))
}

// seenAgo sets bot id's last_seen_at to ago before b's clock.
func seenAgo(t *testing.T, b *Bot, id uint, ago time.Duration) {
	t.Helper()
	require.NoError(t, b.db.Model(&BotModel{}).Unscoped().Where("id = ?", id).UpdateColumn("last_seen_at", wallUTC(b.clock.Now().Add(-ago))).Error)
}

// lastSeenOf is bot id's last_seen_at, nil for NULL or no record.
func lastSeenOf(t *testing.T, b *Bot, id uint) *time.Time {
	t.Helper()
	var models []BotModel
	require.NoError(t, b.db.Unscoped().Where("id = ?", id).Find(&models).Error)
	if len(models) == 0 {
		return nil
	}
	return models[0].LastSeenAt
}

// stewardOf makes b the steward of the bots not run here, with the configs
// in dir.
func stewardOf(t *testing.T, b *Bot, dir string) {
	t.Helper()
	configs, notRun, err := loadConfigDir(dir)
	require.NoError(t, err)
	b.orphans = newOrphanSweep(configs, notRun)
	require.True(t, b.orphans.claim(b))
}

// Scoped H-B1 r2 F1 (TestRV2_ShowsInactiveKeepForeverConfigSweptAt90) and
// blind r2 #1 (P1) inverted: a bot whose config here is set inactive (a
// pause) keeps its messages as that config says. retention_days 0 keeps
// every message and user record; 365 a year's; unset the default 90; one
// out of range holds the bot, as an invalid config does.
func TestOrphans_AnInactiveConfigKeepsItsOwnRetention(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		retention        string
		gone100, gone400 bool
	}{
		{"0", false, false},
		{"365", false, true},
		{"", true, true},
		{"36501", false, false},
	} {
		t.Run("retention_days "+c.retention, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t))
			liftFilesPace(b)
			logs := captureInfo(t)
			dir := t.TempDir()
			writeBotConfig(t, dir, "running.json", b.config.ID, "tok-running", true, "")
			writeBotConfig(t, dir, "paused.json", "paused_bot", "tok-paused", false, c.retention)
			stewardOf(t, b, dir)
			orphanBotRecord(t, b, 60, "paused_bot")
			old100 := rowOfBot(t, b, 60, "PAUSED: 100 days old", 100*day)
			old400 := rowOfBot(t, b, 60, "PAUSED: 400-day-old photo", 400*day, "f-paused")
			user := User{BotID: 60, TelegramID: 9060, RoleID: plainRoleID(t, b)}
			require.NoError(t, b.db.Create(&user).Error)
			require.NoError(t, b.db.Model(&User{}).Where("id = ?", user.ID).
				UpdateColumns(map[string]any{"created_at": b.clock.Now().Add(-2 * time.Hour), "updated_at": b.clock.Now().Add(-2 * time.Hour)}).Error)

			b.sweepOrphanBots(context.Background())

			stored100, _ := rowExists(t, b, old100.ID)
			assert.Equal(t, !c.gone100, stored100, "the 100-day-old message")
			assert.Equal(t, !c.gone400, storedAnywhere(t, b, old400.Text), "the 400-day-old photo")
			if c.retention == "0" || c.retention == "36501" {
				assert.True(t, userStoredOf(t, b, 60, 9060), "its user record is kept")
				assert.NotContains(t, logs.String(), "bot 60 does not run here")
			} else {
				days := c.retention
				if days == "" {
					days = "90"
				}
				assert.Contains(t, logs.String(), "retention: bot 60 does not run here (its config here is inactive): its messages older than "+days+" days are deleted for good")
			}
			assert.Nil(t, lastSeenOf(t, b, 60), "a bot with a config here is not counted absent")
		})
	}
}

// userStoredOf reports whether bot botID holds a user record of telegramID.
func userStoredOf(t *testing.T, b *Bot, botID uint, telegramID int64) bool {
	t.Helper()
	var n int64
	require.NoError(t, b.db.Model(&User{}).Where("bot_id = ? AND telegram_id = ?", botID, telegramID).Count(&n).Error)
	return n > 0
}

// Scoped r2 F1 (TestRV2_ShowsStewardSweepsARunningBotOfAnotherProcess)
// inverted: a bot another process runs on the same database, with configs
// of its own, records that it runs (its heartbeat), and this process's
// steward leaves it to that process, whatever its own configs say of it:
// none at all, or an inactive one.
func TestOrphans_ABotAnotherProcessRunsIsLeftToIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a, _ := historyTestBot(t, nil)
	year := 365
	cfgB := a.config
	cfgB.ID, cfgB.TelegramToken, cfgB.RetentionDays = "process_b_bot", "other_token", &year
	bBot, err := NewBot(context.Background(), a.db, cfgB, a.clock, &MockTelegramClient{})
	require.NoError(t, err)
	bBot.serverTime = a.serverTime
	oldOfB := rowOfBot(t, a, bBot.botID, "B: 100 days old, B keeps a year", 100*day)
	bBot.heartbeat() // B runs, in its own process

	a.orphans = newOrphanSweep([]BotConfig{a.config}, configsNotRun{}) // A's config directory only
	require.True(t, a.orphans.claim(a))
	a.sweepOrphanBots(context.Background())
	requireKept(t, a, oldOfB)

	a.orphans = newOrphanSweep([]BotConfig{a.config}, configsNotRun{inactive: map[string]int{"process_b_bot": 30}}) // an old copy of its config here, inactive
	require.True(t, a.orphans.claim(a))
	advance(a, seenElsewhere-time.Minute)
	a.sweepOrphanBots(context.Background())
	requireKept(t, a, oldOfB)

	advance(a, 2*time.Minute) // B has not been seen for more than three hours
	a.sweepOrphanBots(context.Background())
	requireGone(t, a, oldOfB)
}

// D9, rule 5: a bot no config here names is swept at the default 90 days,
// but only once it has gone unseen more than 30 days: at 29 it is kept.
// Logged once a process, before its first sweep: which bot, why, and at
// what retention.
func TestOrphans_ABotWithNoConfigIsSweptOnlyAfter30DaysUnseen(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	logs := captureInfo(t)
	orphanBotRecord(t, b, 50, "removed_bot")
	old := rowOfBot(t, b, 50, "removed: OLD", 100*day)
	recent := rowOfBot(t, b, 50, "removed: recent", 80*day)
	b.orphans = newOrphanSweep([]BotConfig{b.config}, configsNotRun{})
	require.True(t, b.orphans.claim(b))

	seenAgo(t, b, 50, 29*day)
	b.sweepOrphanBots(context.Background())
	requireKept(t, b, old, recent)
	assert.NotContains(t, logs.String(), "bot 50 does not run here")

	seenAgo(t, b, 50, absentBeforeSwept+time.Minute)
	b.sweepOrphanBots(context.Background())
	requireGone(t, b, old)
	requireKept(t, b, recent)
	logged := "retention: bot 50 does not run here (no config here names it, and it was last seen 30 days ago): its messages older than 90 days are deleted for good"
	assert.Contains(t, logs.String(), logged)
	at := strings.Index(logs.String(), logged)
	assert.Less(t, at, strings.Index(logs.String(), "retention sweep: 1 message row(s) older than 90 days deleted"), "logged before the sweep")

	b.sweepOrphanBots(context.Background())
	assert.Equal(t, 1, strings.Count(logs.String(), "bot 50 does not run here"), "logged once")
}

// D9, rule 5: a bot never seen (a NULL last_seen_at, or no bot record at
// all) is never taken for one long gone: the steward records that it saw it
// now, and sweeps nothing of it, until it has gone unseen 30 days from then.
func TestOrphans_ABotNeverSeenStartsItsAbsenceNow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	logs := captureInfo(t)
	orphanBotRecord(t, b, 50, "removed_bot")
	withRecord := rowOfBot(t, b, 50, "removed: OLD", 100*day)
	recordless := rowOfBot(t, b, 52, "no bot record: OLD", 100*day)
	b.orphans = newOrphanSweep([]BotConfig{b.config}, configsNotRun{})
	require.True(t, b.orphans.claim(b))

	b.sweepOrphanBots(context.Background())

	requireKept(t, b, withRecord, recordless)
	for _, id := range []uint{50, 52} {
		seen := lastSeenOf(t, b, id)
		require.NotNil(t, seen, "bot %d is seen now", id)
		assert.WithinDuration(t, b.clock.Now(), *seen, time.Second)
	}
	assert.Contains(t, logs.String(), "retention: bot 52 is not run here and no config here names it: if it stays unseen 30 days")
	var placeholder BotModel
	require.NoError(t, b.db.Unscoped().Where("id = ?", 52).Take(&placeholder).Error)
	assert.Empty(t, placeholder.Identifier, "a bot with no record gets one with no identifier")

	advance(b, absentBeforeSwept-time.Hour)
	b.sweepOrphanBots(context.Background())
	requireKept(t, b, withRecord, recordless)

	advance(b, 2*time.Hour)
	b.sweepOrphanBots(context.Background())
	requireGone(t, b, withRecord, recordless)
}

// D9: no jumped clock makes a bot look absent. The steward sweeps no bot's
// rows while its clock is ahead of Telegram's (only videos, at their own
// expiry by the earlier clock: HC2-45); and a bot whose host clock is
// behind records that it runs at Telegram's time (guardedNow).
func TestOrphans_AJumpedClockMakesNoBotLookAbsent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureErrors(t)
	_ = captureWarnings(t)
	logs := captureInfo(t)
	clock := b.clock.(*MockClock)
	orphanBotRecord(t, b, 50, "removed_bot")
	old := rowOfBot(t, b, 50, "removed: OLD", 100*day)
	seenAgo(t, b, 50, day)
	b.orphans = newOrphanSweep([]BotConfig{b.config}, configsNotRun{})
	require.True(t, b.orphans.claim(b))

	clock.Jump(40 * day) // the steward's clock jumps forward
	b.sweepOrphanBots(context.Background())
	requireKept(t, b, old)
	assert.NotContains(t, logs.String(), "bot 50 does not run here", "nor is it taken for gone")
	clock.Jump(-40 * day)

	other := &Bot{db: b.db, botID: 50, clock: b.clock, serverTime: b.serverTime, config: BotConfig{ID: "removed_bot"}}
	clock.Jump(-40 * day) // its host clock is behind as it records that it runs
	other.heartbeat()
	clock.Jump(40 * day)
	seen := lastSeenOf(t, b, 50)
	require.NotNil(t, seen)
	assert.WithinDuration(t, b.clock.Now(), *seen, time.Second, "recorded at Telegram's time")
	advance(b, seenElsewhere+time.Minute)
	b.sweepOrphanBots(context.Background())
	requireKept(t, b, old)
}

// D9: a running bot records that it runs as its background jobs start, and
// again every heartbeat, so another process's steward leaves it alone.
func TestMaintenance_ARunningBotRecordsThatItRuns(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	start := func(t *testing.T, heartbeat time.Duration) *Bot {
		b, _ := historyTestBot(t, nil)
		b.jobs = jobSchedule{cleanup: time.Hour, hourly: time.Hour, catchUp: time.Hour, reconcile: time.Hour, heartbeat: heartbeat}
		b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(func() { cancel(); b.maintaining.Wait() })
		require.Nil(t, lastSeenOf(t, b, b.botID))
		b.Start(ctx)
		return b
	}
	t.Run("at the start", func(t *testing.T) {
		b := start(t, time.Hour)
		require.Eventually(t, func() bool { return lastSeenOf(t, b, b.botID) != nil }, 5*time.Second, 5*time.Millisecond)
	})
	t.Run("every heartbeat", func(t *testing.T) {
		b := start(t, 20*time.Millisecond)
		require.Eventually(t, func() bool { return lastSeenOf(t, b, b.botID) != nil }, 5*time.Second, 5*time.Millisecond)
		seenAgo(t, b, b.botID, 10*day)
		require.Eventually(t, func() bool {
			seen := lastSeenOf(t, b, b.botID)
			return seen != nil && b.clock.Now().Sub(*seen) < time.Minute
		}, 5*time.Second, 5*time.Millisecond)
	})
	assert.Less(t, heartbeatInterval, seenElsewhere/2, "well within what the steward counts as seen")
}

// D9: an inactive config's retention_days is range-checked as an active
// one's: out of range, the bot is held; two inactive configs of one bot
// that disagree hold it too. An inactive config with no id names no bot.
func TestOrphans_InactiveConfigsAreRangeChecked(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureInfo(t)
	dir := t.TempDir()
	writeBotConfig(t, dir, "running.json", "running", "tok-running", true, "")
	writeBotConfig(t, dir, "a.json", "kept_long", "tok-a", false, "365")
	writeBotConfig(t, dir, "b.json", "kept_long", "tok-b", false, "365") // a copy, agreeing
	writeBotConfig(t, dir, "c.json", "unset", "tok-c", false, "")
	writeBotConfig(t, dir, "d.json", "too_long", "tok-d", false, "36501")
	writeBotConfig(t, dir, "e.json", "negative", "tok-e", false, "-1")
	writeBotConfig(t, dir, "f.json", "split", "tok-f", false, "30")
	writeBotConfig(t, dir, "g.json", "split", "tok-g", false, "60")
	writeBotConfig(t, dir, "h.json", "", "tok-h", false, "30")
	writeBotConfig(t, dir, "i.json", "both", "", true, "") // active but invalid (no token)
	writeBotConfig(t, dir, "j.json", "both", "tok-j", false, "30")

	configs, notRun, err := loadConfigDir(dir)

	require.NoError(t, err)
	assert.Equal(t, map[string]int{"kept_long": 365, "unset": defaultRetentionDays, "both": 30}, notRun.inactive)
	assert.Equal(t, map[string]bool{"too_long": true, "negative": true, "split": true, "both": true}, notRun.held)
	assert.False(t, notRun.unreadable)
	o := newOrphanSweep(configs, notRun)
	assert.False(t, o.retentionFor(orphanBot{id: 9, identifier: "both"}, time.Now()).sweep, "an invalid config holds the bot whatever an inactive one says")
	assert.True(t, o.retentionFor(orphanBot{id: 8, identifier: "kept_long"}, time.Now()).sweep)
}

// G5 (scoped H-B1 r3 F6): rule 1. A bot this process runs is its own to
// sweep, at its own retention: the steward leaves it alone whatever its
// last_seen_at says, as when the steward's first sweep comes before that
// bot's first heartbeat, after it was stopped more than 30 days.
func TestOrphans_ABotRunHereIsLeftToItsOwnSweep(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	logs := captureInfo(t)
	orphanBotRecord(t, b, 60, "second_bot") // run here too, keeping every message; not started yet
	old := rowOfBot(t, b, 60, "second bot keeps everything: 100 days old", 100*day)
	seenAgo(t, b, 60, absentBeforeSwept+10*day) // last run 40 days ago
	before := lastSeenOf(t, b, 60)
	keep := 0
	second := b.config
	second.ID, second.TelegramToken, second.RetentionDays = "second_bot", "tok-second", &keep
	b.orphans = newOrphanSweep([]BotConfig{b.config, second}, configsNotRun{})
	require.True(t, b.orphans.claim(b))

	b.sweepOrphanBots(context.Background())

	requireKept(t, b, old)
	assert.NotContains(t, logs.String(), "bot 60")
	assert.Equal(t, before, lastSeenOf(t, b, 60), "nor does the steward record anything of it")
}

// journalEntryOf stores an open journal entry of bot's, of the upload of
// message msg, made age ago at a retention its uploads lived life at
// (DropAfter), as openJournal makes one.
func journalEntryOf(t *testing.T, b *Bot, bot uint, msg int, age, life time.Duration) {
	t.Helper()
	made := b.clock.Now().Add(-age)
	dropAfter := wallUTC(made.Add(life))
	require.NoError(t, b.db.Create(&UploadJournal{BotID: bot, Name: formatUploadFilename(b.install, bot, customer.ID, msg, "0000000000000007", "jpg"),
		MadeAt: wallUTC(made), DropAfter: &dropAfter}).Error)
}

// J5 (scoped H-B1 r4 F3, TestRV4_ShowsAnInactiveConfigsJournalEntries-
// OutliveItsRetention, and blind r4 #5), by each entry's own life (K2,
// blind r5 #2): a bot the steward sweeps keeps its open journal entries,
// which hold a chat's ID and a message's, no longer than its uploads live
// as they were made (DropAfter), by the earlier clock, the stale drop
// dropping them, not the steward: made at retention 7, its 10-day-old entry
// goes, its 7.5-day-old one stays. One it sweeps at the default 90 days, or
// one it leaves alone, keeps entries made at 90 to their 30 days.
func TestOrphans_ASweptBotsJournalEntriesLastAsLongAsTheirUploads(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	orphanBotRecord(t, b, 50, "inactive_bot")
	old := rowOfBot(t, b, 50, "inactive: 10 days old", 10*day)
	journalEntryOf(t, b, 50, 7, 10*day, 8*day)
	journalEntryOf(t, b, 50, 8, 7*day+12*time.Hour, 8*day)
	orphanBotRecord(t, b, 60, "")                 // no config here: swept at 90 days
	seen := wallUTC(b.clock.Now().Add(-40 * day)) // long gone
	require.NoError(t, b.db.Model(&BotModel{}).Where("id = ?", 60).Update("last_seen_at", seen).Error)
	rowOfBot(t, b, 60, "gone: 100 days old", 100*day)
	journalEntryOf(t, b, 60, 9, 20*day, uploadJournalLife)
	orphanBotRecord(t, b, 70, "elsewhere_bot") // another process runs it
	require.NoError(t, b.db.Model(&BotModel{}).Where("id = ?", 70).Update("last_seen_at", wallUTC(b.clock.Now())).Error)
	rowOfBot(t, b, 70, "elsewhere: 10 days old", 10*day)
	journalEntryOf(t, b, 70, 10, 20*day, uploadJournalLife)
	b.orphans = newOrphanSweep([]BotConfig{b.config}, configsNotRun{inactive: map[string]int{"inactive_bot": 7, "elsewhere_bot": 7}})
	require.True(t, b.orphans.claim(b))

	b.sweepOrphanBots(context.Background())
	b.dropStaleJournal()

	var rows int64
	require.NoError(t, b.db.Unscoped().Model(&Message{}).Where("id = ?", old.ID).Count(&rows).Error)
	require.Zero(t, rows, "its 10-day-old row is swept at its 7 days")
	left := func(bot uint) []string {
		var names []string
		require.NoError(t, b.db.Model(&UploadJournal{}).Where("bot_id = ?", bot).Order("name").Pluck("name", &names).Error)
		return names
	}
	assert.Equal(t, []string{formatUploadFilename(b.install, 50, customer.ID, 8, "0000000000000007", "jpg")}, left(50),
		"its 10-day-old entry is gone too, its 7.5-day-old one within its 8 days stays")
	assert.Len(t, left(60), 1, "swept at 90 days: its entries last the 30 days every entry does")
	assert.Len(t, left(70), 1, "a bot another process runs is left alone")
}

// J5, by each entry's own life (K2): the drop of a swept bot's journal
// entries goes by the earlier of the clock and Telegram's time: a host
// clock two days behind keeps an entry 7 days old by it (9 by Telegram's
// time) past an 8-day life; nothing is dropped early.
func TestOrphans_ASweptBotsJournalEntriesGoByTheEarlierClock(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	orphanBotRecord(t, b, 50, "inactive_bot")
	rowOfBot(t, b, 50, "inactive: a day old", day)
	b.clock.(*MockClock).Jump(-2 * day) // the host clock two days behind Telegram's time
	journalEntryOf(t, b, 50, 7, 7*day, 8*day)
	b.orphans = newOrphanSweep([]BotConfig{b.config}, configsNotRun{inactive: map[string]int{"inactive_bot": 7}})
	require.True(t, b.orphans.claim(b))

	b.sweepOrphanBots(context.Background())
	b.dropStaleJournal()

	var entries int64
	require.NoError(t, b.db.Model(&UploadJournal{}).Where("bot_id = ?", 50).Count(&entries).Error)
	assert.EqualValues(t, 1, entries, "kept: 7 days old by the earlier clock")
}

// J8, by each entry's own life (K2): a swept bot's backlog of journal
// entries past their life, more than one run drops, makes the stale drop
// report more, so the next comes at the catch-up pace, until it is
// drained; the steward's sweep, which drops no entry, asks for nothing.
func TestOrphans_ASweptBotsJournalBacklogDrainsWithTheStaleDrop(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	orphanBotRecord(t, b, 50, "inactive_bot")
	rowOfBot(t, b, 50, "inactive: a day old", day)
	made := b.clock.Now().Add(-10 * day)
	require.NoError(t, b.db.Exec(`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < ?)
		INSERT INTO upload_journals (bot_id, name, made_at, drop_after) SELECT 50, 'stale-' || x, ?, ? FROM c`,
		chunkRowsPerRun+chunkRows/2, wallUTC(made), wallUTC(made.Add(8*day))).Error)
	b.orphans = newOrphanSweep([]BotConfig{b.config}, configsNotRun{inactive: map[string]int{"inactive_bot": 7}})
	require.True(t, b.orphans.claim(b))

	assert.False(t, b.sweepOrphanBots(context.Background()), "the steward's sweep drops no entry")
	assert.True(t, b.dropStaleJournal(), "a run's bound dropped: more to come")
	assert.False(t, b.dropStaleJournal(), "drained")
	var left int64
	require.NoError(t, b.db.Model(&UploadJournal{}).Where("bot_id = ?", 50).Count(&left).Error)
	assert.Zero(t, left)
}
