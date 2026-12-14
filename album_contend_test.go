package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Blind r5 #2 and scoped r5 F1: an album's trim never gives up while other
// writers keep succeeding (an album holds at most 10 items, so at most so
// many deletions and recordings race it), never stops the rest of its
// deletion, and when it does fail, the deletions laid for the row's messages
// are applied to it again: no deleted photo stays.

// joinedAlbum stores, joined into the Business chat's memory, the customer's
// album of photos ids, captioned on the first, each with the upload f<id>.
func joinedAlbum(t *testing.T, b *Bot, caption string, ids []int) Message {
	t.Helper()
	b.getOrCreateChatMemory(shopChat)
	album := b.createMessage(shopChat, customer.ID, customer.Username, "user", caption, true)
	for _, id := range ids {
		album.ImageFileIDs = append(album.ImageFileIDs, "f"+strconv.Itoa(id))
	}
	album.TelegramMessageIDs, album.TelegramMessageID = slices.Clone(ids), ids[0]
	require.NoError(t, b.storeMessage(&album))
	_, ok := b.joinConversation(album)
	require.True(t, ok)
	return album
}

// joinedText stores, joined into the Business chat's memory, the customer's
// text sent as Telegram message id.
func joinedText(t *testing.T, b *Bot, id int, text string) {
	t.Helper()
	b.getOrCreateChatMemory(shopChat)
	m := b.createMessage(shopChat, customer.ID, customer.Username, "user", text, true)
	m.TelegramMessageID = id
	require.NoError(t, b.storeMessage(&m))
	_, ok := b.joinConversation(m)
	require.True(t, ok)
}

// contendTrims makes the next misses trims of album row (each update that
// writes its photos) miss their compare-and-set: before each, another write
// changes the row's caption. misses < 0 makes every one miss. It returns how
// many missed.
func contendTrims(t *testing.T, b *Bot, row uint, misses int32) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:contend_trim", func(db *gorm.DB) {
		m, ok := db.Statement.Dest.(*Message)
		if !ok || m.ImageFileIDs == nil || !slices.Contains(db.Statement.Selects, "ImageFileIDs") {
			return
		}
		if misses >= 0 && n.Load() >= misses {
			return
		}
		n.Add(1)
		require.NoError(t, b.db.Session(&gorm.Session{NewDB: true, SkipHooks: true}).
			Exec("UPDATE messages SET text = text || '.' WHERE id = ?", row).Error) // another write, meanwhile
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:contend_trim") })
	return &n
}

// Blind r5 P3 inverted (TestProbeB5_ConcurrentAlbumDeletionsLeaveDeletedPhotos):
// ten deletions of one album's photos, one photo each, handled at once (a
// backlog after a restart): none gives up, and nothing of the album stays,
// in the database, in memory or on the Files API.
func TestAlbum_TenDeletionsOfOneAlbumAtOnceTakeEveryPhoto(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	ids := []int{10, 11, 12, 13, 14, 15, 16, 17, 18, 19}
	for round := range 5 {
		stub := newAnthropicStub(t)
		b, _ := historyTestBot(t, stub)
		logged := captureErrorsLocked(t)
		album := joinedAlbum(t, b, "ALBUM10-CAPTION-SECRET", ids)

		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, id := range ids {
			wg.Go(func() {
				<-start
				b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, id))
			})
		}
		close(start)
		wg.Wait()
		waitAllIdle(t, b)

		left := albumRow(t, b, album.ID)
		require.NotContains(t, logged.String(), "kept changing", "round %d: no deletion gave up", round)
		require.Zero(t, left.ID, "round %d: no photo is left (ids %v, files %v)", round, left.TelegramMessageIDs, left.ImageFileIDs)
		require.NotContains(t, memoryIn(b, shopChat), "ALBUM10-CAPTION-SECRET", "round %d", round)
		require.Len(t, stub.deletedFiles(), len(ids), "round %d: every upload is deleted", round)
	}
}

// Blind r5 P3b inverted (TestProbeB5_AContendedTrimDropsTheWholeDeletion):
// the trim of album photo 11 misses its compare-and-set as often as it tries
// (a caption edited each time), in a deletion that also names the
// customer's text 20: the text is deleted all the same, and photo 11 is
// taken out of the album when its deletion is applied again, its upload
// with it.
func TestAlbum_ATrimThatGivesUpLeavesNothingOfItsDeletion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	logged := captureErrorsLocked(t)
	album := joinedAlbum(t, b, "ALBUM-CAP", []int{10, 11, 12})
	joinedText(t, b, 20, "CUSTOMER-TEXT-20-DELETED")
	misses := contendTrims(t, b, album.ID, trimAttempts)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 11, 20))
	waitAllIdle(t, b)

	require.EqualValues(t, trimAttempts, misses.Load(), "the first trim gave up")
	assert.Contains(t, logged.String(), fmt.Sprintf("taking deleted messages [11] out of album row %d in chat %v (2 deleted in all)", album.ID, shopChat),
		"logged by the row's own ids, and how many the deletion named (HC2-67c)")
	assert.False(t, storedAnywhere(t, b, "CUSTOMER-TEXT-20-DELETED"), "the text the deletion named goes")
	assert.NotContains(t, memoryIn(b, shopChat), "CUSTOMER-TEXT-20-DELETED")
	left := albumRow(t, b, album.ID)
	assert.Equal(t, []int{10, 12}, left.TelegramMessageIDs, "photo 11 leaves the album when the deletion is applied again")
	assert.Equal(t, []string{"f10", "f12"}, left.ImageFileIDs)
	assert.Contains(t, stub.deletedFiles(), "/v1/files/f11", "with its upload")
}

// Scoped r5 R5S-3: an album row whose trim never stops missing (another
// write changes it every time) loses nothing else of its deletion: the text
// the same deletion names is deleted, and leaves memory, and the album's
// copy in memory loses the deleted photo; the row's failure is logged by
// ids.
func TestAlbum_AnAlbumRowThatKeepsChangingLeavesTheRestOfItsDeletion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	logged := captureErrorsLocked(t)
	album := joinedAlbum(t, b, "ALBUM-CAPTION-SECRET", []int{10, 11, 12})
	joinedText(t, b, 20, "Q20: DELETED-TEXT")
	contendTrims(t, b, album.ID, -1)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10, 20))
	waitAllIdle(t, b)

	assert.False(t, storedAnywhere(t, b, "Q20: DELETED-TEXT"), "the other row of the deletion is deleted")
	assert.NotContains(t, memoryIn(b, shopChat), "Q20: DELETED-TEXT", "and leaves memory")
	assert.False(t, slices.ContainsFunc(memoryIn(b, shopChat), func(s string) bool { return strings.HasPrefix(s, "ALBUM-CAPTION-SECRET") }),
		"the album's copy loses the deleted caption")
	assert.Contains(t, logged.String(), fmt.Sprintf("taking deleted messages [10] out of album row %d in chat %v (2 deleted in all)", album.ID, shopChat))
	assert.Contains(t, logged.String(), fmt.Sprintf("album row %d in chat %v still holds deleted messages [10]", album.ID, shopChat),
		"applied again, it fails again: logged by ids")
}

// Blind r5 #2: a deletion whose write of the rows it deletes fails stops
// nothing else of it: the message leaves memory, and its row is deleted for
// good after its uploads, as the rest of a deletion is.
func TestDeleted_AFailedDeleteOfTheRowsStillTakesThemOutOfMemory(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	logged := captureErrorsLocked(t)
	joinedText(t, b, 20, "Q20: DELETED-TEXT")
	var failed atomic.Bool
	require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register("test:fail_soft_delete", func(db *gorm.DB) {
		if !db.Statement.Unscoped && failed.CompareAndSwap(false, true) {
			_ = db.AddError(errors.New("disk I/O error")) // the rows' soft delete fails
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Delete().Remove("test:fail_soft_delete") })

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20))
	waitAllIdle(t, b)

	require.True(t, failed.Load())
	assert.Contains(t, logged.String(), "deleting the messages deleted in chat")
	assert.NotContains(t, memoryIn(b, shopChat), "Q20: DELETED-TEXT", "the message leaves memory")
	assert.False(t, storedAnywhere(t, b, "Q20: DELETED-TEXT"), "and its row is deleted for good")
}

// Scoped r5 F1: the trim's bound is 64 tries: it trims a row another write
// changed 63 times under it, and gives up on one changed 64 times.
func TestAlbum_ATrimTriesSixtyFourTimes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for misses, gives := range map[int32]bool{63: false, 64: true} {
		stub := newAnthropicStub(t)
		b, _ := historyTestBot(t, stub)
		album := joinedAlbum(t, b, "ALBUM-CAP", []int{10, 11, 12})
		n := contendTrims(t, b, album.ID, misses)

		_, _, kept, err := b.trimAlbumRow(album, map[int]bool{11: true})

		assert.EqualValues(t, misses, n.Load())
		if gives {
			require.ErrorIs(t, err, errAlbumRowContended, "%d misses: it gives up", misses)
			assert.False(t, kept)
		} else {
			require.NoError(t, err, "%d misses: it trims", misses)
			assert.True(t, kept)
			assert.Equal(t, []int{10, 12}, albumRow(t, b, album.ID).TelegramMessageIDs)
		}
	}
}
