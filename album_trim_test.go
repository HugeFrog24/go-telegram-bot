package main

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Scoped r4 N2: two deletions of one album handled together, or a deletion
// and an item recorded at once, never put back what the other took out, nor
// lose what the other added: a deletion trims the album's row only while it
// is as the deletion read it (a compare-and-set), and otherwise reads it
// again. Memory never keeps a copy of what was deleted either.

// asideAlbum stores the album 10 (captioned), 11 and 12 aside through bc1,
// its photos failing to download, and returns its row.
func asideAlbum(t *testing.T, b *Bot, caption string) Message {
	t.Helper()
	failDownloads(b)
	for i, id := range []int{10, 11, 12} {
		text := ""
		if i == 0 {
			text = caption
		}
		b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", id, customer, "alb", text))
	}
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAllIdle(t, b)
	row := albumCaptionRow(t, b, caption)
	require.NotZero(t, row.ID, "kept aside, its photos not downloaded")
	require.ElementsMatch(t, []int{10, 11, 12}, row.TelegramMessageIDs)
	return row
}

// duringTrim runs also, once, when the album row's trim to ids is about to
// be written.
func duringTrim(t *testing.T, b *Bot, ids []int, also func()) *atomic.Bool {
	t.Helper()
	var fired atomic.Bool
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:during_trim", func(db *gorm.DB) {
		m, ok := db.Statement.Dest.(*Message)
		if ok && slices.Equal(m.TelegramMessageIDs, ids) && fired.CompareAndSwap(false, true) {
			also()
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:during_trim") })
	return &fired
}

// Scoped r4 N2 (TestR4S_TwoConcurrentDeletionsOfOneAlbumKeepADeletedCaption):
// the deletion of photo 11 read the album's row before the deletion of the
// captioned photo 10 wrote, and writes last: photo 10's message and caption
// stay deleted.
func TestAlbum_TwoDeletionsOfOneAlbumAtOnceKeepNothingDeleted(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	row := asideAlbum(t, b, "ALBUM-CAPTION-SECRET")
	fired := duringTrim(t, b, []int{10, 12}, func() {
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10)) // the other deletion, handled meanwhile
	})
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 11))
	waitAllIdle(t, b)
	require.True(t, fired.Load(), "the two deletions overlapped")

	left := albumRow(t, b, row.ID)
	assert.False(t, storedAnywhere(t, b, "ALBUM-CAPTION-SECRET"), "the deleted photo's caption is gone")
	assert.Equal(t, []int{12}, left.TelegramMessageIDs, "only the photo not deleted is left")
	assert.Zero(t, left.TelegramMessageID)
}

// N2: two deletions at once that between them take every photo of an album
// delete its row: the one that writes last finds nothing left of it.
func TestAlbum_TwoDeletionsAtOnceTakingEveryPhotoDeleteTheRow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	row := asideAlbum(t, b, "ALBUM-CAPTION-SECRET")
	fired := duringTrim(t, b, []int{10}, func() {
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10)) // the other deletion, handled meanwhile
	})
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 11, 12))
	waitAllIdle(t, b)
	require.True(t, fired.Load(), "the two deletions overlapped")

	assert.Zero(t, albumRow(t, b, row.ID).ID, "the row is gone for good")
}

// N2: an album's item recorded while a deletion of another item trims the
// row stays recorded: a later deletion of it still reaches the row (T2).
func TestAlbum_AnItemRecordedDuringATrimIsKept(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	row := asideAlbum(t, b, "ALBUM-CAPTION")
	fired := duringTrim(t, b, []int{10, 12}, func() {
		require.NoError(t, b.db.Model(&Message{}).Where("id = ?", row.ID).
			Update("telegram_message_ids", gorm.Expr("json_insert(telegram_message_ids, '$[#]', 13)")).Error) // as recordAlbumItem does
	})
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 11))
	require.True(t, fired.Load())
	assert.Equal(t, []int{10, 12, 13}, albumRow(t, b, row.ID).TelegramMessageIDs, "the item recorded meanwhile stays")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10, 12, 13))
	assert.False(t, storedAnywhere(t, b, "ALBUM-CAPTION"), "its deletion still reaches the row")
}

// N2: an album's caption edited while a deletion of another item trims the
// row keeps its edit.
func TestAlbum_ACaptionEditedDuringATrimIsKept(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	row := asideAlbum(t, b, "ALBUM-CAPTION")
	fired := duringTrim(t, b, []int{10, 12}, func() {
		require.NoError(t, b.db.Model(&Message{}).Where("id = ?", row.ID).Update("text", "EDITED-CAPTION").Error) // an edit, meanwhile
	})
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 11))
	require.True(t, fired.Load())
	left := albumRow(t, b, row.ID)
	assert.Equal(t, "EDITED-CAPTION", left.Text, "the edit stays")
	assert.Equal(t, []int{10, 12}, left.TelegramMessageIDs)
}

// N2: a copy of an album in memory that a deletion would leave nothing of
// leaves memory, though the album's row, which holds a photo the copy does
// not, stays: nothing deleted stays in the conversation.
func TestDeleted_AnAlbumsCopyLeftWithNothingLeavesMemory(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	b.getOrCreateChatMemory(shopChat)
	album := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ALBUM-COPY-SECRET", true)
	album.ImageFileIDs, album.TelegramMessageIDs, album.TelegramMessageID = []string{"f10", "f11"}, []int{10, 11}, 10
	require.NoError(t, b.storeMessage(&album))
	_, ok := b.joinConversation(album)
	require.True(t, ok)
	b.chatMemoriesMu.Lock()
	mem := b.chatMemories[shopChat]
	at := slices.IndexFunc(mem.Messages, func(m Message) bool { return m.ID == album.ID })
	mem.Messages[at].ImageFileIDs, mem.Messages[at].TelegramMessageIDs = []string{"f10"}, []int{10} // a copy behind its row
	b.chatMemoriesMu.Unlock()

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10))

	assert.NotContains(t, memoryIn(b, shopChat), "ALBUM-COPY-SECRET", "the copy left with nothing goes")
	assert.Equal(t, []int{11}, albumRow(t, b, album.ID).TelegramMessageIDs, "the row keeps its other photo")
	assert.Equal(t, []string{"/v1/files/f10"}, stub.deletedFiles(), "and loses the deleted one's upload")
}
