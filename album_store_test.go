package main

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// H8: an album's first row is stored outside the album lock (storeFirstItem).

// H8: an album's first row is stored outside the album lock: a slow store
// holds up no other album, and its own album still flushes once the store
// is done, with the items that arrived meanwhile on its row.
func TestAlbum_ASlowFirstRowHoldsUpNoOtherAlbum(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 1000, 1000
	slowStore(t, b.db, "SLOW-ALBUM", 400*time.Millisecond)
	item := func(chat int64, id int, group, caption string) *models.Message {
		return &models.Message{ID: id, Chat: models.Chat{ID: chat, Type: models.ChatTypePrivate}, From: &models.User{ID: chat},
			MediaGroupID: group, Caption: caption, Photo: []models.PhotoSize{{FileID: "f", Width: 1, Height: 1}}}
	}
	slow := item(9001, 1, "g-slow", "SLOW-ALBUM")
	go b.bufferAlbumItem(context.Background(), slow, targetFor(slow, ""), slow.From.ID, "", "", "", false, "", 0)
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	second := item(9001, 2, "g-slow", "")
	b.bufferAlbumItem(context.Background(), second, targetFor(second, ""), second.From.ID, "", "", "", false, "", 0)
	other := item(9002, 1, "g-other", "another album")
	b.bufferAlbumItem(context.Background(), other, targetFor(other, ""), other.From.ID, "", "", "", false, "", 0)
	assert.Less(t, time.Since(start), 200*time.Millisecond, "the slow album's later item, and another album, wait for no store")
	stopPendingTimers(b)

	var row Message
	require.Eventually(t, func() bool {
		return b.db.Where("text = ?", "SLOW-ALBUM").Take(&row).Error == nil && len(row.TelegramMessageIDs) == 2
	}, 3*time.Second, 10*time.Millisecond, "the item that arrived during the store is on its row")
	assert.Equal(t, []int{1, 2}, slices.Sorted(slices.Values(row.TelegramMessageIDs)))
}

// The album's flush waits for its row's store: a store slower than the
// album's window does not read as one that failed.
func TestAlbum_AFlushWaitsForItsRowsStore(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 1000, 1000
	slowStore(t, b.db, "SLOW-ALBUM", albumFlushWindow+300*time.Millisecond)
	msg := &models.Message{ID: 1, Chat: models.Chat{ID: 9003, Type: models.ChatTypePrivate}, From: &models.User{ID: 9003},
		MediaGroupID: "g-slow", Caption: "SLOW-ALBUM", Photo: []models.PhotoSize{{FileID: "f", Width: 1, Height: 1}}}
	key := albumKey{conv: targetFor(msg, "").conv(), mediaGroupID: "g-slow"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.bufferAlbumItem(context.Background(), msg, targetFor(msg, ""), msg.From.ID, "", "", "", false, "", 0)
	}()
	time.Sleep(50 * time.Millisecond)
	album, ok := b.takeAlbum(key) // as the window's flush does, before the store is done
	require.True(t, ok)
	assert.True(t, album.stored, "the flush took the album once its row was stored")
	assert.NotZero(t, album.row.ID)
	<-done
}

// An album a disable drops while its row is still being stored, one of
// whose items arrived and was deleted meanwhile: once stored, its row
// loses that item, as a stored album's row does when it is dropped.
func TestAlbum_ADisableDuringItsRowsStoreAppliesTheDeletionToTheRow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 1000, 1000
	slowStore(t, b.db, "SLOW-BUSINESS-ALBUM", 300*time.Millisecond)
	item := func(id int, caption string) *models.Message {
		return &models.Message{ID: id, Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer,
			BusinessConnectionID: "bc1", MediaGroupID: "g-biz", Caption: caption, Photo: []models.PhotoSize{{FileID: "f", Width: 1, Height: 1}}}
	}
	first, second := item(41, "SLOW-BUSINESS-ALBUM"), item(42, "")
	stored := make(chan struct{})
	go func() {
		defer close(stored)
		b.bufferAlbumItem(context.Background(), first, targetFor(first, "bc1"), customer.ID, "", "", "", false, "", 0)
	}()
	time.Sleep(50 * time.Millisecond) // into the store
	b.bufferAlbumItem(context.Background(), second, targetFor(second, "bc1"), customer.ID, "", "", "", false, "", 0)
	b.buryMessages(shopChat, []int{42}) // its deletion, handled before its row names it
	b.stopConnection("bc1")
	<-stored
	var row Message
	require.Eventually(t, func() bool {
		return b.db.Unscoped().Where("text = ?", "SLOW-BUSINESS-ALBUM").Take(&row).Error == nil && slices.Equal(row.TelegramMessageIDs, []int{41})
	}, 3*time.Second, 10*time.Millisecond, "the deleted item left the row")
	stopPendingTimers(b)
}

// L1: an album holds at most albumItemCap items, refused ones counted:
// at the cap it flushes at once, and a later item of the same media group
// starts an album of its own, admitted by the rate limit as any.
func TestAlbum_AnAlbumFlushesAtItsCapAndTheNextItemStartsAnother(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 1000, 1000
	for id := 1; id <= 25; id++ {
		u := albumItem(id, fmt.Sprintf("f%d", id))
		b.bufferAlbumItem(context.Background(), u.Message, targetFor(u.Message, ""), owner.ID, "", "", "", false, "", 0)
	}
	b.albumBuffersMu.Lock()
	album := b.albumBuffers[albumKey{conv: chatKey(ownerChat), mediaGroupID: "g1"}]
	require.NotNil(t, album)
	assert.Len(t, b.albumBuffers, 1, "one album buffered: the last")
	assert.Equal(t, 5, album.received)
	b.albumBuffersMu.Unlock()
	stopPendingTimers(b)
	var rows []Message
	require.Eventually(t, func() bool {
		rows = nil
		return b.db.Unscoped().Where("chat_id = ? AND is_user = ? AND telegram_message_ids IS NOT NULL", ownerChat, true).
			Order("id").Find(&rows).Error == nil && len(rows) == 3
	}, 5*time.Second, 10*time.Millisecond, "three albums stored")
	assert.Len(t, rows[0].TelegramMessageIDs, albumItemCap)
	assert.Len(t, rows[1].TelegramMessageIDs, albumItemCap)
	assert.Len(t, rows[2].TelegramMessageIDs, 5)
	assert.Eventually(t, func() bool {
		b.holdsMu.Lock()
		defer b.holdsMu.Unlock()
		return len(b.holds) == 0
	}, 5*time.Second, 10*time.Millisecond, "the full albums were flushed, their holds released")
}

// A refused album's items count toward its cap too: a media group that
// never ends buffers no more than albumItemCap items' worth while its
// sender is banned, and stores nothing.
func TestAlbum_ARefusedAlbumIsCappedToo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	for b.checkRateLimits(owner.ID) { // banned
	}
	for id := 1; id <= 15; id++ {
		u := albumItem(id, fmt.Sprintf("f%d", id))
		b.bufferAlbumItem(context.Background(), u.Message, targetFor(u.Message, ""), owner.ID, "", "", "", false, "", 0)
	}
	b.albumBuffersMu.Lock()
	album := b.albumBuffers[albumKey{conv: chatKey(ownerChat), mediaGroupID: "g1"}]
	require.NotNil(t, album)
	assert.True(t, album.refused)
	assert.Equal(t, 5, album.received, "a new album after the cap")
	b.albumBuffersMu.Unlock()
	stopPendingTimers(b)
	var n int64
	require.NoError(t, b.db.Unscoped().Model(&Message{}).Where("chat_id = ?", ownerChat).Count(&n).Error)
	assert.Zero(t, n, "nothing stored")
}

// A window's flush never takes a later album of its media group: its timer
// takes only its own.
func TestAlbum_AStaleWindowTakesNoLaterAlbum(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 1000, 1000
	u := albumItem(1, "f1")
	b.bufferAlbumItem(context.Background(), u.Message, targetFor(u.Message, ""), owner.ID, "", "", "", false, "", 0)
	key := albumKey{conv: chatKey(ownerChat), mediaGroupID: "g1"}
	b.albumBuffersMu.Lock()
	first := b.albumBuffers[key].seq
	b.albumBuffersMu.Unlock()
	_, ok := b.takeAlbumIf(key, first+1)
	assert.False(t, ok, "not its album")
	_, ok = b.takeAlbumIf(key, first)
	assert.True(t, ok, "its own")
	stopPendingTimers(b)
}
