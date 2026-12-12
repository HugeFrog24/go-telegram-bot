package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// C3 (task-B-review-r5.md F7): a clear sent in its conversation never
// deletes what was sent after it (V1), and decides about an album's row by
// the album's items, as the album knows them: an album whose first item a
// deletion took before it arrived has a row that names no message until
// its later items are recorded, and a clear sent before the album but
// handled in that window deleted the row by its cutoff alone, so the
// album was dropped, unanswered.

// lateClearAlbum is a customer's album first and second in the Business
// chat whose first item was deleted before it arrived, and a clear sent as
// message 12, before the album, handled after that first item, before the
// second arrives.
func lateClearAlbum(t *testing.T, b *Bot, clear func(), first, second int) {
	t.Helper()
	lateClearAlbumThen(t, b, clear, func() {}, first, second)
}

// lateClearAlbumThen is lateClearAlbum, with check run once the clear is
// done, before the album's second item arrives.
func lateClearAlbumThen(t *testing.T, b *Bot, clear, check func(), first, second int) {
	t.Helper()
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, first))
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", first, customer, "alb", ""))
	clear()
	check()
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", second, customer, "alb", "ALBUM-CAPTION: the second photo"))
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAllIdle(t, b)
}

// customersClear is the customer's own clear, command, sent as message 12.
func customersClear(b *Bot, command string) func() {
	return func() { b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 12, customer, command)) }
}

// The red test, inverted: the album sent after the clear is answered. The
// customer's own clear (clearUserMessages), soft or for good, and a clear of
// the whole conversation (clearChat, which no one can send in a Business
// chat yet) alike.
func TestAlbum_ALateClearKeepsAnAlbumWithNoIDsYet(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, how := range []string{"/clear", "/clear_hard", "the whole conversation"} {
		t.Run(how, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			b, tg := historyTestBot(t, stub)
			_ = captureInfo(t)
			b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
			serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
			clear, notices := customersClear(b, how), 1
			if how == "the whole conversation" {
				clear, notices = func() {
					_, _, err := b.clearChat(context.Background(), false, shopChat, clearMark{msgID: 12})
					require.NoError(t, err)
				}, 0
			}

			lateClearAlbum(t, b, clear, 20, 21)

			require.Equal(t, notices, noticesSent(tg.sent(), ownClearedNotice), "the clear ran")
			require.Len(t, stub.requestBetas(), 1, "the album, sent after the clear, is answered")
			assert.Equal(t, 1, strings.Count(string(stub.body(t, 0)), `"type":"image"`), "its photo not deleted")
			assert.True(t, liveRow(t, b, "ALBUM-CAPTION: the second photo"), "its row stays")
			assert.True(t, answeredRow(t, b, "ALBUM-CAPTION: the second photo"))
		})
	}
}

// C3: an album sent before the clear, its first item deleted before it
// arrived, goes with the clear, as before: the clear deletes its row (not
// only the album's flush, as a sibling of the clear), and it is not
// answered.
func TestAlbum_ALateClearStillRemovesAnAlbumSentBeforeIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	_ = captureInfo(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)

	lateClearAlbumThen(t, b, customersClear(b, "/clear"), func() {
		b.albumBuffersMu.Lock()
		album := b.albumBuffers[albumKey{conv: shopChat, mediaGroupID: "alb"}]
		b.albumBuffersMu.Unlock()
		require.NotNil(t, album)
		stored, live := rowExists(t, b, album.row.ID)
		assert.True(t, stored && !live, "the clear deleted the album's row")
	}, 5, 6)

	require.Equal(t, 1, noticesSent(tg.sent(), ownClearedNotice), "the clear ran")
	assert.Empty(t, stub.requestBetas(), "the album sent before the clear is not answered")
	assert.False(t, liveRow(t, b, "ALBUM-CAPTION: the second photo"), "its row went with the clear")
	assert.Zero(t, stub.uploadCount())
}

// C3: the album keeps its say after it leaves the buffer, while it is being
// answered: its second item's message is not yet on its row (the write is
// slow) when the late clear is handled, during the album's download. The
// album is answered.
func TestAlbum_ALateClearKeepsAnAlbumBeingAnsweredWhoseItemsAreNotRecordedYet(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	_ = captureInfo(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	held := heldFetch{entered: make(chan struct{}), release: make(chan struct{})}
	countFetches(t, b.tgBot.(*MockTelegramClient), map[string]heldFetch{"p21": held})
	recording, record := make(chan struct{}), make(chan struct{})
	var once sync.Once
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:slow_item_record", func(db *gorm.DB) {
		if m, ok := db.Statement.Dest.(map[string]interface{}); ok && strings.Contains(fmt.Sprint(m["telegram_message_ids"]), "json_insert") {
			once.Do(func() { close(recording) })
			select {
			case <-record:
			case <-time.After(10 * time.Second): // bounded: the test fails on what it finds, never hangs
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:slow_item_record") })

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20))
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 20, customer, "alb", ""))
	arrived := make(chan struct{})
	go func() {
		defer close(arrived)
		b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 21, customer, "alb", "ALBUM-CAPTION: the second photo"))
	}()
	await(t, recording, "its second item's record") // its message is not on the row yet
	await(t, held.entered, "the album's download")  // the album was flushed: it downloads
	b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 12, customer, "/clear"))
	close(record)
	close(held.release)
	await(t, arrived, "its second item's update")
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 10*time.Second, 5*time.Millisecond,
		"the album, sent after the clear, is answered")
	waitAllIdle(t, b)

	require.Equal(t, 1, noticesSent(tg.sent(), ownClearedNotice), "the clear ran")
	assert.True(t, liveRow(t, b, "ALBUM-CAPTION: the second photo"), "its row stays")
}

// inFlight is how many albums b holds in flight (albumsInFlight).
func inFlight(b *Bot) int {
	n := 0
	b.albumsInFlight.Range(func(any, any) bool { n++; return true })
	return n
}

// Scoped H-C1 r1 SP2 (S-M3): every path an album takes, answered or not,
// takes it off the albums in flight once it is done with: none is left for
// a later clear to keep, nor held for the process's life.
func TestAlbum_NoAlbumIsLeftInFlight(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	album := func(b *Bot, ids ...int) {
		for i, id := range ids {
			caption := ""
			if i == 0 {
				caption = "ALBUM-CAPTION"
			}
			b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", id, customer, "alb", caption))
		}
	}
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, b *Bot)
	}{
		{name: "answered", run: func(_ *testing.T, b *Bot) { album(b, 10, 11) }},
		{name: "refused by the rate limit", run: func(t *testing.T, b *Bot) {
			b.config.MessagePerHour = 1
			b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "first"))
			waitAllIdle(t, b)
			album(b, 10, 11)
		}},
		{name: "full, then a second album of its group", run: func(_ *testing.T, b *Bot) {
			album(b, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20)
		}},
		{name: "its first row's store fails", run: func(t *testing.T, b *Bot) {
			failStore(t, b.db, "ALBUM-CAPTION").Store(true)
			album(b, 10, 11)
		}},
		{name: "its downloads fail", run: func(_ *testing.T, b *Bot) { failDownloads(b); album(b, 10, 11) }},
		{name: "a download panics", run: func(_ *testing.T, b *Bot) {
			b.tgBot.(*MockTelegramClient).GetFileFunc = func(context.Context, *bot.GetFileParams) (*models.File, error) {
				panic("test: a download panics")
			}
			album(b, 10, 11)
		}},
		{name: "dropped by a disable", run: func(_ *testing.T, b *Bot) {
			album(b, 10, 11)
			b.stopConnection("bc1")
		}},
		{name: "every item deleted before its flush", run: func(_ *testing.T, b *Bot) {
			album(b, 10, 11)
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10, 11))
		}},
		{name: "sent before a clear handled first", run: func(_ *testing.T, b *Bot) {
			b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 12, customer, "/clear"))
			album(b, 10, 11)
		}},
		{name: "its first item deleted before it arrived, and a late clear", run: func(_ *testing.T, b *Bot) {
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20))
			album(b, 20)
			b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 12, customer, "/clear"))
			album(b, 21)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t, candleFarmStream()))
			_ = captureInfo(t)
			_ = captureErrors(t)
			b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
			serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)

			tc.run(t, b)

			assert.Eventually(t, func() bool { return inFlight(b) == 0 }, 10*time.Second, 10*time.Millisecond,
				"no album left in flight: %d", inFlight(b))
			waitAllIdle(t, b)
		})
	}
}

// Scoped H-C1 r1 S-M8: the items of an album can arrive out of order
// (Telegram's updates are handled concurrently), and a clear goes by its
// newest item, not by the last to arrive: a clear sent as 21 leaves the
// album whose item 22 arrived before its item 20; one sent after both
// does not.
func TestAlbum_ALateClearGoesByAnAlbumsNewestItemNotItsLastToArrive(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t, candleFarmStream()))
	_ = captureInfo(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)

	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 22, customer, "alb", "ALBUM-CAPTION"))
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 20, customer, "alb", ""))
	b.albumBuffersMu.Lock()
	album := b.albumBuffers[albumKey{conv: shopChat, mediaGroupID: "alb"}]
	require.NotNil(t, album)
	row := album.row.ID
	b.albumBuffersMu.Unlock()

	assert.Equal(t, []uint{row}, b.albumsSentAfter(shopChat, 21), "a clear sent as 21 leaves the album")
	assert.Empty(t, b.albumsSentAfter(shopChat, 23), "one sent after both of its items does not")
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAllIdle(t, b)
}

// Blind H-C1 #3 (D6): a clear decides about an album in flight by its items
// no deletion took. The album's items straddle the clear: 20 before it, 22
// after it, and 22 was deleted before it arrived (its tombstone, or its
// deletion owed), so the album is uploaded as photo 20 alone, its row
// naming 20. The customer's /clear, or /clear_hard, sent as 21, is handled
// once that upload is recorded, as the photo's row is read to join: the
// clear removes the row (for good with /clear_hard), as memory never takes
// the photo, and no reload brings it back. Kept for its deleted item 22,
// the row stayed live, its caption with it, the photo turned away.
func TestAlbum_ALateClearGoesByTheItemsNoDeletionTook(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, how := range []string{"tombstone", "owed"} {
		for _, command := range []string{"/clear", "/clear_hard"} {
			t.Run(how+" "+command, func(t *testing.T) {
				stub := newAnthropicStub(t, candleFarmStream())
				b, tg := historyTestBot(t, stub)
				_ = captureInfo(t)
				_ = captureErrors(t)
				b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
				serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
				joining, join := make(chan struct{}), make(chan struct{})
				var once sync.Once
				read := []string{"id", "text", "image_file_ids", "image_labels", "telegram_message_ids", "telegram_message_id", "media_notes"} // asStored
				require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("d6:hold_join", func(db *gorm.DB) {
					if _, ok := db.Statement.Dest.(*Message); ok && slices.Equal(db.Statement.Selects, read) {
						once.Do(func() { close(joining); <-join })
					}
				}))
				t.Cleanup(func() { _ = b.db.Callback().Query().Remove("d6:hold_join") })
				b.getOrCreateChatMemory(shopChat)
				const caption = "ALBUM-CAPTION: photo 20, sent before the clear"
				deleteItem(b, how, 22)
				b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 20, customer, "alb", caption))
				b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 22, customer, "alb", ""))
				b.albumBuffersMu.Lock()
				row := b.albumBuffers[albumKey{conv: shopChat, mediaGroupID: "alb"}].row.ID
				b.albumBuffersMu.Unlock()
				await(t, joining, "photo 20's join") // photo 20 uploaded and recorded; its row read to join
				require.Equal(t, 1, inFlight(b))

				b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 21, customer, command))
				close(join)
				require.Eventually(t, func() bool { return inFlight(b) == 0 }, 10*time.Second, 5*time.Millisecond)
				waitAllIdle(t, b)

				require.Equal(t, 1, noticesSent(tg.sent(), ownClearedNotice), "the clear ran")
				stored, live := rowExists(t, b, row)
				assert.False(t, live, "the clear removes the album's row")
				assert.Equal(t, command == "/clear", stored, "soft for a /clear, for good for a /clear_hard")
				assert.Empty(t, stub.requestBetas(), "the photo, sent before the clear, is not answered")
				assert.NotContains(t, memoryIn(b, shopChat), caption)
				unloadShop(b)
				assert.NotContains(t, memoryIn(b, shopChat), caption, "no reload brings it back")
			})
		}
	}
}

// Blind H-C1 #2 (D5): a clear binds the rows it keeps for the albums in
// flight as one JSON array, however many there are. With 33,000 of them,
// past SQLite's 32,766 variables in a statement, the customer's /clear
// still succeeds, keeps exactly those rows and deletes the rest.
func TestAlbum_AClearKeepsAnyNumberOfAlbumsInFlight(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := historyTestBot(t, newAnthropicStub(t))
	_ = captureInfo(t)
	const rows, kept = 33_100, 33_000
	now := wallUTC(time.Now())
	require.NoError(t, b.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO messages (created_at, updated_at, timestamp, bot_id, chat_id, business_connection_id, thread_id, user_id, username, text, is_user, telegram_message_id)
		SELECT ?, ?, ?, ?, ?, ?, 0, ?, ?, 'ROW ' || i, 1, i FROM n`,
		rows, now, now, now, b.botID, customer.ID, "bc1", customer.ID, customer.Username).Error)
	var keep []uint
	require.NoError(t, b.db.Model(&Message{}).Where("text LIKE 'ROW %'").Order("id").Limit(kept).Pluck("id", &keep).Error)
	require.Len(t, keep, kept)
	for _, id := range keep { // albums in flight, each with an item sent after the clear
		row := Message{Model: gorm.Model{ID: id}, BotID: b.botID, IsUser: true, UserID: customer.ID}
		row.inConv(shopChat)
		b.albumsInFlight.Store(&pendingAlbum{to: shopTarget, row: row, stored: true, sent: []int{50_000}}, struct{}{})
	}
	t.Cleanup(b.albumsInFlight.Clear)

	b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 40_000, customer, "/clear"))

	require.Equal(t, 1, noticesSent(tg.sent(), ownClearedNotice), "the clear succeeds")
	var live []uint
	require.NoError(t, b.db.Model(&Message{}).Where("text LIKE 'ROW %'").Order("id").Pluck("id", &live).Error)
	assert.Equal(t, keep, live, "it keeps exactly the albums' rows")
}

// albumsLeft with no albums takes no lock: it returns while another holds
// chatMemoriesMu for writing (HC2-50, blind H-C1 r2 #2).
func TestAlbum_AlbumsLeftWithNoAlbumsTakesNoLock(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	done := make(chan []uint, 1)
	go func() { done <- b.albumsLeft(shopChat, 1, nil) }()
	select {
	case rows := <-done:
		assert.Empty(t, rows)
	case <-time.After(5 * time.Second):
		require.Fail(t, "albumsLeft with no albums waited for chatMemoriesMu")
	}
}
