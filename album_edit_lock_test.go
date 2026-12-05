package main

// Batch C2 round 2, R2-3 (the scoped review's findings 2 and 3, its probes
// P1 and P4): two tests of what HC2-19's record write already does. The
// album's lock is held from the write's look at the kept edits to its end,
// so an edit handled meanwhile waits for the write and then goes to the row
// (P1); and an edit kept before the album's row is stored, which no row
// write could take then, is the row's caption once the record is written,
// though the row names its item already (P4).

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// P1: the captioned item handled last; its caption's edit is handled on a
// goroutine of its own as the album's record write is first tried, the
// album's lock held, and the write waits up to 1.5 s for that edit's update
// to return. It cannot return meanwhile: it waits for the write, then finds
// the album recorded and goes to the row, which names the item by then, so
// the row ends with it. A write that let the lock go before it wrote would
// see the edit return during the write, and write the old caption over it.
func TestAlbumEdit_AnEditAtTheRecordWriteWaitsForTheWrite(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, video := range []bool{true, false} {
		t.Run(fmt.Sprintf("video on %v", video), func(t *testing.T) {
			b, stub, logged := earlyEditBot(t, video)
			var returnedDuringWrite atomic.Bool
			editDone := make(chan struct{})
			fired := atAlbumRecordWrite(t, b, func() {
				go func() {
					defer close(editDone)
					b.handleUpdate(context.Background(), nil, captionEdited(customer, 21, "NEW caption"))
				}()
				select {
				case <-editDone:
					returnedDuringWrite.Store(true)
				case <-time.After(1500 * time.Millisecond):
				}
			})

			photosOfAlbum(b, map[int]string{21: "OLD caption"}, 20, 21)
			albumAnswered(t, b, stub)
			await(t, editDone, "the edit's update")
			waitAllIdle(t, b)

			require.True(t, fired.Load(), "the edit came as the record was written")
			assert.False(t, returnedDuringWrite.Load(), "the edit waits for the record write")
			row := albumRow(t, b, rowOfAlbum(t, b))
			assert.Equal(t, "NEW caption", row.Text, "and then goes to the row")
			assert.Equal(t, 21, row.TelegramMessageID)
			assert.NotContains(t, logged.String(), "kept for its album's record", "the album keeps no edit once its record write has begun")
		})
	}
}

// P4: the captioned item 21 handled first; its caption's edit is handled
// just before its row is created (storeAlbumArrival: the album is in flight,
// its row not there yet), so the album keeps it and no row takes it. The
// row is then stored naming 21, with the old caption; the record write
// writes the kept edit all the same, on a bot with video on and off.
func TestAlbumEdit_AnEditKeptBeforeTheRowIsStoredIsItsCaption(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, video := range []bool{true, false} {
		t.Run(fmt.Sprintf("video on %v", video), func(t *testing.T) {
			b, stub, logged := earlyEditBot(t, video)
			var fired atomic.Bool
			require.NoError(t, b.db.Callback().Create().Before("gorm:begin_transaction").Register("test:at_album_store", func(db *gorm.DB) {
				if m, ok := db.Statement.Dest.(*Message); ok && m.Aside && m.TelegramMessageID == 21 && fired.CompareAndSwap(false, true) {
					b.handleUpdate(context.Background(), nil, captionEdited(customer, 21, "NEW caption"))
				}
			}))
			t.Cleanup(func() { _ = b.db.Callback().Create().Remove("test:at_album_store") })

			photosOfAlbum(b, map[int]string{21: "OLD caption"}, 21, 20)
			albumAnswered(t, b, stub)

			require.True(t, fired.Load(), "the edit came as the row was stored")
			assert.Contains(t, logged.String(), fmt.Sprintf("edit to the caption of message 21 in chat %d via business connection bc1 kept for its album's record", customer.ID))
			row := albumRow(t, b, rowOfAlbum(t, b))
			assert.Equal(t, "NEW caption", row.Text, "the kept edit is the caption")
			assert.Equal(t, 21, row.TelegramMessageID)
			assert.True(t, requestHas(t, stub, 0, "NEW caption"))
			assert.False(t, requestHas(t, stub, 0, "OLD caption"))
		})
	}
}
