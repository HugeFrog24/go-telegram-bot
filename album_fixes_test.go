package main

// Video Task 6, A7: small fixes Task 4's and Task 3's reviews carried to
// the albums' task, and the inventory's tests of them: asItem's one-item
// copy holds no images, no labels and no other item's note (scoped Task 4
// r2 #8); an album's first item deleted as its row was stored is taken out
// of the row even when the blanking misses (scoped Task 4 r2 #6), its note
// with it when the arrival has no caption (Task 4 SM7); an items-only
// album's cut of a note that counts logs nothing (scoped Task 4 r2 RM5);
// and an edit of the caption of an album item other than the one the
// album's caption is on says so in the log (scoped Task 3 r5 Info 7).

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// A7, asItem (scoped Task 4 r2 #8): the debt's look at one item of a media
// row (owedItem) reads that item alone: on a row with images, a trim owed
// of another of its items leaves this one live (its one-item copy held the
// row's images, misaligned with its one-item list, so the cut took it whole
// and read every item as deleted); and the copy holds that item's note
// alone, so its cut finds no other item's note astray (no writer's bug is
// logged).
func TestOwedItem_ReadsTheItemAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("a row with images", func(t *testing.T) {
		b, _ := businessVideoBot(t)
		row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ALBUM", true)
		row.TelegramMessageID, row.TelegramMessageIDs = 55, []int{55, 56}
		row.ImageFileIDs, row.ImageLabels = []string{"f55", "f56"}, []string{"", "L-56"}
		require.NoError(t, b.storeMessage(&row))
		b.owe(shopChat, owedTrim, []uint{row.ID}, owedWrite{gone: map[int]bool{56: true}})

		b.chatMemoriesMu.RLock()
		view := b.owedViewer(shopChat)
		live, deleted := owedItem(view, row, 55), owedItem(view, row, 56)
		b.chatMemoriesMu.RUnlock()

		assert.False(t, live, "item 55, whose deletion no one owes, is live")
		assert.True(t, deleted, "item 56's deletion is owed")
		one := asItem(row, 55)
		assert.Nil(t, one.ImageFileIDs, "the copy holds no images")
		assert.Nil(t, one.ImageLabels, "nor labels")
	})
	t.Run("a row with notes", func(t *testing.T) {
		b, _ := businessVideoBot(t)
		errs := captureErrors(t)
		row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "", true)
		row.TelegramMessageIDs = []int{55, 56}
		row.MediaNotes = []MediaNote{{TelegramMessageID: 55, Note: "N-55"}, {TelegramMessageID: 56, Note: "N-56"}}
		require.NoError(t, b.storeMessage(&row))
		b.owe(shopChat, owedTrim, []uint{row.ID}, owedWrite{gone: map[int]bool{56: true}})

		b.chatMemoriesMu.RLock()
		live := owedItem(b.owedViewer(shopChat), row, 55)
		b.chatMemoriesMu.RUnlock()

		assert.False(t, live)
		assert.Equal(t, []MediaNote{{TelegramMessageID: 55, Note: "N-55"}}, asItem(row, 55).MediaNotes, "that item's note alone")
		assert.NotContains(t, errs.String(), "writer's bug", "no note of another item is found astray")
	})
}

// A7, blankDeletedArrival (scoped Task 4 r2 #6): the blanking of an album's
// first item, deleted as its row was stored, is a compare-and-set, and
// another write between the store and the blanking (here a later item
// recorded) made it miss: the row is read again and the deletion applied
// to it as it is now (discardIfDeleted). The deleted item's message and
// caption never stay on it, the later item does, and the miss is logged by
// the row's id alone. A read again that fails owes the deletion, and the
// debt's payment applies it.
func TestBlankDeletedArrival_AMissAppliesTheDeletionToTheRowAsItIs(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, readFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("its read again failing %v", readFails), func(t *testing.T) {
			b, _ := businessVideoBot(t)
			logged := captureInfo(t)
			_ = captureErrors(t)
			row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "SECRET caption", true)
			row.TelegramMessageID, row.TelegramMessageIDs, row.Aside = 20, []int{20}, true
			require.NoError(t, b.storeMessage(&row))
			require.NoError(t, b.db.Session(&gorm.Session{NewDB: true}).
				Exec("UPDATE messages SET telegram_message_ids = '[20,21]' WHERE id = ?", row.ID).Error) // item 21 recorded meanwhile
			b.buryMessages(shopChat, []int{20})
			if readFails {
				var failed atomic.Bool
				require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:fail_blank_reread", func(db *gorm.DB) {
					if db.Statement.Table == "messages" && failed.CompareAndSwap(false, true) {
						_ = db.AddError(errors.New("disk I/O error"))
					}
				}))
				t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:fail_blank_reread") })
			}

			kept := b.blankDeletedArrival(row)

			if readFails {
				assert.True(t, owes(b, shopChat), "the deletion is owed")
				b.payDebts()
			} else {
				assert.Equal(t, []int{21}, kept.TelegramMessageIDs, "the album's copy is the row as it is now")
				assert.Empty(t, kept.Text)
			}
			got := albumRow(t, b, row.ID)
			assert.Empty(t, got.Text, "the deleted caption leaves the row")
			assert.Zero(t, got.TelegramMessageID, "and its message")
			assert.Equal(t, []int{21}, got.TelegramMessageIDs, "the later item stays")
			assert.False(t, storedAnywhere(t, b, "SECRET caption"))
			assert.Contains(t, logged.String(), fmt.Sprintf("album row %d in chat", row.ID))
			assert.NotContains(t, logged.String(), "SECRET")
		})
	}
}

// Task 4 SM7, the uncaptioned case: an album's first item, uncaptioned (its
// row names no message of its own and lists the item alone), deleted as
// its row is stored: the blanking takes the item's note with it, though the
// row's own message (0) is not the item.
func TestBlankDeletedArrival_AnUncaptionedArrivalLosesItsItemsNote(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "", true)
	row.TelegramMessageIDs, row.Aside = []int{20}, true
	row.MediaNotes = []MediaNote{{TelegramMessageID: 20, Note: "N-20"}}
	require.NoError(t, b.storeMessage(&row))

	kept := b.blankDeletedArrival(row)

	assert.Nil(t, kept.MediaNotes, "the album keeps no note of it")
	assert.Nil(t, albumRow(t, b, row.ID).MediaNotes, "nor does its row")
	assert.True(t, isNull(t, b, row.ID, "media_notes"))
}

// Scoped Task 4 r2 RM5: the cut of an album before its uploads (its items'
// messages alone) that takes a deleted item's note, a note that counted,
// logs nothing: no writer's bug.
func TestCutRow_AnItemsOnlyCutOfACountingNoteLogsNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	errs := captureErrors(t)
	row := Message{IsUser: true, TelegramMessageIDs: []int{20, 21},
		MediaNotes: []MediaNote{{TelegramMessageID: 20, Note: "N-20"}, {TelegramMessageID: 21, Note: "N-21"}}}

	cut, _, whole := cutRow(row, map[int]bool{20: true})

	require.False(t, whole)
	assert.Equal(t, []int{21}, cut.TelegramMessageIDs)
	assert.Equal(t, []MediaNote{{TelegramMessageID: 21, Note: "N-21"}}, cut.MediaNotes)
	assert.NotContains(t, errs.String(), "writer's bug")
}

// Scoped Task 3 r5 Info 7: an edit of the caption of an album item other
// than the one the album's caption is on (its row's own message) is not
// applied, as before, and now says so in the log, by the row's id and the
// message's alone: neither caption is logged.
func TestEdit_AnotherAlbumItemsCaptionEditIsLogged(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, loaded := range []bool{true, false} {
		name := "memory not loaded"
		if loaded {
			name = "memory loaded"
		}
		t.Run(name, func(t *testing.T) {
			b, _ := businessVideoBot(t)
			logged := captureInfo(t)
			_ = captureErrors(t)
			row := editedAlbum(t, b)
			if loaded {
				b.getOrCreateChatMemory(shopChat)
			}

			b.handleUpdate(context.Background(), nil, captionEdited(customer, 21, "SECRET item caption"))
			waitAllIdle(t, b)

			assert.False(t, storedAnywhere(t, b, "SECRET item caption"), "nothing is written")
			assert.Equal(t, "ALBUM", albumRow(t, b, row.ID).Text, "the album keeps its caption")
			assert.Contains(t, logged.String(), "edit to the caption of message 21 in chat")
			assert.Contains(t, logged.String(), fmt.Sprintf("album row %d other than the row's own message", row.ID))
			assert.NotContains(t, logged.String(), "SECRET")
			assert.NotContains(t, logged.String(), "ALBUM")
		})
	}
}
