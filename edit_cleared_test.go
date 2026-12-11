package main

// SR5M6 (video Task 3 review 5; HC2-20): an edit that wrote its text reads
// the row it wrote again in the default scope (reapplyDeletions), so a row a
// soft /clear deleted between that write and that read is left as the clear
// left it, even when a deletion of the edited message laid its tombstone
// meanwhile: the read does not see the cleared row, and nothing trims it.

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// afterEditWrite runs also once, just after an edit's write of text onto a
// message row (gorm's Update("text", text)) is committed, before the edit
// reads the row again (reapplyDeletions). atEditWrite runs before the
// write, where a soft clear would make the write find no row.
func afterEditWrite(t *testing.T, b *Bot, text string, also func()) *atomic.Bool {
	t.Helper()
	var fired atomic.Bool
	require.NoError(t, b.db.Callback().Update().After("gorm:commit_or_rollback_transaction").Register("test:after_edit_write", func(db *gorm.DB) {
		set, ok := db.Statement.Dest.(map[string]any)
		if ok && db.Statement.Table == "messages" && set["text"] == text && db.RowsAffected > 0 && fired.CompareAndSwap(false, true) {
			also()
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:after_edit_write") })
	return &fired
}

// Batch E1's fresh pass over editHeldRow (r5_held_unscoped_write): a soft
// /clear that deletes the row of a message memory holds just before an
// edit's write of it leaves the row as the clear left it: the write, in the
// default scope, finds no live row, so the edit's text never reaches a
// cleared row.
func TestEditCleared_ARowClearedJustBeforeAnEditsWriteIsLeftAsTheClearLeftIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	m := storeTgIn(t, b, shopChat, 30, "SINGLE")
	writes := atEditWrite(t, b, "EDITED single", func() {
		require.NoError(t, b.db.Session(&gorm.Session{NewDB: true}).Delete(&Message{}, m.ID).Error) // the soft clear's delete
	})

	b.handleUpdate(context.Background(), nil, textEdited(customer, 30, "EDITED single"))
	waitAllIdle(t, b)

	require.EqualValues(t, 1, writes.Load(), "the clear came just before the edit's write")
	left := albumRow(t, b, m.ID)
	assert.True(t, left.DeletedAt.Valid, "soft-deleted by the clear")
	assert.Equal(t, "SINGLE", left.Text, "as the clear left it")
}

// The album's captioned item is edited; just after the edit's write, a
// deletion of that item lays its tombstone and a soft /clear deletes the
// row. The row, held in memory (the edit's write by row, editHeldRow) or
// kept aside (by message, editRow), stays as the clear left it: the edit's
// caption, every item and upload, soft-deleted; none of its uploads is
// deleted on the Files API.
func TestEditCleared_ARowClearedAfterAnEditsWriteIsLeftAsTheClearLeftIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, aside := range []bool{false, true} {
		t.Run(fmt.Sprintf("the row aside %v", aside), func(t *testing.T) {
			b, stub := businessVideoBot(t)
			_ = captureInfo(t)
			_ = captureErrors(t)
			row := editedAlbum(t, b)
			if aside {
				require.NoError(t, b.db.Model(&Message{}).Where("id = ?", row.ID).Update("aside", true).Error)
			} else {
				b.getOrCreateChatMemory(shopChat)
			}
			fired := afterEditWrite(t, b, "ALBUM, edited", func() {
				b.buryMessages(shopChat, []int{20})
				require.NoError(t, b.db.Session(&gorm.Session{NewDB: true}).Delete(&Message{}, row.ID).Error) // the soft clear's delete
			})

			b.handleUpdate(context.Background(), nil, captionEdited(customer, 20, "ALBUM, edited"))
			waitAllIdle(t, b)

			require.True(t, fired.Load(), "the clear came just after the edit's write")
			left := albumRow(t, b, row.ID)
			assert.True(t, left.DeletedAt.Valid, "soft-deleted by the clear")
			assert.Equal(t, "ALBUM, edited", left.Text, "as the clear left it")
			assert.Equal(t, 20, left.TelegramMessageID)
			assert.Equal(t, []int{20, 21, 22}, left.TelegramMessageIDs)
			assert.Equal(t, []string{"f20", "f21", "f22"}, left.ImageFileIDs)
			assert.Empty(t, stub.deletedFiles(), "none of its uploads is deleted")
		})
	}
}
