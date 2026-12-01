package main

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// B1-1 (H3, EXT-4): a message the rate limit refuses is refused before
// anything of it is stored: no row and no memory entry. The sender is told
// once per ban, as before. The business owner's, a peer business's and the
// bot's own messages cost no token, as before.

// rowsOf is how many rows sender userID has, deleted or not.
func rowsOf(t *testing.T, b *Bot, userID int64) int64 {
	t.Helper()
	var n int64
	require.NoError(t, b.db.Unscoped().Model(&Message{}).Where("user_id = ?", userID).Count(&n).Error)
	return n
}

// overTheLimit is a bot whose sender user has used the hour's one message:
// their first message was answered.
func overTheLimit(t *testing.T, user *models.User) (*Bot, *anthropicStub, telegramRecord) {
	t.Helper()
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	b.config.MessagePerHour, b.config.MessagePerDay = 1, 100
	b.handleUpdate(context.Background(), nil, directText(1, user, "first, answered"))
	waitAllIdle(t, b)
	require.Len(t, stub.requestBetas(), 1)
	require.EqualValues(t, 1, rowsOf(t, b, user.ID))
	return b, stub, tg
}

// A text, a voice note, a sticker, media the bot does not read and a photo,
// each refused by the rate limit, store nothing and join nothing. The sender
// is told once.
func TestAdmission_ARateLimitedMessageStoresNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	user := &models.User{ID: 8501, Username: "flooder"}
	b, stub, tg := overTheLimit(t, user)
	private := models.Chat{ID: user.ID, Type: models.ChatTypePrivate}

	for _, m := range []*models.Message{
		{ID: 2, Chat: private, From: user, Text: "TEXT-OVER-THE-LIMIT"},
		{ID: 3, Chat: private, From: user, Voice: &models.Voice{FileID: "voice-file"}},
		{ID: 4, Chat: private, From: user, Sticker: &models.Sticker{FileID: "sticker-file", Emoji: "😀"}},
		{ID: 5, Chat: private, From: user, Document: &models.Document{FileID: "doc-file"}},
		{ID: 6, Chat: private, From: user, Caption: "PHOTO-OVER-THE-LIMIT", Photo: []models.PhotoSize{{FileID: "p6", Width: 1, Height: 1}}},
	} {
		b.handleUpdate(context.Background(), nil, &models.Update{Message: m})
	}
	waitAllIdle(t, b)

	assert.EqualValues(t, 1, rowsOf(t, b, user.ID), "no row for any refused message")
	assert.False(t, storedAnywhere(t, b, "TEXT-OVER-THE-LIMIT"))
	assert.False(t, storedAnywhere(t, b, "PHOTO-OVER-THE-LIMIT"))
	memory := memoryIn(b, chatKey(user.ID))
	require.NotEmpty(t, memory)
	assert.Equal(t, "first, answered", memory[0])
	assert.Len(t, memory, 2, "the first message and its reply: no memory entry for any refused message")
	assert.Zero(t, stub.uploadCount(), "the photo is not uploaded")
	assert.Len(t, stub.requestBetas(), 1, "nothing more is answered")
	assert.Equal(t, 1, noticesIn(sentTexts(tg.sent)), "one notice for the ban")
}

// Every item of an album the rate limit refuses is checked before it is
// buffered: none is stored, uploaded or answered, and the notice goes out
// once.
func TestAdmission_ARateLimitedAlbumStoresNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	user := &models.User{ID: 8502, Username: "albums"}
	b, stub, tg := overTheLimit(t, user)
	answered := len(tg.sent())

	for i, id := range []int{10, 11, 12} {
		caption := ""
		if i == 0 {
			caption = "ALBUM-OVER-THE-LIMIT"
		}
		b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: id,
			Chat: models.Chat{ID: user.ID, Type: models.ChatTypePrivate}, From: user, MediaGroupID: "alb", Caption: caption,
			Photo: []models.PhotoSize{{FileID: "p" + strconv.Itoa(id), Width: 1, Height: 1}}}})
		assert.EqualValues(t, 1, rowsOf(t, b, user.ID), "item %d is not stored as it arrives", id)
	}
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAllIdle(t, b)

	assert.EqualValues(t, 1, rowsOf(t, b, user.ID), "nor once the album's window closed")
	assert.False(t, storedAnywhere(t, b, "ALBUM-OVER-THE-LIMIT"))
	assert.Zero(t, stub.uploadCount(), "nothing is uploaded")
	assert.Len(t, stub.requestBetas(), 1)
	assert.Equal(t, []string{rateLimitNotice}, sentTexts(tg.sent)[answered:], "the notice, once, and nothing else")
	b.albumBuffersMu.Lock()
	assert.Empty(t, b.albumBuffers, "the refused album is forgotten once its window closed")
	b.albumBuffersMu.Unlock()
}

// An album admitted takes one token, at its first item, whatever number of
// items follows: as before, the album is one message to the limit.
func TestAdmission_AnAlbumTakesOneToken(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	stub.numberFiles = true
	b, tg := historyTestBot(t, stub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	b.config.MessagePerHour, b.config.MessagePerDay = 2, 100
	user := &models.User{ID: 8503, Username: "photos"}
	for _, id := range []int{20, 21, 22} {
		b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: id,
			Chat: models.Chat{ID: user.ID, Type: models.ChatTypePrivate}, From: user, MediaGroupID: "alb2",
			Photo: []models.PhotoSize{{FileID: "p" + strconv.Itoa(id), Width: 1, Height: 1}}}})
	}
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, directText(23, user, "and a question"))
	waitAllIdle(t, b)

	assert.Zero(t, noticesIn(sentTexts(tg.sent)), "the album took one token, the question the other")
	assert.Equal(t, 3, stub.uploadCount())
	assert.Len(t, stub.requestBetas(), 2)
}

// A text refused during one ban, an album and a photo refused during it:
// one notice in all.
func TestAdmission_TheNoticeGoesOutOncePerBan(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	user := &models.User{ID: 8504, Username: "mixed"}
	b, _, tg := overTheLimit(t, user)
	private := models.Chat{ID: user.ID, Type: models.ChatTypePrivate}

	b.handleUpdate(context.Background(), nil, directText(2, user, "over"))
	for _, id := range []int{3, 4} {
		b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: id, Chat: private, From: user,
			MediaGroupID: "alb3", Photo: []models.PhotoSize{{FileID: "p" + strconv.Itoa(id), Width: 1, Height: 1}}}})
	}
	b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: 5, Chat: private, From: user,
		Photo: []models.PhotoSize{{FileID: "p5", Width: 1, Height: 1}}}})
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAllIdle(t, b)

	assert.Equal(t, 1, noticesIn(sentTexts(tg.sent)))
	assert.EqualValues(t, 1, rowsOf(t, b, user.ID))
}

// The business owner's own messages, and another served business's, cost
// no token: however many there are, each is kept as context, no notice goes
// out, and the customer's message after them is answered.
func TestAdmission_OwnerAndPeerMessagesCostNoToken(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 1, 100
	const shopC = int64(4343)
	b.config.Business.AllowedConnectionUsers = append(b.config.Business.AllowedConnectionUsers, shopC)
	b.handleUpdate(context.Background(), nil, connectionUpdate("bcC", shopC, true))
	other := &models.User{ID: shopC, Username: "shopc"}

	for i := 0; i < 3; i++ {
		b.handleUpdate(context.Background(), nil, ownerText(30+i, "OWNER: note "+strconv.Itoa(i)))
		b.handleUpdate(context.Background(), nil, businessText("bc1", 40+i, other, "SHOP C: note "+strconv.Itoa(i)))
	}
	waitAllIdle(t, b)
	assert.EqualValues(t, 3, rowsOf(t, b, shop.ID), "each of the owner's messages is kept")
	assert.EqualValues(t, 3, rowsOf(t, b, shopC), "and each of the other business's")
	assert.Zero(t, noticesIn(sentTexts(tg.sent)))

	b.handleUpdate(context.Background(), nil, businessText("bc1", 50, customer, "CUSTOMER: and the price?"))
	waitAllIdle(t, b)
	require.Len(t, stub.requestBetas(), 1, "the customer's message is answered")
	assert.Zero(t, noticesIn(sentTexts(tg.sent)))
	// The owner as a sender of their own (here, in their private chat with
	// the bot) still has the hour's token: their hand messages took none.
	b.handleUpdate(context.Background(), nil, directText(60, shop, "the owner, in the direct chat"))
	waitAllIdle(t, b)
	assert.Len(t, stub.requestBetas(), 2)
	assert.Zero(t, noticesIn(sentTexts(tg.sent)))
}

// Refusing before storing keeps the deletion and clear checks first, as
// before: a message deleted before it arrived (its tombstone), or sent
// before a /clear but handled after it, from a sender over the limit, is
// not refused by the limit: it goes as the deletion or the clear took it,
// with no notice and no token.
func TestAdmission_DeletedAndClearedMessagesGoFirst(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("deleted before it arrived", func(t *testing.T) {
		stub := newAnthropicStub(t, candleFarmStream())
		b, tg := historyTestBot(t, stub)
		b.config.MessagePerHour, b.config.MessagePerDay = 1, 100
		b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "CUSTOMER: first, answered"))
		waitAllIdle(t, b)

		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2))
		b.handleUpdate(context.Background(), nil, businessText("bc1", 2, customer, "CUSTOMER: DELETED-FIRST"))
		waitAllIdle(t, b)

		assert.False(t, storedAnywhere(t, b, "CUSTOMER: DELETED-FIRST"))
		assert.Zero(t, noticesIn(sentTexts(tg.sent)), "the deletion took it: no notice")
		b.handleUpdate(context.Background(), nil, businessText("bc1", 3, customer, "CUSTOMER: over the limit"))
		waitAllIdle(t, b)
		assert.Equal(t, 1, noticesIn(sentTexts(tg.sent)), "the next one starts the ban, and is told")
		assert.False(t, storedAnywhere(t, b, "CUSTOMER: over the limit"))
	})
	t.Run("sent before a clear", func(t *testing.T) {
		stub := newAnthropicStub(t, candleFarmStream())
		b, tg := historyTestBot(t, stub)
		b.config.MessagePerHour, b.config.MessagePerDay = 1, 100
		user := &models.User{ID: 8505, Username: "clearer"}
		b.handleUpdate(context.Background(), nil, directText(1, user, "first, answered"))
		waitAllIdle(t, b)

		b.handleUpdate(context.Background(), nil, privateCommand(user, 20, "/clear"))
		b.handleUpdate(context.Background(), nil, directText(19, user, "SENT-BEFORE-THE-CLEAR"))
		waitAllIdle(t, b)

		assert.Equal(t, []string{clearedNotice}, sentTexts(tg.sent)[1:], "no rate-limit notice")
		var live int64
		require.NoError(t, b.db.Model(&Message{}).Where("text = ?", "SENT-BEFORE-THE-CLEAR").Count(&live).Error)
		assert.Zero(t, live, "it went as the clear took the rest")
		b.handleUpdate(context.Background(), nil, directText(21, user, "over the limit"))
		waitAllIdle(t, b)
		assert.Equal(t, 1, noticesIn(sentTexts(tg.sent)))
	})
	t.Run("an album sent before a clear", func(t *testing.T) {
		stub := newAnthropicStub(t, candleFarmStream())
		b, tg := historyTestBot(t, stub)
		serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
		b.config.MessagePerHour, b.config.MessagePerDay = 1, 100
		user := &models.User{ID: 8506, Username: "albumclearer"}
		b.handleUpdate(context.Background(), nil, directText(1, user, "first, answered"))
		waitAllIdle(t, b)

		b.handleUpdate(context.Background(), nil, privateCommand(user, 30, "/clear"))
		for i, id := range []int{28, 29} {
			caption := ""
			if i == 0 {
				caption = "ALBUM-SENT-BEFORE-THE-CLEAR"
			}
			b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: id,
				Chat: models.Chat{ID: user.ID, Type: models.ChatTypePrivate}, From: user, MediaGroupID: "alb-c", Caption: caption,
				Photo: []models.PhotoSize{{FileID: "p" + strconv.Itoa(id), Width: 1, Height: 1}}}})
		}
		time.Sleep(albumFlushWindow + 300*time.Millisecond)
		waitAllIdle(t, b)

		assert.Equal(t, []string{clearedNotice}, sentTexts(tg.sent)[1:], "no rate-limit notice")
		var live int64
		require.NoError(t, b.db.Model(&Message{}).Where("text = ?", "ALBUM-SENT-BEFORE-THE-CLEAR").Count(&live).Error)
		assert.Zero(t, live, "it went as the clear took the rest")
		assert.Zero(t, stub.uploadCount())
	})
}
