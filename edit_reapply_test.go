package main

// I-6 (E1 L3): an edit's read of the rows it wrote again (reapplyDeletions)
// reads their JSON columns as stored (readStored) and applies a deletion
// handled meanwhile onto each row as read (discardIfDeletedAsRead), as the
// other readers of a row do. So an album row whose JSON column holds a value
// no writer here makes (oddAlbum, as HC2-31's tests seed one) is trimmed on
// its trim's first compare-and-set. Before, that first compare held the row
// as the bot writes it (writtenJSON), missed, and read the row again: one
// miss.

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// trimTries counts, from now on, an album trim's compare-and-sets (aTrim's
// writes of a *Message) and those of them that wrote no row: its misses.
func trimTries(t *testing.T, b *Bot) (tries, misses *atomic.Int32) {
	t.Helper()
	tries, misses = new(atomic.Int32), new(atomic.Int32)
	require.NoError(t, b.db.Callback().Update().After("gorm:update").Register("test:trim_tries", func(db *gorm.DB) {
		if m, ok := db.Statement.Dest.(*Message); ok && m != nil && db.Statement.Table == "messages" && aTrim(db.Statement.Selects) {
			tries.Add(1)
			if db.Error == nil && db.RowsAffected == 0 {
				misses.Add(1)
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:trim_tries") })
	return tries, misses
}

// The customer's caption edit of an odd album's first item (5) is written;
// just after the write, before the edit reads the row again, a deletion of
// item 6 lays its tombstone. The edit's read applies it (the row held in
// memory: editHeldRow; or kept aside: editRow), and the trim's first
// compare-and-set writes: one try, no miss. Item 6 goes, its upload with
// it; the edited caption stays, item 5 not deleted; nothing is owed.
func TestEditDeleted_AnItemDeletedAsAnOddRowsEditIsWrittenIsTrimmedOnTheFirstTry(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct{ name, column, value string }{
		{"image_labels null", "image_labels", "null"},
		{"media_notes keys reordered", "media_notes", `[{"note":"x","id":5}]`},
	} {
		for _, aside := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, the row aside %v", c.name, aside), func(t *testing.T) {
				b, _ := businessVideoBot(t)
				_ = captureInfo(t)
				logged := captureErrors(t)
				row := oddAlbum(t, b, c.column, c.value, 5, 6, 7)
				if aside {
					require.NoError(t, b.db.Model(&Message{}).Where("id = ?", row.ID).Update("aside", true).Error)
				} else {
					b.getOrCreateChatMemory(shopChat)
				}
				fired := afterEditWrite(t, b, "ALBUM, edited", func() { b.buryMessages(shopChat, []int{6}) })
				tries, misses := trimTries(t, b)

				b.handleUpdate(context.Background(), nil, captionEdited(customer, 5, "ALBUM, edited"))
				waitAllIdle(t, b)

				require.True(t, fired.Load(), "item 6 was deleted just after the edit's write")
				assert.Zero(t, misses.Load(), "the trim's first compare-and-set held the row as read: no miss")
				assert.EqualValues(t, 1, tries.Load(), "one try, which wrote")
				got := albumRow(t, b, row.ID)
				assert.Equal(t, []int{5, 7}, got.TelegramMessageIDs, "item 6 is out")
				assert.Equal(t, []string{"f5", "f7"}, got.ImageFileIDs, "its upload with it")
				assert.Equal(t, "ALBUM, edited", got.Text, "the edit's caption stays: item 5 is not deleted")
				assert.False(t, owes(b, shopChat), "nothing owed")
				assert.NotContains(t, logged.String(), errAlbumRowContended.Error())
			})
		}
	}
}
