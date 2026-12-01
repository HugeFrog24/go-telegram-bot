package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// R1 (blind #1): go-telegram/bot runs each update of a getUpdates batch on
// a goroutine of its own, so a deletion can be handled before the message it
// deletes is stored. The deletion leaves a tombstone, which the message's
// path checks once its row is stored and again as it joins: a message
// deleted that way is deleted for good (D4), never joins and is never
// answered; its uploads go; an edit of it does nothing.

// slowLookups makes every getBusinessConnection take a round trip, as after
// a restart, when the connection is not cached yet.
func slowLookups(mock *MockTelegramClient) {
	mock.GetBusinessConnectionFunc = func(_ context.Context, p *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		time.Sleep(20 * time.Millisecond)
		id, _ := p.BusinessConnectionID.(string)
		return &models.BusinessConnection{ID: id, User: models.User{ID: testShopID}, IsEnabled: true, Rights: fullBusinessRights()}, nil
	}
}

// Blind #1 inverted (P1): the deletion is handled first.
func TestTombstone_ADeletionBeforeItsMessage(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 50))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 50, customer, "DELETED-SECRET: my card is 4111"))
	waitAllIdle(t, b)

	assert.False(t, storedAnywhere(t, b, "DELETED-SECRET: my card is 4111"), "not stored")
	assert.Empty(t, memoryIn(b, shopChat))
	assert.Empty(t, stub.requestBetas(), "nor answered")
	assert.Empty(t, tg.sent())
}

// Blind #1 inverted (P1b): after a restart the connection is not cached,
// and the message and its deletion run on goroutines of their own: the
// message never survives, in any of the rounds.
func TestTombstone_ADeletionRacingItsMessageAfterARestart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const rounds = 10
	survived := 0
	for i := 0; i < rounds; i++ {
		stub := newAnthropicStub(t, candleFarmStream())
		b, _ := historyTestBot(t, stub)
		slowLookups(b.tgBot.(*MockTelegramClient))
		var wg sync.WaitGroup
		for _, u := range []*models.Update{
			businessText("bc1", 60, customer, "OOPS-WRONG-CHAT: private stuff"),
			deletion("bc1", customer.ID, 60),
		} {
			wg.Add(1)
			go func(u *models.Update) { defer wg.Done(); b.handleUpdate(context.Background(), nil, u) }(u)
		}
		wg.Wait()
		waitAllIdle(t, b)
		if storedAnywhere(t, b, "OOPS-WRONG-CHAT: private stuff") || len(stub.requestBetas()) > 0 {
			survived++
		}
	}
	assert.Zero(t, survived, "the deleted message survived its deletion in %d of %d rounds", survived, rounds)
}

// R1: a deletion before the album it deletes: the album is never stored,
// uploaded or answered; a deletion of one of its photos leaves the others.
func TestTombstone_ADeletionBeforeItsAlbum(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, tc := range []struct {
		name    string
		deleted []int
		photos  int
	}{
		{"every photo", []int{20, 21, 22}, 0},
		{"one photo", []int{21}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			stub.numberFiles = true
			b, _ := historyTestBot(t, stub)
			serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)

			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, tc.deleted...))
			for _, u := range albumUpdates(20, 21, 22) {
				b.handleUpdate(context.Background(), nil, u)
			}
			time.Sleep(albumFlushWindow + 200*time.Millisecond)
			waitAllIdle(t, b)

			assert.Equal(t, tc.photos, stub.uploadCount(), "only the photos left are uploaded")
			if tc.photos == 0 {
				assert.Empty(t, stub.requestBetas())
				var n int64
				require.NoError(t, b.db.Unscoped().Model(&Message{}).Count(&n).Error)
				assert.Zero(t, n, "nothing of it is stored")
				return
			}
			require.Len(t, stub.requestBetas(), 1)
			row := storedRow(t, b, customer.ID, "ALBUM")
			assert.Equal(t, []int{20, 22}, row.TelegramMessageIDs)
			assert.Len(t, row.ImageFileIDs, 2)
		})
	}
}

// R1: a deletion before the owner's message it deletes.
func TestTombstone_ADeletionBeforeAnOwnerMessage(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 70))
	b.handleUpdate(context.Background(), nil, ownerText(70, "OWNER: my private number is 555"))

	assert.False(t, storedAnywhere(t, b, "OWNER: my private number is 555"))
	assert.Empty(t, memoryIn(b, shopChat))
}

// R1: a deletion of the bot's reply, handled before the reply is filed (in
// segment mode the reply is filed once its last segment is out): the
// reply's row finds the deletion, and goes.
func TestTombstone_ADeletionOfAReplyBeforeItIsFiled(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, evStream(evTextBlock(0, "PART ONE"), evTextBlock(1, "PART TWO"), evMessageEnd("end_turn")), 4)
	b, _ := historyTestBot(t, stub)
	next := numberSends(b.tgBot.(*MockTelegramClient))
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 10, customer, "tell me twice"))
	}()
	require.Eventually(t, func() bool { return next.Load() == 1001 }, 5*time.Second, time.Millisecond, "the first segment is out")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 1001))
	open()
	<-done
	waitAllIdle(t, b)

	assert.Equal(t, []string{"tell me twice"}, memoryIn(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "PART ONE\n\nPART TWO"))
}

// R1: an edit of a deleted message does nothing.
func TestTombstone_AnEditOfADeletedMessageDoesNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	logged := captureInfo(t)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 50, customer, "CUSTOMER: price?"))
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 50))

	b.handleUpdate(context.Background(), nil, &models.Update{EditedBusinessMessage: &models.Message{
		ID: 50, Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
		Text: "CUSTOMER: price, edited"}})

	assert.Empty(t, memoryIn(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "CUSTOMER: price, edited"))
	assert.NotContains(t, logged.String(), "re-armed")
}

// R1 and S2: the tombstones are bounded: each lasts tombstoneTTL, and a
// connection keeps at most tombstoneQuota of its own, its oldest dropped
// first.
func TestTombstone_TheyAreBounded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	clock := b.clock.(*MockClock)
	b.buryMessages(shopChat, []int{1})
	assert.True(t, b.buried(shopChat, 1))
	assert.False(t, b.buried(convKey{businessConnectionID: "bc2", chatID: customer.ID}, 1), "by connection, chat and message")

	clock.Advance(tombstoneTTL + time.Second)
	assert.False(t, b.buried(shopChat, 1), "expired")

	for i := 0; i < tombstoneQuota+10; i++ {
		b.buryMessages(shopChat, []int{100 + i})
	}
	assert.LessOrEqual(t, tombstoneCount(b), tombstoneQuota)
	assert.False(t, b.buried(shopChat, 100), "the oldest went first")
	assert.True(t, b.buried(shopChat, 100+tombstoneQuota+9))
}

// tombstoneCount is how many tombstones b keeps, provisional ones included.
func tombstoneCount(b *Bot) int {
	b.tombstonesMu.Lock()
	defer b.tombstonesMu.Unlock()
	return len(b.tombstonesLocked().all)
}

// S2 (blind r2 #5 inverted, probe 4): a stranger's deletion of more
// messages of its own chat than the bot keeps tombstones for crowds out no
// tombstone of a connection the bot serves: a deleted message handled after
// its deletion (the R1 race) is still never stored or answered.
func TestTombstone_AStrangersFloodLeavesTheOthers(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	strangerLookups(b.tgBot.(*MockTelegramClient))
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 50)) // the customer's deletion lands first
	require.True(t, b.buried(shopChat, 50))

	ids := idsFrom(1_000_000, b.tombstoneCap()+provisionalTombstoneCap)
	b.handleUpdate(context.Background(), nil, deletion("evil", victimID, ids...))

	assert.True(t, b.buried(shopChat, 50), "the customer's tombstone stays")
	b.handleUpdate(context.Background(), nil, businessText("bc1", 50, customer, "DELETED-BUT-RACED: my passport no. X123"))
	waitAllIdle(t, b)
	assert.False(t, storedAnywhere(t, b, "DELETED-BUT-RACED: my passport no. X123"))
	assert.Empty(t, stub.requestBetas())
}

// S2: a flood of deletions through one served connection crowds out no
// other's tombstones: it keeps its newest tombstoneChatQuota of its own in
// that chat.
func TestTombstone_AServedConnectionsFloodLeavesAnothers(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 50))
	flooder := convKey{businessConnectionID: "bc2", chatID: customer.ID}
	ids := idsFrom(1_000_000, b.tombstoneCap())

	b.handleUpdate(context.Background(), nil, deletion("bc2", customer.ID, ids...))

	assert.True(t, b.buried(shopChat, 50), "the other connection's tombstone stays")
	assert.True(t, b.buried(flooder, ids[len(ids)-1]), "the flooder keeps its newest")
	assert.False(t, b.buried(flooder, ids[len(ids)-tombstoneChatQuota-1]), "and no more than its chat's quota")
	assert.Equal(t, tombstoneChatQuota+1, tombstoneCount(b))
}

// S2: with every tombstone the bot may keep (tombstoneCap) held by
// connections within their quotas (more connections than the users who may
// connect it: a connection made again), another connection's deletion
// evicts none of theirs: it lays none until some expire.
func TestTombstone_TheCapEvictsNoOtherConnections(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	full := b.tombstoneCap() / tombstoneQuota
	for c := 0; c < full; c++ {
		for chat := int64(1); chat <= tombstoneQuota/tombstoneChatQuota; chat++ {
			b.buryMessages(convKey{businessConnectionID: "full-" + strconv.Itoa(c), chatID: chat}, idsFrom(1, tombstoneChatQuota))
		}
	}
	require.Equal(t, b.tombstoneCap(), tombstoneCount(b))

	b.buryMessages(shopChat, []int{7})

	assert.Equal(t, b.tombstoneCap(), tombstoneCount(b), "within the cap")
	assert.False(t, b.buried(shopChat, 7), "it laid none")
	for c := 0; c < full; c++ {
		k := convKey{businessConnectionID: "full-" + strconv.Itoa(c), chatID: 1}
		assert.True(t, b.buried(k, 1), "connection %d keeps its oldest", c)
	}
	b.clock.(*MockClock).Advance(tombstoneTTL + time.Second)
	b.buryMessages(shopChat, []int{8})
	assert.True(t, b.buried(shopChat, 8), "once the others expire there is room")
	assert.Equal(t, 1, tombstoneCount(b), "the expired went")
}

// R1 (the older sibling race): a message sent before a /clear but handled
// after it (both of one batch) is treated as cleared: it never joins, is
// never answered, and its row is deleted as the clear deleted the rest. In
// a shared chat, an own clear covers only its sender's earlier messages.
func TestClear_AMessageSentBeforeTheClearButHandledAfterIsCleared(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	user := &models.User{ID: 8601, Username: "sibling"}

	b.handleUpdate(context.Background(), nil, privateCommand(user, 20, "/clear_hard"))
	b.handleUpdate(context.Background(), nil, directText(19, user, "OLDER: sent before the clear"))
	b.handleUpdate(context.Background(), nil, directText(21, user, "NEWER: sent after the clear"))
	waitAllIdle(t, b)

	assert.Equal(t, []string{"NEWER: sent after the clear", "Open the Farm tab."}, memoryIn(b, chatKey(user.ID)))
	assert.False(t, storedAnywhere(t, b, "OLDER: sent before the clear"), "deleted for good, as by the /clear_hard")
	require.Len(t, stub.requestBetas(), 1)
	assert.NotContains(t, string(stub.body(t, 0)), "OLDER")
}

func TestClear_AnOwnClearCoversOnlyItsSendersOlderSiblings(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100

	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 50, mallory, "/clear"))
	b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 49, mallory, "MALLORY: older"))
	b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 48, alice, "ALICE: older still"))
	waitAllIdle(t, b)

	texts := strings.Join(memoryTexts(b, groupChatID), "|")
	assert.NotContains(t, texts, "MALLORY: older", "mallory's older message is cleared")
	assert.Contains(t, texts, "ALICE: older still", "alice's is not hers to clear")
	var row Message
	require.NoError(t, b.db.Unscoped().Where("text = ?", "MALLORY: older").First(&row).Error)
	stored, live := rowExists(t, b, row.ID)
	assert.True(t, stored && !live, "soft-deleted, as the /clear deleted the rest")
	assert.Len(t, stub.requestBetas(), 1)
}

// R1: a photo of an album deleted while the album downloads, before the
// album's row names its photos: the photo is not uploaded (C1: each photo
// is checked on its own once downloaded), the row is recorded without it,
// and the others are answered.
func TestTombstone_ADeletionDuringAnAlbumsUpload(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	stub.numberFiles = true
	b, _ := historyTestBot(t, stub)
	release := make(chan struct{})
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), release)
	for _, u := range albumUpdates(20, 21, 22) {
		b.handleUpdate(context.Background(), nil, u)
	}
	time.Sleep(albumFlushWindow + 100*time.Millisecond) // flushed: its photos download

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
	close(release)
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 10*time.Second, 10*time.Millisecond)
	waitAllIdle(t, b)

	row := storedRow(t, b, customer.ID, "ALBUM")
	assert.Equal(t, []int{20, 22}, row.TelegramMessageIDs)
	assert.Len(t, row.ImageFileIDs, 2)
	assert.Equal(t, 2, stub.uploadCount(), "the deleted photo is not uploaded")
	assert.Empty(t, stub.deletedFiles(), "so nothing of it has to go again")
	assert.Equal(t, 2, strings.Count(string(stub.body(t, 0)), `"type":"image"`), "the request has the two photos left")
}

// R1: a deletion before the photo it deletes: the photo is never uploaded.
func TestTombstone_ADeletionBeforeItsPhoto(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 6))
	b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 6,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
		Photo: []models.PhotoSize{{FileID: "p6", Width: 1, Height: 1}}, Caption: "PHOTO"}})
	waitAllIdle(t, b)

	assert.Zero(t, stub.uploadCount())
	assert.Empty(t, stub.requestBetas())
	assert.False(t, storedAnywhere(t, b, "PHOTO"))
}

// R1: a reply sent whole (a sticker's; sendTurnReply) whose message is
// deleted as soon as it is out, before its row is filed with it: the row's
// own check finds the deletion.
func TestTombstone_ADeletionOfAReplyAsItIsSent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, evStream(evTextBlock(0, "😀"), evMessageEnd("end_turn")))
	b, _ := historyTestBot(t, stub)
	mock := b.tgBot.(*MockTelegramClient)
	mock.SendMessageFunc = func(context.Context, *bot.SendMessageParams) (*models.Message, error) {
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 1001)) // deleted at once
		return &models.Message{ID: 1001}, nil
	}

	b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 2,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
		Sticker: &models.Sticker{FileID: "stk", Emoji: "😀"}}})
	waitAllIdle(t, b)

	assert.Equal(t, []string{"Sent a sticker: 😀"}, memoryIn(b, shopChat))
	var n int64
	require.NoError(t, b.db.Unscoped().Model(&Message{}).Where("is_user = ? AND aside = ?", false, false).Count(&n).Error)
	assert.Zero(t, n, "the reply's row is gone")
}

// R1: a photo of an album deleted while the album waits for its turn, after
// its row was recorded: the album joins without it.
func TestTombstone_ADeletionWhileAnAlbumWaitsForItsTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	stub.numberFiles = true
	b, _ := historyTestBot(t, stub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	textDone := make(chan struct{})
	go func() {
		defer close(textDone)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 10, customer, "TEXT first"))
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, time.Millisecond)
	for _, u := range albumUpdates(20, 21, 22) {
		b.handleUpdate(context.Background(), nil, u)
	}
	waitForMediaWaiter(t, b, customer.ID) // uploaded and recorded, waiting for the chat

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
	open()
	<-textDone
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 2 }, 10*time.Second, 10*time.Millisecond)
	waitAllIdle(t, b)

	assert.Equal(t, 2, strings.Count(string(stub.body(t, 1)), `"type":"image"`), "the album's request has the two photos left")
	assert.Equal(t, []int{20, 22}, storedRow(t, b, customer.ID, "ALBUM").TelegramMessageIDs)
}

// R1 with R15: deletions through a connection the bot knows it may not
// serve (a stranger's) lay no tombstones: they cannot crowd out the ones of
// the connections it serves, and there is nothing of theirs to delete.
func TestTombstone_AStrangersDeletionsLayNone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	const stranger = int64(5555)
	b.handleUpdate(context.Background(), nil, connectionUpdate("stranger-1", stranger, true))

	b.handleUpdate(context.Background(), nil, deletion("stranger-1", 9999, 1, 2, 3))

	assert.Zero(t, tombstoneCount(b))
}

// strangerID is a Premium user who connected the bot to their business
// account, and whom it does not serve; victimID has an old private chat with
// the bot.
const (
	strangerID = int64(6666)
	victimID   = int64(8500)
)

// strangerLookups makes connection "evil" the stranger's, and counts its
// lookups.
func strangerLookups(mock *MockTelegramClient) *atomic.Int32 {
	var n atomic.Int32
	prev := mock.GetBusinessConnectionFunc
	mock.GetBusinessConnectionFunc = func(ctx context.Context, p *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		if id, _ := p.BusinessConnectionID.(string); id == "evil" {
			n.Add(1)
			return &models.BusinessConnection{ID: id, User: models.User{ID: strangerID}, IsEnabled: true, Rights: fullBusinessRights()}, nil
		}
		return prev(ctx, p)
	}
	return &n
}

// S1 (blind r2 #1 inverted, probe 1): a deletion through a connection the
// bot has not cached (after a restart, or once it was evicted) is looked up
// first; through a stranger's, it lays no tombstones and reaches no one
// else's rows: the victim's old private-chat rows with the same message ids
// stay, and so does their upload.
func TestDeleted_AnUnknownStrangersDeletionReachesNoOneElse(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	lookups := strangerLookups(b.tgBot.(*MockTelegramClient))
	mine := legacyRow(t, b, victimID, victimID, true, "VICTIM LEGACY: my old private chat", "file_victim_photo")
	require.NoError(t, b.db.Model(&Message{}).Where("id = ?", mine.ID).Update("telegram_message_id", 3).Error)
	reply := legacyRow(t, b, victimID, 0, false, "VICTIM LEGACY: the bot's old reply")
	require.NoError(t, b.db.Model(&Message{}).Where("id = ?", reply.ID).Update("telegram_message_id", 4).Error)

	b.handleUpdate(context.Background(), nil, deletion("evil", victimID, 3, 4))

	for _, id := range []uint{mine.ID, reply.ID} {
		stored, live := rowExists(t, b, id)
		assert.True(t, stored && live, "row %d stays", id)
	}
	assert.Empty(t, stub.deletedFiles(), "and its upload")
	assert.Equal(t, int32(1), lookups.Load(), "the connection was looked up")
	assert.False(t, b.buried(convKey{businessConnectionID: "evil", chatID: victimID}, 3), "no tombstone for a stranger")
}

// S1 (probe 1, contrast): a stranger's connection already cached is not
// looked up again, and its deletion reaches nothing either.
func TestDeleted_ACachedStrangersDeletionReachesNoOneElse(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, mtg := setupBotForTest(t, 123)
	_ = captureInfo(t)
	lookups := strangerLookups(mtg)
	row := legacyRow(t, b, victimID, victimID, true, "VICTIM LEGACY")
	require.NoError(t, b.db.Model(&Message{}).Where("id = ?", row.ID).Update("telegram_message_id", 3).Error)
	b.handleUpdate(context.Background(), nil, &models.Update{ID: 1, BusinessConnection: &models.BusinessConnection{
		ID: "evil", User: models.User{ID: strangerID}, IsEnabled: true, Rights: fullBusinessRights()}})

	b.handleUpdate(context.Background(), nil, deletion("evil", victimID, 3))

	stored, live := rowExists(t, b, row.ID)
	assert.True(t, stored && live)
	assert.Zero(t, lookups.Load())
}

// S1 (blind r2 #1 inverted, probe 1b): a served business's deletion never
// takes a legacy row of the customer's private chat with the bot that
// happens to have the same number.
func TestDeleted_AServedBusinessesDeletionLeavesPrivateChatLegacyRows(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	private := legacyRow(t, b, customer.ID, customer.ID, true, "PRIVATE-CHAT LEGACY: unrelated to any business")
	require.NoError(t, b.db.Model(&Message{}).Where("id = ?", private.ID).Update("telegram_message_id", 7).Error)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 7))

	stored, live := rowExists(t, b, private.ID)
	assert.True(t, stored && live)
	assert.True(t, b.buried(shopChat, 7), "a served connection's deletion lays its tombstone")
}

// S1 (blind r2 #2 inverted, probe 2): once the operator stops serving a
// business (taken off the allowlist, then a restart), its customers'
// deletions still take their messages, stored while the bot served it: rows
// of the connection exist only if it did. No tombstones are laid.
func TestDeleted_ADeallowlistedConnectionsDeletionsStillApply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 10, customer, "SECRET-CARD: 4111 1111 1111 1111"))
	waitAllIdle(t, b)
	require.True(t, storedAnywhere(t, b, "SECRET-CARD: 4111 1111 1111 1111"))

	b.config.Business.AllowedConnectionUsers = nil
	b.businessConnsMu.Lock()
	b.businessConns = map[string]businessConn{}
	b.businessConnsMu.Unlock()
	b.handleUpdate(context.Background(), nil, businessText("bc1", 11, customer, "hello?")) // refused, and cached

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10))

	assert.False(t, storedAnywhere(t, b, "SECRET-CARD: 4111 1111 1111 1111"), "the customer's deletion took it")
	assert.False(t, b.buried(shopChat, 10), "no tombstone: nothing new is stored through it")
}

// S1: a disabled connection's deletions still take its rows, and lay no
// tombstones.
func TestDeleted_ADisabledConnectionsDeletionsStillApply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 10, customer, "SECRET: before the disable"))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10))

	assert.False(t, storedAnywhere(t, b, "SECRET: before the disable"))
	assert.False(t, b.buried(shopChat, 10))
}

// S1: when the connection of a deletion cannot be looked up, its rows are
// still deleted, no tombstones are laid, and the bot logs it by its IDs.
func TestDeleted_AConnectionThatCannotBeLookedUpStillLosesItsRows(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	mtg := b.tgBot.(*MockTelegramClient)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 10, customer, "SECRET: then a restart"))
	waitAllIdle(t, b)
	b.businessConnsMu.Lock()
	b.businessConns = map[string]businessConn{} // a restart
	b.businessConnsMu.Unlock()
	mtg.GetBusinessConnectionFunc = func(context.Context, *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		return nil, bot.ErrorForbidden
	}
	errs := captureErrors(t)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10))

	assert.False(t, storedAnywhere(t, b, "SECRET: then a restart"))
	assert.False(t, b.buried(shopChat, 10))
	assert.Contains(t, errs.String(), "bc1")
	assert.Contains(t, errs.String(), fmt.Sprintf("chat %d", customer.ID))
	assert.NotContains(t, errs.String(), "SECRET")
}

// gateDownloads serves the Telegram files, holding every download until
// release is closed; entered is closed at the first one.
func gateDownloads(t *testing.T, mock *MockTelegramClient) (entered, release chan struct{}) {
	entered, release = make(chan struct{}), make(chan struct{})
	serveTelegramFiles(t, mock, release)
	inner := mock.GetFileFunc
	var once sync.Once
	mock.GetFileFunc = func(ctx context.Context, p *bot.GetFileParams) (*models.File, error) {
		once.Do(func() { close(entered) })
		return inner(ctx, p)
	}
	return entered, release
}

// S7 (scoped r2 F2, RV2-C): the customer deletes the first photo of an album
// still being buffered. The album's row names no message until its uploads
// are recorded (a tombstone covers that time), so only that photo goes: the
// other two are answered.
func TestTombstone_DeletingTheFirstPhotoOfABufferedAlbum(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	stub.numberFiles = true
	b, _ := historyTestBot(t, stub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	for _, u := range albumUpdates(20, 21, 22) {
		b.handleUpdate(context.Background(), nil, u)
	}

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20)) // within the album's window

	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, albumFlushWindow+5*time.Second, 10*time.Millisecond,
		"photos 21 and 22 are answered")
	waitAllIdle(t, b)
	assert.Equal(t, 2, strings.Count(string(stub.body(t, 0)), `"type":"image"`))
	assert.NotContains(t, string(stub.body(t, 0)), "ALBUM", "the caption went with its photo")
	assert.Equal(t, 2, stub.uploadCount(), "the deleted photo is not uploaded")
}

// S7 (RV2-C2): the same deletion while the album's photos download: the
// deleted photo is not uploaded (C1).
func TestTombstone_DeletingTheFirstPhotoOfAnAlbumDuringItsUpload(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	stub.numberFiles = true
	b, _ := historyTestBot(t, stub)
	entered, release := gateDownloads(t, b.tgBot.(*MockTelegramClient))
	for _, u := range albumUpdates(20, 21, 22) {
		b.handleUpdate(context.Background(), nil, u)
	}
	<-entered // flushed: its photos download

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20))
	close(release)

	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 10*time.Second, 10*time.Millisecond,
		"photos 21 and 22 are answered")
	waitAllIdle(t, b)
	assert.Equal(t, 2, strings.Count(string(stub.body(t, 0)), `"type":"image"`))
	var row Message
	require.NoError(t, b.db.Where("chat_id = ? AND is_user = ? AND image_file_ids IS NOT NULL", customer.ID, true).First(&row).Error)
	assert.Equal(t, []int{21, 22}, row.TelegramMessageIDs)
	assert.Equal(t, 2, stub.uploadCount(), "the deleted photo is not uploaded")
	assert.Empty(t, stub.deletedFiles(), "so nothing of it has to go again")
}

// S9 (blind r2 #3 inverted, probe 9): an album's photo with the caption is
// deleted while the album's media turn waits for the chat, and the turn
// waits past tombstoneTTL. The turn joins the album's row as the database
// holds it now, which the deletion trimmed, not the copy it held: the
// deleted caption and photo never join memory or reach the model.
func TestTombstone_AnAlbumWaitingPastTheTTLJoinsWhatIsLeftOfIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	stub.numberFiles = true
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 10, customer, "hello"))
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, time.Millisecond)
	for i, id := range []int{20, 21, 22} {
		m := &models.Message{ID: id, Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer,
			BusinessConnectionID: "bc1", MediaGroupID: "alb", Photo: []models.PhotoSize{{FileID: "p" + strconv.Itoa(id), Width: 1, Height: 1}}}
		if i == 0 {
			m.Caption = "ALBUM-SECRET-CAPTION: passport X123"
		}
		b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: m})
	}
	require.Eventually(t, func() bool {
		b.turnsMu.Lock()
		defer b.turnsMu.Unlock()
		return len(b.mediaWaiters[shopChat]) > 0
	}, 10*time.Second, 5*time.Millisecond, "the album's media turn waits behind the text turn")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20))
	b.clock.(*MockClock).Advance(tombstoneTTL + time.Minute) // it waits past the tombstone
	open()
	<-done
	require.Eventually(t, func() bool { return len(stub.requestBetas()) >= 2 }, 10*time.Second, 5*time.Millisecond)
	waitAllIdle(t, b)

	body := string(stub.body(t, 1))
	assert.NotContains(t, body, "ALBUM-SECRET-CAPTION", "the deleted caption never reaches the model")
	assert.Equal(t, 2, strings.Count(body, `"type":"image"`), "nor the deleted photo")
	assert.NotContains(t, memoryIn(b, shopChat), "ALBUM-SECRET-CAPTION: passport X123")
}

// S12 (scoped r2 F7, RV2-O): a message the bot keeps aside (here a text the
// rate limit refused) sent before a /clear_hard but handled after it is
// cleared as the clear cleared the rest, once its row is stored: not only a
// message that joins is.
func TestClear_AnAsideMessageOlderThanAClearHardIsCleared(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 1, 100
	user := &models.User{ID: 8611, Username: "aside"}
	b.handleUpdate(context.Background(), nil, directText(5, user, "first"))
	waitAllIdle(t, b)

	b.handleUpdate(context.Background(), nil, privateCommand(user, 20, "/clear_hard"))
	b.handleUpdate(context.Background(), nil, directText(19, user, "OLDER-ASIDE: my passport number"))
	waitAllIdle(t, b)

	assert.False(t, storedAnywhere(t, b, "OLDER-ASIDE: my passport number"), "deleted for good, as the /clear_hard deleted the rest")
}

// S12: the same with a bare /clear, which deletes softly, and an album the
// rate limit keeps aside: its row is soft-deleted, as the clear's are.
func TestClear_AnAsideAlbumOlderThanAClearIsCleared(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	b.config.MessagePerHour, b.config.MessagePerDay = 1, 100
	user := &models.User{ID: 8612, Username: "albums"}
	b.handleUpdate(context.Background(), nil, directText(5, user, "first"))
	waitAllIdle(t, b)

	b.handleUpdate(context.Background(), nil, privateCommand(user, 20, "/clear"))
	for i, id := range []int{17, 18} {
		m := &models.Message{ID: id, Chat: models.Chat{ID: user.ID, Type: models.ChatTypePrivate}, From: user,
			MediaGroupID: "older", Photo: []models.PhotoSize{{FileID: "p" + strconv.Itoa(id), Width: 1, Height: 1}}}
		if i == 0 {
			m.Caption = "OLDER-ALBUM: before the clear"
		}
		b.handleUpdate(context.Background(), nil, &models.Update{Message: m})
	}
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAllIdle(t, b)

	var row Message
	require.NoError(t, b.db.Unscoped().Where("text = ?", "OLDER-ALBUM: before the clear").Find(&row).Error)
	require.NotZero(t, row.ID, "stored at its arrival")
	stored, live := rowExists(t, b, row.ID)
	assert.True(t, stored && !live, "soft-deleted, as the /clear deleted the rest")
	assert.Zero(t, stub.uploadCount(), "and not uploaded")
}

// R1 with S1: a deletion through a connection the bot has not cached yet (a
// restart) lays its tombstones before the lookup, as before S1: the message
// it deletes, handled at the same time, waits for the same lookup and must
// find them. They are provisional: the lookup keeps them for a connection
// the bot serves, and withdraws them for any other, or when it fails.
func TestTombstone_AnUnknownConnectionsDeletionBuriesDuringItsLookup(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, tc := range []struct {
		name   string
		user   int64
		fail   bool
		served bool
	}{
		{"served", testShopID, false, true},
		{"a stranger's", strangerID, false, false},
		{"a failed lookup", testShopID, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, mtg := setupBotForTest(t, 123)
			_ = captureInfo(t)
			_ = captureErrors(t)
			release, asked := make(chan struct{}), make(chan struct{})
			mtg.GetBusinessConnectionFunc = func(_ context.Context, p *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
				close(asked)
				<-release
				if tc.fail {
					return nil, bot.ErrorForbidden
				}
				id, _ := p.BusinessConnectionID.(string)
				return &models.BusinessConnection{ID: id, User: models.User{ID: tc.user}, IsEnabled: true, Rights: fullBusinessRights()}, nil
			}
			done := make(chan struct{})
			go func() { defer close(done); b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 60)) }()
			<-asked

			assert.True(t, b.buried(shopChat, 60), "buried while its connection is looked up")
			close(release)
			<-done
			assert.Equal(t, tc.served, b.buried(shopChat, 60), "kept only for a connection the bot serves")
			assert.Equal(t, map[bool]int{true: 1, false: 0}[tc.served], tombstoneCount(b))
		})
	}
}
