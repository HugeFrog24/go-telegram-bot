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

// An album whose first item a /clear handled first covered takes no token
// as that item arrives (clearedSibling). Its flush keeps it when an item of
// it was sent after the clear (siblingCleared by its newest message, since
// blind G1 F3's fix): it is then put to the rate limit once, at its flush
// (admitAtFlush; the blind G1 round 2 re-check's N1). These tests run the
// clear as the admin's /clear 7001 and as the member's own /clear, sent in
// the group as 10, across the member's album (blind_hc2g1r2_test.go's Q4).

// clearsAcrossAnAlbum is the two clears Q4 runs: by whom, and the command.
var clearsAcrossAnAlbum = []struct{ name, text string }{{"admin", "/clear 7001"}, {"member", "/clear"}}

// albumLimitBot is a group bot with an admin (301) and a member (7001) who
// may send perHour messages an hour, its model answering each request with
// the candle-farm stream, its Telegram files served, and its sends recorded.
func albumLimitBot(t *testing.T, perHour int) (*Bot, *anthropicStub, telegramRecord, *models.User, *models.User) {
	t.Helper()
	stub := newAnthropicStub(t, candleFarmStream(), candleFarmStream(), candleFarmStream())
	stub.numberFiles = true
	b, tg := historyTestBot(t, stub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	b.config.MessagePerHour, b.config.MessagePerDay = perHour, 100
	admin := createUserWithRole(t, b, 301, "groupadmin", "admin")
	member := createUserWithRole(t, b, 7001, "member", "user")
	return b, stub, tg, admin, member
}

// sendGroupAlbum hands the member's album, its photos sent as ids, to b in
// that order, the first with caption, and waits until its window closed and
// the bot is idle.
func sendGroupAlbum(t *testing.T, b *Bot, member *models.User, group, caption string, ids ...int) {
	t.Helper()
	for i, id := range ids {
		c := ""
		if i == 0 {
			c = caption
		}
		b.handleUpdate(context.Background(), nil, groupAlbumItem(id, member, group, c))
	}
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAllIdle(t, b)
}

// The blind re-check's Q4, both clears: the member has spent the hour's one
// message; the album, its photos sent as 9 and 11 across the clear (10) and
// handled after it, 9 first, is refused at its flush: nothing of it is
// begun (no typing shown for it) or answered, its row goes for good, nothing
// is uploaded, and the member is told once, as for a message the rate limit
// refuses as it arrives. At fdd197a it was answered, at no token.
func TestAlbum_AnAlbumStraddlingAClearIsPutToTheRateLimitAtItsFlush(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range clearsAcrossAnAlbum {
		t.Run(c.name, func(t *testing.T) {
			b, stub, tg, admin, member := albumLimitBot(t, 1)
			logs := captureInfo(t)
			b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 3, member, "M3: the hour's one message"))
			waitAllIdle(t, b)
			require.Len(t, stub.requestBetas(), 1, "M3 is answered")
			from := admin
			if c.name == "member" {
				from = member
			}
			b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, from, c.text))
			waitAllIdle(t, b)
			sentBefore, actionsBefore := len(tg.sent()), len(tg.actions())

			const caption = "ALBUM: sent across the clear"
			sendGroupAlbum(t, b, member, "alb", caption, 9, 11)

			assert.Len(t, stub.requestBetas(), 1, "a member over the rate limit gets no album answered")
			assert.False(t, storedAnywhere(t, b, caption), "its row goes for good, as a refused album never stores one")
			assert.Zero(t, stub.uploadCount(), "nothing of it is uploaded")
			assert.Len(t, tg.actions(), actionsBefore, "nothing of it is begun: no typing shown for it")
			assert.Equal(t, []string{rateLimitNotice}, sentTexts(tg.sent)[sentBefore:], "the notice, once, and nothing else")
			assert.Contains(t, logs.String(), "refused by the rate limit at its flush")
			assert.NotContains(t, strings.Join(memoryIn(b, chatKey(groupChatID)), "\n"), caption)
		})
	}
}

// Under the limit the same album is answered, and takes the token at its
// flush: with one message an hour, the member's next message is refused.
// At fdd197a the album took none, and the next message was answered too.
func TestAlbum_AnAlbumStraddlingAClearTakesOneTokenAtItsFlush(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range clearsAcrossAnAlbum {
		t.Run(c.name, func(t *testing.T) {
			b, stub, tg, admin, member := albumLimitBot(t, 1)
			_ = captureInfo(t)
			from := admin
			if c.name == "member" {
				from = member
			}
			b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, from, c.text))
			waitAllIdle(t, b)

			sendGroupAlbum(t, b, member, "alb", "ALBUM: across the clear, under the limit", 9, 11)
			require.Len(t, stub.requestBetas(), 1, "the album is answered")
			assert.Equal(t, 2, stub.uploadCount(), "both photos")
			assert.Zero(t, noticesIn(sentTexts(tg.sent)))

			b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 12, member, "M12: over the hour's one message"))
			waitAllIdle(t, b)
			assert.Len(t, stub.requestBetas(), 1, "the album took the hour's one token: the next message is refused")
			assert.Equal(t, 1, noticesIn(sentTexts(tg.sent)), "and the member is told")
			assert.False(t, storedAnywhere(t, b, "M12: over the hour's one message"))
		})
	}
}

// An album its flush takes, each of its photos sent before the clear (8, 9)
// and handled after it, is cleared at no token, as before: the member's
// next message, the hour's one, is answered.
func TestAlbum_AnAlbumTheFlushClearsTakesNoToken(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range clearsAcrossAnAlbum {
		t.Run(c.name, func(t *testing.T) {
			b, stub, tg, admin, member := albumLimitBot(t, 1)
			_ = captureInfo(t)
			from := admin
			if c.name == "member" {
				from = member
			}
			b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, from, c.text))
			waitAllIdle(t, b)

			const caption = "ALBUM: sent before the clear"
			sendGroupAlbum(t, b, member, "alb", caption, 8, 9)
			assert.Empty(t, stub.requestBetas(), "the clear takes it")
			var live int64
			require.NoError(t, b.db.Model(&Message{}).Where("text = ?", caption).Count(&live).Error)
			assert.Zero(t, live)

			b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 12, member, "M12: the hour's one message"))
			waitAllIdle(t, b)
			assert.Len(t, stub.requestBetas(), 1, "the cleared album took no token")
			assert.Zero(t, noticesIn(sentTexts(tg.sent)))
		})
	}
}

// An album that paid as its first item arrived is never charged again: its
// photo sent after the clear (11) handled first, then the one sent before it
// (9). With two messages an hour, the album and the member's next message
// are both answered.
func TestAlbum_AnAlbumThatPaidAsItArrivedIsNotChargedAtItsFlush(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range clearsAcrossAnAlbum {
		t.Run(c.name, func(t *testing.T) {
			b, stub, tg, admin, member := albumLimitBot(t, 2)
			_ = captureInfo(t)
			from := admin
			if c.name == "member" {
				from = member
			}
			b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, from, c.text))
			waitAllIdle(t, b)

			sendGroupAlbum(t, b, member, "alb", "ALBUM: its later photo first", 11, 9)
			require.Len(t, stub.requestBetas(), 1, "the album is answered")

			b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 12, member, "M12: the hour's second message"))
			waitAllIdle(t, b)
			assert.Len(t, stub.requestBetas(), 2, "the album took one token, as it arrived")
			assert.Zero(t, noticesIn(sentTexts(tg.sent)))
		})
	}
}

// In a Business chat, a customer's album refused at its flush counts as
// refused there (noteRefused), as an album refused as it arrives does: a
// deletion of its items is not of messages the bot knows nothing of, and
// takes no possibly delivered reply. The customer's own /clear (10) falls
// between its photos (9, 11), as only a test can make it.
func TestAlbum_ACustomersAlbumRefusedAtItsFlushIsNotedAsRefused(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream(), candleFarmStream())
	b, tg := historyTestBot(t, stub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	b.config.MessagePerHour, b.config.MessagePerDay = 1, 100
	_ = captureInfo(t)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 3, customer, "CUSTOMER: the hour's one message"))
	waitAllIdle(t, b)
	require.Len(t, stub.requestBetas(), 1)
	b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 10, customer, "/clear"))
	waitAllIdle(t, b)
	sentBefore := len(tg.sent())

	const caption = "CUSTOMER ALBUM: across the clear"
	for i, id := range []int{9, 11} {
		c := ""
		if i == 0 {
			c = caption
		}
		b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{
			ID: id, Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer,
			BusinessConnectionID: "bc1", MediaGroupID: "balb", Caption: c,
			Photo: []models.PhotoSize{{FileID: "bp" + strconv.Itoa(id), Width: 1, Height: 1}},
		}})
	}
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAllIdle(t, b)

	assert.Len(t, stub.requestBetas(), 1, "not answered")
	assert.False(t, storedAnywhere(t, b, caption))
	assert.Equal(t, []string{rateLimitNotice}, sentTexts(tg.sent)[sentBefore:])
	assert.Empty(t, b.notOwn(convKey{businessConnectionID: "bc1", chatID: customer.ID}, []int{9, 11}),
		"its items count as refused in the Business chat")
}
