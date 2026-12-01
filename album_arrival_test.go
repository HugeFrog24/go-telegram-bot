package main

import (
	"context"
	"errors"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// T2 (blind r3 F2): an album's row, stored aside as its first photo arrives,
// names each photo's Telegram message as it arrives, so a deletion reaches
// it whatever becomes of the album: a deletion takes the photos it names out
// of the row, the caption with the photo it is on, and the row with its last
// photo. Before its uploads are recorded the row holds no upload, only the
// messages (S7: deleting one photo still takes that photo alone).

// albumCaptionRow is the row holding caption, deleted or not, or the zero
// row once it is gone for good.
func albumCaptionRow(t *testing.T, b *Bot, caption string) Message {
	t.Helper()
	var row Message
	require.NoError(t, b.db.Unscoped().Where("text = ?", caption).Limit(1).Find(&row).Error)
	return row
}

// sendAsideAlbum sends the album 10 (captioned) and 11 through bc1 and
// waits until its window closed and whatever it set off is over.
func sendAsideAlbum(t *testing.T, b *Bot, caption string) {
	t.Helper()
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 10, customer, "alb", caption))
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 11, customer, "alb", ""))
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAllIdle(t, b)
}

// businessAlbumItem is one photo of an album a customer sends in a Business
// chat of connection conn.
func businessAlbumItem(conn string, msgID int, from *models.User, group, caption string) *models.Update {
	return &models.Update{BusinessMessage: &models.Message{
		ID: msgID, Chat: models.Chat{ID: from.ID, Type: models.ChatTypePrivate}, From: from,
		BusinessConnectionID: conn, MediaGroupID: group, Caption: caption,
		Photo: []models.PhotoSize{{FileID: "p" + strconv.Itoa(msgID), Width: 1, Height: 1}},
	}}
}

// failDownloads makes every Telegram file download of b fail: a photo or an
// album then stays aside, its row naming its photos' messages, no upload.
func failDownloads(b *Bot) {
	b.tgBot.(*MockTelegramClient).GetFileFunc = func(context.Context, *bot.GetFileParams) (*models.File, error) {
		return nil, errors.New("telegram: 502 bad gateway")
	}
}

// Blind r3 F2 (TestProbeB3_RateLimitedAlbumCaptionSurvivesItsDeletion),
// superseded by B1-1: an album the rate limit refuses is never stored at
// all, so no caption of it is there for a deletion to miss.
func TestAlbum_ARateLimitedAlbumIsNeverStored(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 1, 100
	b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "CUSTOMER: first, answered"))
	waitAllIdle(t, b)

	sendAsideAlbum(t, b, "ALBUM-CAPTION-SECRET")
	assert.False(t, storedAnywhere(t, b, "ALBUM-CAPTION-SECRET"), "refused before it was stored")
	assert.Zero(t, albumCaptionRow(t, b, "ALBUM-CAPTION-SECRET").ID)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10, 11))
	waitAllIdle(t, b)
	assert.False(t, storedAnywhere(t, b, "ALBUM-CAPTION-SECRET"))
}

// T2: deleting the captioned photo of an album left aside takes its caption
// and that photo's message out of the row; the row goes with its last photo.
func TestAlbum_AnAsideAlbumLosesItsPhotosOneByOne(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	failDownloads(b)
	sendAsideAlbum(t, b, "ALBUM-CAPTION-SECRET")
	row := albumCaptionRow(t, b, "ALBUM-CAPTION-SECRET")
	require.NotZero(t, row.ID)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10))
	assert.False(t, storedAnywhere(t, b, "ALBUM-CAPTION-SECRET"), "the caption went with its photo")
	left := albumRow(t, b, row.ID)
	assert.Equal(t, []int{11}, left.TelegramMessageIDs, "the other photo's message stays")
	assert.Zero(t, left.TelegramMessageID)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 11))
	stored, _ := rowExists(t, b, row.ID)
	assert.False(t, stored, "the row goes with its last photo")
}

// T2: an album whose photos could not be downloaded keeps its row aside: the
// customer's deletion of the album takes it.
func TestAlbum_AnAlbumWhoseUploadFailedIsReachedByItsDeletion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	failDownloads(b)
	sendAsideAlbum(t, b, "ALBUM-CAPTION-SECRET")
	require.Contains(t, sentTexts(tg.sent), "Sorry, I couldn't process one of your images.")
	require.True(t, storedAnywhere(t, b, "ALBUM-CAPTION-SECRET"), "kept aside")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10, 11))
	waitAllIdle(t, b)
	assert.False(t, storedAnywhere(t, b, "ALBUM-CAPTION-SECRET"))
}

// T2 (with S1): an album still buffered when its connection is disabled is
// dropped, its row aside: the customer's deletion after the disable takes it.
func TestAlbum_AnAlbumADisableDroppedIsReachedByItsDeletion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 10, customer, "alb", "ALBUM-CAPTION-SECRET"))
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 11, customer, "alb", ""))
	b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAllIdle(t, b)
	require.True(t, storedAnywhere(t, b, "ALBUM-CAPTION-SECRET"), "kept aside")
	require.Empty(t, stub.requestBetas())

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10, 11))
	waitAllIdle(t, b)
	assert.False(t, storedAnywhere(t, b, "ALBUM-CAPTION-SECRET"))
}

// T2 (R1): the captioned photo of an album deleted before it arrived (its
// tombstone came first) takes its caption with it, even when the rest of the
// album then stays aside.
func TestAlbum_ACaptionDeletedBeforeItArrivedIsNotKept(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	failDownloads(b)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10))
	sendAsideAlbum(t, b, "ALBUM-CAPTION-SECRET")

	assert.False(t, storedAnywhere(t, b, "ALBUM-CAPTION-SECRET"), "the deleted photo's caption is not kept")
	var rows []Message
	require.NoError(t, b.db.Unscoped().Where("chat_id = ? AND is_user = ? AND aside = ?", customer.ID, true, true).Find(&rows).Error)
	for _, r := range rows {
		assert.NotContains(t, r.TelegramMessageIDs, 10, "nor its message")
	}
}

// Blind r4 P3 inverted (TestProbeB4_AlbumDeletedBeforeArrivalThenDisabled
// KeepsCaption): the deletion of an album's captioned first photo is handled
// before the photo, and the connection is disabled within the album's
// window, so the album is dropped unflushed: the caption is never kept, as
// the tombstone applies to the album's row when it is stored.
func TestAlbum_ACaptionDeletedBeforeItArrivedIsNotKeptAcrossADisable(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "hello"))
	waitAllIdle(t, b)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10))
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 10, customer, "alb", "DELETED-CAPTION passport 1234"))
	b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAllIdle(t, b)

	assert.False(t, storedAnywhere(t, b, "DELETED-CAPTION passport 1234"), "a caption deleted before it arrived is never kept")
}

// Blind r4 #2: an album dropped unflushed by a disable takes out of its row
// the photos a deletion left tombstones for but did not find in the row: the
// disable applies them before it drops the album.
func TestAlbum_ADisableAppliesTheTombstonesOfTheAlbumItDrops(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 10, customer, "alb", "ALBUM-CAPTION-SECRET"))
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 11, customer, "alb", ""))
	b.buryMessages(shopChat, []int{10}) // a deletion of the captioned photo whose lookup missed the row

	b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAllIdle(t, b)

	assert.False(t, storedAnywhere(t, b, "ALBUM-CAPTION-SECRET"), "the deleted photo's caption is not kept")
	assert.Empty(t, stub.requestBetas())
}

// V5: an album whose first photo was deleted before it arrived still answers
// its other photos, without the caption: the album's row is stored without
// the deleted photo, not deleted with it.
func TestAlbum_AnAlbumWhoseFirstPhotoWasDeletedFirstAnswersTheRest(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10))
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 10, customer, "alb", "DELETED-CAPTION"))
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 11, customer, "alb", ""))
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAllIdle(t, b)

	require.Len(t, stub.requestBetas(), 1, "the photo not deleted is answered")
	assert.False(t, storedAnywhere(t, b, "DELETED-CAPTION"))
	assert.NotContains(t, string(stub.body(t, 0)), "DELETED-CAPTION")
}

// Blind r4 #5 (V6): an album's later items are recorded on its row after
// albumBuffersMu is released: no write to the database holds the bot-wide
// album lock.
func TestAlbum_ItemsAreRecordedOutsideTheAlbumLock(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	var writes, underLock atomic.Int32
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:album_lock", func(*gorm.DB) {
		writes.Add(1)
		if !b.albumBuffersMu.TryLock() {
			underLock.Add(1)
			return
		}
		b.albumBuffersMu.Unlock()
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:album_lock") })

	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 10, customer, "alb", "ALBUM"))
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 11, customer, "alb", ""))
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 12, customer, "alb", ""))

	require.GreaterOrEqual(t, writes.Load(), int32(2), "the later items are recorded")
	assert.Zero(t, underLock.Load(), "none under the album lock")
	assert.ElementsMatch(t, []int{10, 11, 12}, albumCaptionRow(t, b, "ALBUM").TelegramMessageIDs)
	stopPendingTimers(b)
}

// Blind r4 #2: a disable applies to the album it drops a deletion its row
// did not name yet (the item was being recorded): only that item leaves
// the row, the caption on another one stays.
func TestAlbum_ADisableTakesOnlyTheItemsDeletedOfTheAlbumItDrops(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 10, customer, "alb", "ALBUM-CAPTION"))
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 11, customer, "alb", ""))
	b.buryMessages(shopChat, []int{11})

	b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAllIdle(t, b)

	row := albumCaptionRow(t, b, "ALBUM-CAPTION")
	assert.Equal(t, []int{10}, row.TelegramMessageIDs, "the deleted item leaves the row, the other stays")
}

// V6: a later item recorded after its album's uploads were (the write came
// late) adds nothing to the row: the uploads name every photo already.
func TestAlbum_AnItemRecordedAfterTheUploadsAddsNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ALBUM", true)
	row.ImageFileIDs, row.TelegramMessageIDs, row.TelegramMessageID = []string{"f10", "f11"}, []int{10, 11}, 10
	require.NoError(t, b.storeMessage(&row))

	b.recordAlbumItem(row.ID, shopChat, 11)

	assert.Equal(t, []int{10, 11}, albumRow(t, b, row.ID).TelegramMessageIDs)
}

// Blind r4 #2, the exit: an album whose captioned first photo was deleted
// before it arrived, and which is dropped unflushed (the process ends
// within its window, its tombstone with it), keeps no caption: the row is
// stored without it.
func TestAlbum_ACaptionDeletedBeforeItArrivedIsNotKeptAcrossAnExit(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10))
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 10, customer, "alb", "DELETED-CAPTION passport 1234"))
	stopPendingTimers(b) // the process ends: the album is never flushed, its tombstone gone with it

	assert.False(t, storedAnywhere(t, b, "DELETED-CAPTION passport 1234"), "a caption deleted before it arrived is never stored")
}

// Scoped r5 R5S-4 (F4): the deletion of an album's captioned first item is
// handled while the item's row is being stored: its tombstone goes down
// after the item's check, and its lookup runs before the row is inserted.
// The album is then never flushed (the process ends within its window): its
// caption is not kept, as the item's check is made again once the row is
// stored.
func TestAlbum_ACaptionDeletedWhileItsRowIsStoredIsNotKept(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "hello"))
	waitAllIdle(t, b)

	const caption = "RACE-CAPTION passport 1234"
	var fired atomic.Bool
	require.NoError(t, b.db.Callback().Create().Before("gorm:begin_transaction").Register("test:race_delete", func(db *gorm.DB) {
		if m, ok := db.Statement.Dest.(*Message); ok && m.Text == caption && fired.CompareAndSwap(false, true) {
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10)) // finds no row yet
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Create().Remove("test:race_delete") })
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 10, customer, "alb", caption))
	require.True(t, fired.Load())
	album, ok := b.takeAlbum(albumKey{conv: shopChat, mediaGroupID: "alb"})
	require.True(t, ok)
	album.timer.Stop() // the process ends: the album is never flushed

	assert.False(t, storedAnywhere(t, b, caption), "a caption deleted while its row was stored is never kept")
	row := albumRow(t, b, album.row.ID)
	assert.NotZero(t, row.ID, "the row stays, for the album's later items")
	assert.Zero(t, row.TelegramMessageID, "without the deleted item's message")
	assert.Empty(t, row.TelegramMessageIDs)
	assert.Empty(t, album.row.Text, "the album's copy agrees")
	assert.Empty(t, album.row.TelegramMessageIDs)
}
