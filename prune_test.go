package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// E7 (scoped H-B1 r2 F2, F9): the user prune's delete checks again all its
// read checked, and both keep a record created or changed within the last
// hour; it runs at most hourly.

// betweenPruneReadAndDelete runs f once, as the prune has read the user
// records it will delete, before its delete.
func betweenPruneReadAndDelete(t *testing.T, b *Bot, f func()) *atomic.Bool {
	t.Helper()
	var ran atomic.Bool
	require.NoError(t, b.db.Callback().Query().After("gorm:query").Register("test:between_prune", func(db *gorm.DB) {
		if db.Statement.Table == "users" && ran.CompareAndSwap(false, true) {
			f()
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:between_prune") })
	return &ran
}

// settleUser makes bot b's record of telegramID created and last changed
// two hours before b's clock.
func settleUser(t *testing.T, b *Bot, telegramID int64) {
	t.Helper()
	at := b.clock.Now().Add(-2 * time.Hour)
	require.NoError(t, b.db.Model(&User{}).Where("bot_id = ? AND telegram_id = ?", b.botID, telegramID).
		UpdateColumns(map[string]any{"created_at": at, "updated_at": at}).Error)
}

// Scoped r2 F2 (TestRV2_PromoteDuringPruneKeepsTheAdmin) inverted: the
// owner promotes a plain user with no message left while the prune runs,
// between its read and its delete: the delete checks the role again, so the
// new admin keeps their record. A promotion changes the record, which keeps
// it an hour, whatever the role.
func TestPrune_APromotionDuringThePruneKeepsTheAdmin(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	const target = int64(7777)
	_, err := b.getOrCreateUser(target, "target", false)
	require.NoError(t, err)
	settleUser(t, b, target)
	var promoted atomic.Bool
	require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register("test:promote_between", func(db *gorm.DB) {
		if db.Statement.Table == "users" && promoted.CompareAndSwap(false, true) {
			require.NoError(t, b.promoteUserToAdmin(context.Background(), 123, target)) // the owner (123) promotes them now
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Delete().Remove("test:promote_between") })

	b.pruneUsers()

	require.True(t, promoted.Load(), "the promotion landed between the prune's read and its delete")
	u, err := b.findUser(target)
	require.NoError(t, err, "the user just promoted to admin keeps their record")
	assert.Equal(t, "admin", u.Role.Name)
	assert.WithinDuration(t, time.Now(), u.UpdatedAt, time.Minute, "a promotion is a change of the record")
}

// Each of the delete's own checks keeps a record the read had found
// prunable, whatever lands between them: a message of theirs (D8b), a ban,
// the owner's mark, a change of the record. Each is checked in the delete
// itself.
func TestPrune_TheDeleteChecksEverythingAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, between := range map[string]func(b *Bot, u User){
		"a message": func(b *Bot, u User) {
			m := b.createMessage(chatKey(u.TelegramID), u.TelegramID, "u", "user", "hello", true)
			require.NoError(t, b.storeMessage(&m))
		},
		"a ban": func(b *Bot, u User) { banFor(b, u.TelegramID, time.Hour) },
		"the owner's mark": func(b *Bot, u User) {
			require.NoError(t, b.db.Model(&User{}).Where("id = ?", u.ID).UpdateColumn("is_owner", true).Error)
		},
		"a change": func(b *Bot, u User) {
			require.NoError(t, b.db.Model(&User{}).Where("id = ?", u.ID).Update("username", "renamed").Error)
		},
		"another role": func(b *Bot, u User) {
			var vip Role
			require.NoError(t, b.db.FirstOrCreate(&vip, Role{Name: "vip"}).Error)
			require.NoError(t, b.db.Model(&User{}).Where("id = ?", u.ID).UpdateColumn("role_id", vip.ID).Error)
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			u := userRecord(t, b, 7301, "user", false)
			settleUser(t, b, u.TelegramID)
			ran := betweenPruneReadAndDelete(t, b, func() { between(b, u) })

			b.pruneUsers()

			require.True(t, ran.Load())
			assert.True(t, userStored(t, b, u.TelegramID), "the record is kept")
		})
	}
}

// A plain user with no message left whose record was made, or changed,
// within the last hour is kept: their first message may be on its way to
// being stored. Past the hour, it goes.
func TestPrune_ARecordOfTheLastHourIsKept(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	fresh, err := b.getOrCreateUser(7401, "fresh", false) // as their first message makes it
	require.NoError(t, err)
	changed := userRecord(t, b, 7402, "user", false)
	require.NoError(t, b.db.Model(&User{}).Where("id = ?", changed.ID).UpdateColumn("updated_at", b.clock.Now().Add(-30*time.Minute)).Error)

	b.pruneUsers()
	assert.True(t, userStored(t, b, fresh.TelegramID), "made within the hour")
	assert.True(t, userStored(t, b, changed.TelegramID), "changed within the hour")

	advance(b, pruneInterval+time.Minute)
	b.pruneUsers()
	assert.False(t, userStored(t, b, fresh.TelegramID))
	assert.False(t, userStored(t, b, changed.TelegramID))
}

// Scoped r2 F9: the prune runs at most once an hour, not on every run of a
// sweep catching up a minute apart.
func TestPrune_RunsAtMostHourly(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	first := userRecord(t, b, 7501, "user", false)
	settleUser(t, b, first.TelegramID)
	b.sweepRetention(context.Background())
	require.False(t, userStored(t, b, first.TelegramID))

	second := userRecord(t, b, 7502, "user", false)
	settleUser(t, b, second.TelegramID)
	advance(b, sweepCatchUp)
	b.sweepRetention(context.Background())
	assert.True(t, userStored(t, b, second.TelegramID), "a minute later: no prune")

	advance(b, pruneInterval)
	b.sweepRetention(context.Background())
	assert.False(t, userStored(t, b, second.TelegramID), "an hour later: pruned")
}

// The steward prunes each bot not run here at most hourly as well.
func TestPrune_TheStewardPrunesABotNotRunHereAtMostHourly(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	orphanBotRecord(t, b, 50, "removed_bot")
	seenAgo(t, b, 50, absentBeforeSwept+day)
	b.orphans = newOrphanSweep([]BotConfig{b.config}, configsNotRun{})
	require.True(t, b.orphans.claim(b))
	agedUser(t, b, User{BotID: 50, TelegramID: 9050, RoleID: plainRoleID(t, b)})
	b.sweepOrphanBots(context.Background())
	require.False(t, userStoredOf(t, b, 50, 9050))

	agedUser(t, b, User{BotID: 50, TelegramID: 9051, RoleID: plainRoleID(t, b)})
	advance(b, sweepCatchUp)
	b.sweepOrphanBots(context.Background())
	assert.True(t, userStoredOf(t, b, 50, 9051), "a minute later: no prune")

	advance(b, pruneInterval)
	b.sweepOrphanBots(context.Background())
	assert.False(t, userStoredOf(t, b, 50, 9051), "an hour later: pruned")
}
