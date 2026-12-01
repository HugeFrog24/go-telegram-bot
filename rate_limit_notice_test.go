package main

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const rateLimitNotice = "Rate limit exceeded. Please try again later."

// noticesIn counts the rate-limit notices among the sends.
func noticesIn(texts []string) int {
	n := 0
	for _, text := range texts {
		if strings.HasPrefix(text, "Rate limit exceeded") {
			n++
		}
	}
	return n
}

// R4: the rate-limit notice goes out once per ban, per sender, in whichever
// chat the sender is refused first: refusals during that ban, in any chat,
// say nothing more, so two bots (or two connections of one) cannot keep
// each other busy with notices.
func TestRateLimit_OneNoticePerBan(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 1, 100
	user := &models.User{ID: 8401, Username: "chatty"}

	b.handleUpdate(context.Background(), nil, directText(1, user, "first, answered"))
	waitAllIdle(t, b)
	for i := 2; i <= 4; i++ {
		b.handleUpdate(context.Background(), nil, directText(i, user, "over the limit"))
	}
	b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 5, user, "over the limit in a group"))
	waitAllIdle(t, b)

	assert.Equal(t, 1, noticesIn(sentTexts(tg.sent)), "one notice for the ban, in any chat")
	require.Len(t, stub.requestBetas(), 1)

	b.clock.(*MockClock).Advance(2 * time.Hour) // the 1h ban ends, and the hour's token is back
	b.handleUpdate(context.Background(), nil, directText(6, user, "after the ban, answered"))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, directText(7, user, "over again"))
	b.handleUpdate(context.Background(), nil, directText(8, user, "and again"))
	waitAllIdle(t, b)

	assert.Equal(t, 2, noticesIn(sentTexts(tg.sent)), "a new ban has a notice of its own")
	assert.Len(t, stub.requestBetas(), 2)
}

// S14 (scoped r2 mutation S15): an album the rate limit refuses at its
// flush sends the notice once per ban too: a second album refused during
// the ban says nothing more.
func TestRateLimit_AlbumsRefusedInOneBanGetOneNotice(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	b.config.MessagePerHour, b.config.MessagePerDay = 1, 100
	user := &models.User{ID: 8402, Username: "albums"}
	b.handleUpdate(context.Background(), nil, directText(1, user, "first, answered"))
	waitAllIdle(t, b)

	for album, ids := range [][]int{{10, 11}, {20, 21}} {
		for _, id := range ids {
			b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: id,
				Chat: models.Chat{ID: user.ID, Type: models.ChatTypePrivate}, From: user, MediaGroupID: "alb" + strconv.Itoa(album),
				Photo: []models.PhotoSize{{FileID: "p" + strconv.Itoa(id), Width: 1, Height: 1}}}})
		}
		time.Sleep(albumFlushWindow + 200*time.Millisecond)
		waitAllIdle(t, b)
	}

	assert.Equal(t, 1, noticesIn(sentTexts(tg.sent)), "one notice for the ban")
	assert.Len(t, stub.requestBetas(), 1)
}

// R12 (scoped RV1-7 inverted, Concern 5): an edit over the rate limit only
// corrects the record. It takes a token only while one is free, and never
// bans the sender: once a token is back, their next message is answered.
func TestRateLimit_AnEditOverTheLimitNeverBans(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.config.MessagePerHour, b.config.MessagePerDay = 3, 100
	user := &models.User{ID: 8302, Username: "typo"}
	b.handleUpdate(context.Background(), nil, directText(1, user, "helo")) // token 1
	for i := 0; i < 3; i++ {                                               // tokens 2 and 3, then none
		b.handleUpdate(context.Background(), nil, &models.Update{EditedMessage: &models.Message{
			ID: 1, Chat: models.Chat{ID: user.ID, Type: models.ChatTypePrivate}, From: user, Text: "hello" + strings.Repeat("!", i)}})
	}
	assert.Contains(t, memoryIn(b, chatKey(user.ID)), "hello!!", "the edit over the limit corrected the record")
	flushAllPending(t, b)
	waitAllIdle(t, b)

	b.clock.(*MockClock).Advance(25 * time.Minute) // one of the hour's three tokens is back; a ban would last an hour
	b.handleUpdate(context.Background(), nil, directText(2, user, "a real question"))
	assert.NotContains(t, sentTexts(tg.sent), rateLimitNotice, "the edits did not ban the sender")
	flushAllPending(t, b)
	waitAllIdle(t, b)

	assert.NotContains(t, sentTexts(tg.sent), rateLimitNotice, "the edits did not ban the sender")
	require.Len(t, stub.requestBetas(), 2)
	role, text := stub.lastMessage(t, 1)
	assert.Equal(t, "user", role)
	assert.Equal(t, "a real question", text)
}

// R12: during a ban, an edit takes no token either: it only corrects the
// record, and re-arms nothing.
func TestRateLimit_AnEditDuringABanOnlyCorrectsTheRecord(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	logged := captureInfo(t)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.config.MessagePerHour, b.config.MessagePerDay, b.config.TempBanDuration = 1, 100, "3h"
	user := &models.User{ID: 8303, Username: "banned"}
	b.handleUpdate(context.Background(), nil, directText(1, user, "waiting in its window"))
	b.handleUpdate(context.Background(), nil, directText(2, user, "over the limit: banned"))
	b.clock.(*MockClock).Advance(90 * time.Minute) // the hour's token is back; the 3h ban still holds

	b.handleUpdate(context.Background(), nil, &models.Update{EditedMessage: &models.Message{
		ID: 1, Chat: models.Chat{ID: user.ID, Type: models.ChatTypePrivate}, From: user, Text: "waiting, edited"}})

	assert.Contains(t, memoryIn(b, chatKey(user.ID)), "waiting, edited")
	assert.Contains(t, logged.String(), "only corrects the record")
	assert.NotContains(t, logged.String(), "re-armed the quiet window")
}
