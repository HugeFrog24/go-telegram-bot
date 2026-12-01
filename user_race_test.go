package main

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// S10 (scoped r2 F4, pre-existing): go-telegram/bot handles each update of
// a getUpdates batch on a goroutine of its own, so a new user's first
// messages can each find no user row and each insert one. The unique
// (bot_id, telegram_id) index lets one insert through; the other must read
// the row that one stored, not drop its message.

// Scoped probe RV2-K inverted: two first messages of a new user, handled at
// once, are both kept, in every round.
func TestUser_ANewUsersConcurrentFirstMessagesAreBothKept(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const rounds = 20
	lost := 0
	for i := 0; i < rounds; i++ {
		stub := newAnthropicStub(t, candleFarmStream())
		b, _ := historyTestBot(t, stub)
		b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
		u := &models.User{ID: int64(9100 + i), Username: "newbie"}
		var wg sync.WaitGroup
		for _, up := range []*models.Update{directText(1, u, "FIRST: hello"), directText(2, u, "SECOND: are you there?")} {
			wg.Add(1)
			go func(up *models.Update) { defer wg.Done(); b.handleUpdate(context.Background(), nil, up) }(up)
		}
		wg.Wait()
		waitAllIdle(t, b)
		if !storedAnywhere(t, b, "FIRST: hello") || !storedAnywhere(t, b, "SECOND: are you there?") {
			lost++
		}
		var users int64
		require.NoError(t, b.db.Model(&User{}).Where("telegram_id = ?", u.ID).Count(&users).Error)
		assert.Equal(t, int64(1), users, "round %d: one user row", i)
	}
	assert.Zero(t, lost, "a first message was lost in %d of %d rounds", lost, rounds)
}

// S10: a new customer's album, its items handled at once, keeps every
// photo: one turn reads all three.
func TestUser_ANewCustomersAlbumKeepsEveryItem(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const rounds = 10
	short := 0
	for i := 0; i < rounds; i++ {
		stub := newAnthropicStub(t, candleFarmStream())
		stub.numberFiles = true
		b, _ := historyTestBot(t, stub)
		serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
		newbie := &models.User{ID: int64(9300 + i), Username: "newbie"}
		var wg sync.WaitGroup
		for _, id := range []int{20, 21, 22} {
			m := &models.Message{ID: id, Chat: models.Chat{ID: newbie.ID, Type: models.ChatTypePrivate}, From: newbie,
				BusinessConnectionID: "bc1", MediaGroupID: "alb", Photo: []models.PhotoSize{{FileID: "p" + strconv.Itoa(id), Width: 1, Height: 1}}}
			wg.Add(1)
			go func() { defer wg.Done(); b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: m}) }()
		}
		wg.Wait()
		require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, albumFlushWindow+5*time.Second, 10*time.Millisecond)
		waitAllIdle(t, b)
		if stub.uploadCount() != 3 {
			short++
		}
	}
	assert.Zero(t, short, "an album item was lost in %d of %d rounds", short, rounds)
}

// S10: every caller of a new user's concurrent first lookups gets the one
// row stored, with its id.
func TestUser_ConcurrentCreatorsGetTheOneRow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for i := 0; i < 20; i++ {
		b, _ := historyTestBot(t, nil)
		const callers = 4
		ids := make(chan uint, callers)
		var wg sync.WaitGroup
		for c := 0; c < callers; c++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				u, err := b.getOrCreateUser(9500, "newbie", false)
				assert.NoError(t, err)
				ids <- u.ID
			}()
		}
		wg.Wait()
		close(ids)
		var stored User
		require.NoError(t, b.db.Where("telegram_id = ?", 9500).First(&stored).Error)
		for id := range ids {
			assert.Equal(t, stored.ID, id, "round %d: the row stored", i)
		}
	}
}
