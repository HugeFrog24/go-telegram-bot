package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// R2 (blind #2, scoped F5; user decision D4): messages deleted in a Business
// chat leave it whoever sent them: the customer's messages, the owner's, the
// bot's replies (every message a reply was sent as) and its notices, and each
// photo of an album on its own. A deleted message's row is deleted for good,
// its text with it, and so are the Files API uploads of its photos.

// deletion is a deleted_business_messages update for chat of connection conn.
func deletion(conn string, chatID int64, ids ...int) *models.Update {
	return &models.Update{DeletedBusinessMessages: &models.BusinessMessagesDeleted{
		BusinessConnectionID: conn, Chat: models.Chat{ID: chatID, Type: models.ChatTypePrivate}, MessageIDs: ids}}
}

// numberSends makes every send return a message id of its own, from 1001.
// A send on a context already ended is refused, as the real client refuses
// it (recordSends).
func numberSends(mock *MockTelegramClient) *atomic.Int32 {
	var next atomic.Int32
	next.Store(1000)
	mock.SendMessageFunc = func(ctx context.Context, _ *bot.SendMessageParams) (*models.Message, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return &models.Message{ID: int(next.Add(1))}, nil
	}
	return &next
}

// storedAnywhere reports whether a row with text is in the database, soft
// deleted or not.
func storedAnywhere(t *testing.T, b *Bot, text string) bool {
	t.Helper()
	var n int64
	require.NoError(t, b.db.Unscoped().Model(&Message{}).Where("text = ?", text).Count(&n).Error)
	return n > 0
}

// HC2-37: a deletion of a message no row stands for any more (its row
// deleted by a path that left memory as it was): memory still loses it, by
// its Telegram id, and its tombstone is laid as before.
func TestDeleted_AMessageWithNoRowStillLeavesMemory(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	m := storeTgIn(t, b, shopChat, 21, "NO-ROW: delete me")
	storeTgIn(t, b, shopChat, 22, "KEPT")
	require.NoError(t, b.db.Exec("DELETE FROM messages WHERE id = ?", m.ID).Error)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
	waitAllIdle(t, b)

	held := strings.Join(memoryOf(b, shopChat), "\n")
	assert.NotContains(t, held, "NO-ROW", "out of memory")
	assert.Contains(t, held, "KEPT", "the message not deleted stays")
	assert.True(t, b.buried(shopChat, 21), "its tombstone is laid")
}

// Blind #2 inverted (P2): the customer deletes their message and the bot's
// reply to it: both leave memory and are deleted for good.
func TestDeleted_TheBotsReplyLeavesWithTheMessage(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	numberSends(b.tgBot.(*MockTelegramClient))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 10, customer, "SECRET-Q: where is the candle farm?"))
	waitAllIdle(t, b)
	require.Contains(t, memoryIn(b, shopChat), "Open the Farm tab.")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10, 1001))

	assert.Empty(t, memoryIn(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "Open the Farm tab."), "the reply's row is gone for good")
	assert.False(t, storedAnywhere(t, b, "SECRET-Q: where is the candle farm?"))
}

// RV1-5 inverted: the customer deletes only the bot's reply.
func TestDeleted_ABotReplyAloneLeaves(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, mtg := setupBotForTest(t, 123)
	useAnthropicStub(b, stub)
	oneConnection(t, b)
	next := numberSends(mtg)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 7, customer, "hello"))
	waitAllIdle(t, b)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, int(next.Load())))

	assert.Equal(t, []string{"hello"}, memoryIn(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "Open the Farm tab."))
}

// R2: deleting one message of a reply sent as several (one per answer
// block) takes the whole reply.
func TestDeleted_ASecondSegmentTakesTheWholeReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, evStream(evTextBlock(0, "PART ONE"), evTextBlock(1, "PART TWO"), evMessageEnd("end_turn")))
	b, _ := historyTestBot(t, stub)
	numberSends(b.tgBot.(*MockTelegramClient))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 10, customer, "tell me twice"))
	waitAllIdle(t, b)
	require.Equal(t, []string{"tell me twice", "PART ONE\n\nPART TWO"}, memoryIn(b, shopChat))

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 1002))

	assert.Equal(t, []string{"tell me twice"}, memoryIn(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "PART ONE\n\nPART TWO"))
}

// albumUpdates are the three photos of one album, the caption on the first.
func albumUpdates(ids ...int) []*models.Update {
	var ups []*models.Update
	for i, id := range ids {
		m := &models.Message{ID: id, Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer,
			BusinessConnectionID: "bc1", MediaGroupID: "alb", Photo: []models.PhotoSize{{FileID: "p" + strconv.Itoa(id), Width: 1, Height: 1}}}
		if i == 0 {
			m.Caption = "ALBUM"
		}
		ups = append(ups, &models.Update{BusinessMessage: m})
	}
	return ups
}

// albumRow is the album's row, deleted or not, or the zero row once it is
// gone for good.
func albumRow(t *testing.T, b *Bot, rowID uint) Message {
	t.Helper()
	var row Message
	_ = b.db.Unscoped().Where("id = ?", rowID).Find(&row).Error
	return row
}

// fileOf is the upload of album item id in row.
func fileOf(t *testing.T, row Message, id int) string {
	t.Helper()
	i := slices.Index(row.TelegramMessageIDs, id)
	require.GreaterOrEqual(t, i, 0, "item %d in %v", id, row.TelegramMessageIDs)
	require.Len(t, row.ImageFileIDs, len(row.TelegramMessageIDs))
	return row.ImageFileIDs[i]
}

// R2: deleting one photo of an album takes that photo out of the album's
// row and memory, and deletes its upload; deleting the photo with the
// caption takes the caption too; deleting every photo takes the row.
func TestDeleted_AnAlbumLosesItsPhotosOneByOne(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	stub.numberFiles = true
	b, _ := historyTestBot(t, stub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	for _, u := range albumUpdates(20, 21, 22) {
		b.handleUpdate(context.Background(), nil, u)
	}
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 10*time.Second, 10*time.Millisecond)
	waitAllIdle(t, b)
	row := storedRow(t, b, customer.ID, "ALBUM")
	require.Equal(t, []int{20, 21, 22}, row.TelegramMessageIDs, "each photo's message, in order")
	f20, f21, f22 := fileOf(t, row, 20), fileOf(t, row, 21), fileOf(t, row, 22)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21)) // the second photo

	row = albumRow(t, b, row.ID)
	assert.Equal(t, []string{f20, f22}, row.ImageFileIDs)
	assert.Equal(t, []int{20, 22}, row.TelegramMessageIDs)
	assert.Equal(t, "ALBUM", row.Text)
	assert.Equal(t, []string{"/v1/files/" + f21}, stub.deletedFiles())
	assert.Equal(t, [][]string{{f20, f22}}, memoryImages(b, shopChat))

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20)) // the captioned photo

	row = albumRow(t, b, row.ID)
	assert.Equal(t, []string{f22}, row.ImageFileIDs)
	assert.Empty(t, row.Text, "the caption went with its photo")
	assert.NotContains(t, memoryIn(b, shopChat), "ALBUM")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 22)) // the last one

	assert.Zero(t, albumRow(t, b, row.ID).ID, "the row is gone for good")
	assert.ElementsMatch(t, []string{"/v1/files/" + f21, "/v1/files/" + f20, "/v1/files/" + f22}, stub.deletedFiles())
	assert.Empty(t, memoryImages(b, shopChat))

	b.handleUpdate(context.Background(), nil, businessText("bc1", 30, customer, "NEXT"))
	waitAllIdle(t, b)
	assert.False(t, strings.Contains(string(stub.body(t, 1)), "file_stub"), "the next request holds none of them")
}

// memoryImages is the images of each message in conversation k's memory
// that has any.
func memoryImages(b *Bot, k convKey) [][]string {
	mem := b.getOrCreateChatMemory(k)
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	var images [][]string
	for _, m := range mem.Messages {
		if len(m.ImageFileIDs) > 0 {
			images = append(images, slices.Clone(m.ImageFileIDs))
		}
	}
	return images
}

// R2: an edit of an album's caption reaches the album, by the photo the
// caption is on (B4: its conversation, its message, its sender).
func TestDeleted_AnAlbumsCaptionIsEditedByItsPhoto(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	ups := albumUpdates(20, 21)
	ups[0].BusinessMessage.Caption, ups[1].BusinessMessage.Caption = "", "ALBUM on the second"
	for _, u := range ups {
		b.handleUpdate(context.Background(), nil, u)
	}
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 10*time.Second, 10*time.Millisecond)
	waitAllIdle(t, b)

	b.handleUpdate(context.Background(), nil, &models.Update{EditedBusinessMessage: &models.Message{
		ID: 21, Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
		Caption: "ALBUM, corrected"}})

	assert.Contains(t, memoryIn(b, shopChat), "ALBUM, corrected")
	assert.Contains(t, liveIn(t, b, shopChat), "ALBUM, corrected")
}

// R2: the owner's messages and the bot's notices are matched by their
// messages the same way, and deleted for good.
func TestDeleted_OwnerMessagesAndNoticesLeave(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	next := numberSends(b.tgBot.(*MockTelegramClient))
	b.handleUpdate(context.Background(), nil, ownerText(40, "OWNER: my private number is 555"))
	b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 41, customer, "/whoami"))
	notice := int(next.Load())
	require.Equal(t, 1001, notice)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 40, notice))

	assert.Empty(t, memoryIn(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "OWNER: my private number is 555"))
	var n int64
	require.NoError(t, b.db.Unscoped().Model(&Message{}).Where("text LIKE ?", "%Your Information%").Count(&n).Error)
	assert.Zero(t, n, "the notice's row is gone for good")
}

// S1 (blind r2 #1): a deletion never reaches a row stored before rows
// carried their conversation (a NULL connection). A Business chat's message
// ids are the business account's, and a legacy row of the same chat ID may
// be the customer's private chat with the bot, whose ids are the bot's: two
// numberings, so a match by chat and number can hit an unrelated row.
func TestDeleted_ALegacyRowOfTheChatStays(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	row := legacyRow(t, b, customer.ID, customer.ID, true, "LEGACY: old message of this chat ID")
	require.NoError(t, b.db.Model(&Message{}).Where("id = ?", row.ID).Update("telegram_message_id", 15).Error)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 15))

	stored, live := rowExists(t, b, row.ID)
	assert.True(t, stored && live)
}

// R2: a reply sent whole (a sticker's, an error's, a voice note's
// fallback; sendTurnReply), which was filed before it was sent until the bot
// recorded only what went out (H1), and is now filed once out, records its
// message: a deletion takes it too.
func TestDeleted_AReplyFiledBeforeItsSendLeavesToo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, evStream(evTextBlock(0, "😀"), evMessageEnd("end_turn")))
	b, _ := historyTestBot(t, stub)
	next := numberSends(b.tgBot.(*MockTelegramClient))
	b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 2,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
		Sticker: &models.Sticker{FileID: "stk", Emoji: "😀"}}})
	waitAllIdle(t, b)
	require.Equal(t, []string{"Sent a sticker: 😀", "😀"}, memoryIn(b, shopChat))

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, int(next.Load())))

	assert.Equal(t, []string{"Sent a sticker: 😀"}, memoryIn(b, shopChat))
}

// R2: when the self-heal strips an album's dead upload, the photos' messages
// stay aligned with the uploads left, so a later deletion still takes the
// right photo.
func TestDeleted_TheSelfHealKeepsAnAlbumsPhotosAligned(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ALBUM", true)
	row.ImageFileIDs, row.TelegramMessageIDs, row.TelegramMessageID = []string{"f20", "f21", "f22"}, []int{20, 21, 22}, 20
	require.NoError(t, b.storeMessage(&row))

	_, err := b.markFilesPendingCleanup(context.Background(), shopChat, []string{"f21"})
	require.NoError(t, err)

	got := albumRow(t, b, row.ID)
	assert.Equal(t, []string{"f20", "f22"}, got.ImageFileIDs)
	assert.Equal(t, []int{20, 22}, got.TelegramMessageIDs)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 22))
	assert.Equal(t, []string{"f20"}, albumRow(t, b, row.ID).ImageFileIDs)
}

// S14 (scoped r2 mutation S5): a message a /clear deleted softly, then
// deleted in the chat, is deleted for good: the deletion finds rows
// soft-deleted before too.
func TestDeleted_ASoftClearedMessageGoesForGood(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 10, customer, "SOFTLY CLEARED: my address"))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 11,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
		Text: "/clear", Entities: []models.MessageEntity{{Type: "bot_command", Offset: 0, Length: 6}}}})
	var row Message
	require.NoError(t, b.db.Unscoped().Where("text = ?", "SOFTLY CLEARED: my address").First(&row).Error)
	stored, live := rowExists(t, b, row.ID)
	require.True(t, stored && !live, "the /clear deleted it softly")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10))

	assert.False(t, storedAnywhere(t, b, "SOFTLY CLEARED: my address"), "deleted for good")
}

// S14 (scoped r2 mutation S6): a deleted photo whose upload could not be
// deleted keeps its row, soft-deleted, with the upload's file id, for a
// later /clear_hard to delete; its text goes now (D4).
func TestDeleted_APhotoWhoseUploadStaysKeepsItsFileIDs(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	stub.failDeletes = true
	b, _ := historyTestBot(t, stub)
	_ = captureErrors(t)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	b.handleUpdate(context.Background(), nil, rv2Photo(10, "PHOTO-SECRET: my passport"))
	waitAllIdle(t, b)
	row := storedRow(t, b, customer.ID, "PHOTO-SECRET: my passport")
	require.Len(t, row.ImageFileIDs, 1)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10))

	var kept Message
	require.NoError(t, b.db.Unscoped().Where("id = ?", row.ID).Find(&kept).Error)
	require.Equal(t, row.ID, kept.ID, "the row stays, for its upload")
	assert.True(t, kept.DeletedAt.Valid, "soft-deleted")
	assert.Equal(t, row.ImageFileIDs, kept.ImageFileIDs, "with the upload's file id")
	assert.Empty(t, kept.Text, "its text is gone")
	assert.NotContains(t, memoryIn(b, shopChat), "PHOTO-SECRET: my passport")
}

// S14: so does a photo /clear_hard deletes whose upload could not be
// deleted: its row keeps the file id, soft-deleted, and loses its text.
func TestClear_AClearHardKeepsAnUndeletedUploadsIDButNotItsText(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	stub.failDeletes = true
	b, _ := historyTestBot(t, stub)
	_ = captureErrors(t)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	user := &models.User{ID: 8613, Username: "photos"}
	b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: 10,
		Chat: models.Chat{ID: user.ID, Type: models.ChatTypePrivate}, From: user, Caption: "PHOTO-SECRET: my passport",
		Photo: []models.PhotoSize{{FileID: "p10", Width: 1, Height: 1}}}})
	waitAllIdle(t, b)
	row := storedRow(t, b, user.ID, "PHOTO-SECRET: my passport")

	b.handleUpdate(context.Background(), nil, privateCommand(user, 11, "/clear_hard"))

	var kept Message
	require.NoError(t, b.db.Unscoped().Where("id = ?", row.ID).Find(&kept).Error)
	require.Equal(t, row.ID, kept.ID, "the row stays, for its upload")
	assert.True(t, kept.DeletedAt.Valid)
	assert.Equal(t, row.ImageFileIDs, kept.ImageFileIDs)
	assert.Empty(t, kept.Text)
}

// S14 (scoped r2 mutation S13): the voice reply records the message it went
// out as: a deletion of it takes the reply.
func TestDeleted_AVoiceReplyLeavesWithItsAudio(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, evStream(evTextBlock(0, "Table booked."), evMessageEnd("end_turn")))
	b, _ := historyTestBot(t, stub)
	mock := b.tgBot.(*MockTelegramClient)
	grantUserScope(t, b, ScopeTTSUse) // customers may use voice here: in a Business chat everyone is an ordinary user (T8)
	(&voiceStubs{text: transcript}).install(t, b, mock)
	tts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "ID3-audio")
	}))
	t.Cleanup(tts.Close)
	b.ttsURL = tts.URL + "/"
	mock.SendAudioFunc = func(context.Context, *bot.SendAudioParams) (*models.Message, error) {
		return &models.Message{ID: 900}, nil
	}
	b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 5,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
		Voice: &models.Voice{FileID: "voice-file"}}})
	waitAllIdle(t, b)
	require.Equal(t, []string{transcript, "Table booked."}, memoryIn(b, shopChat))
	assert.Equal(t, []int{900}, storedRow(t, b, customer.ID, "Table booked.").TelegramMessageIDs)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 900))

	assert.Equal(t, []string{transcript}, memoryIn(b, shopChat), "the reply left with its audio")
	assert.False(t, storedAnywhere(t, b, "Table booked."))
}

// S3 (blind r2 #6): a deletion event of any size is applied. Telegram does
// not say how many messages one event may name; above SQLite's limit on
// query parameters one lookup of them all failed, and nothing was deleted.
// They are looked up in chunks.
func TestDeleted_AHugeDeletionEventIsApplied(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 10, customer, "SECRET-IN-BIG-DELETE"))
	waitAllIdle(t, b)
	errs := captureErrors(t)

	ids := []int{10}
	for i := 0; i < 17000; i++ {
		ids = append(ids, 100_000+i)
	}
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, ids...))

	assert.False(t, storedAnywhere(t, b, "SECRET-IN-BIG-DELETE"), "the message it names is deleted")
	assert.NotContains(t, memoryIn(b, shopChat), "SECRET-IN-BIG-DELETE")
	assert.NotContains(t, errs.String(), "too many SQL variables")
}

// S3: a reply sent as messages that fall in two of the lookup's chunks is
// one row: it is deleted once, its upload with it, and for good.
func TestDeleted_ARowNamedInTwoChunksGoesOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "", true)
	row.ImageFileIDs, row.TelegramMessageIDs, row.TelegramMessageID = []string{"f5", "f900"}, []int{5, 900}, 5
	require.NoError(t, b.storeMessage(&row))

	ids := make([]int, 0, 1000)
	for id := 1; id <= 1000; id++ {
		ids = append(ids, id)
	}
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, ids...))

	stored, _ := rowExists(t, b, row.ID)
	assert.False(t, stored, "deleted for good")
	assert.ElementsMatch(t, []string{"/v1/files/f5", "/v1/files/f900"}, stub.deletedFiles(), "each upload deleted once")
}

// S3 (blind r2 #7): message IDs of 0 or below name no message (0 is an
// ephemeral message's): a deletion naming them deletes nothing, not the rows
// that never recorded a message.
func TestDeleted_IDsOfZeroOrBelowNameNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	row := b.createMessage(shopChat, 0, "", "assistant", "OLD REPLY with no recorded id", false)
	require.NoError(t, b.storeMessage(&row))
	odd := b.createMessage(shopChat, customer.ID, customer.Username, "user", "a row with a negative id", true)
	odd.TelegramMessageID = -1
	require.NoError(t, b.storeMessage(&odd))

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 0, -1))

	stored, live := rowExists(t, b, row.ID)
	assert.True(t, stored && live, "a deletion of id 0 takes no row without a recorded message")
	stored, live = rowExists(t, b, odd.ID)
	assert.True(t, stored && live, "nor does one of a negative id")
	assert.False(t, b.buried(shopChat, -1), "and lays no tombstone")
}
