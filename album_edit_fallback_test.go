package main

// Batch C2 round 2, R2-1 (the scoped review's finding 1, its probes P2a, P2b
// and P2c): the album's record write may write its row on another item than
// the one whose caption the album keeps (albumOnto), when a deletion takes
// that item as the record is written: on the row's own message, or on its
// first item kept. The edit the album kept that it applies is the one of the
// message the row is written on, and every other kept edit of an item the
// row lists is logged as not applied, once, by what was written: the row
// then holds what it would hold had each kept edit come just after the
// write, when an edit goes to the row's own message alone (editRow). At
// 76744bf the write judged the kept edits against the kept caption's item
// before it wrote: an edit of the item the row fell back to was lost, and
// one applied was logged as not applied.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// notAppliedLine is the log's words for a kept edit of message id, an item
// of album row row other than its own message, not applied.
func notAppliedLine(id int, row uint) string {
	return fmt.Sprintf("edit to the caption of message %d in chat %d via business connection bc1 not applied: it is an item of album row %d other than the row's own message", id, customer.ID, row)
}

// fallBackAtTheWrite is the scoped review's P2: items 20 and 21 of the
// customer's album, with captions, handled in that order; while the photos
// upload, each edit in edits is handled (in item order); item 21, the one
// whose caption the album keeps, is deleted as the record is written, so
// the row is written on item 20. It returns the row, the bot's stub and
// the info log.
func fallBackAtTheWrite(t *testing.T, video bool, captions, edits map[int]string) (Message, *anthropicStub, string) {
	t.Helper()
	b, stub, logged := earlyEditBot(t, video)
	started, release := stub.holdUploads(t)
	fired := atAlbumRecordWrite(t, b, func() {
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
	})

	photosOfAlbum(b, captions, 20, 21)
	await(t, started, "the album's uploads")
	for _, id := range []int{20, 21} {
		if text, ok := edits[id]; ok {
			b.handleUpdate(context.Background(), nil, captionEdited(customer, id, text))
		}
	}
	release()
	albumAnswered(t, b, stub)

	require.True(t, fired.Load(), "item 21 was deleted as the record was written")
	return albumRow(t, b, rowOfAlbum(t, b)), stub, logged.String()
}

// P2a: item 20 came with no caption, and an edit adds one to it while the
// photos upload; the album keeps item 21's caption, and 21 is deleted as
// the record is written, so the row is written on item 20: its caption is
// the edit, as the same edit just after the write gives (the next test),
// and the edit is not logged as not applied. So too when 21's caption was
// edited as well: a kept edit of an item the write does not keep is
// neither applied nor logged. (At 76744bf the row held "" and the edit was
// logged as not applied.)
func TestAlbumEdit_AnEarlyEditOfTheMessageTheRowFallsBackToIsItsCaption(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name  string
		edits map[int]string
	}{
		{"item 20's edit alone", map[int]string{20: "ADDED caption"}},
		{"item 21's edited too", map[int]string{20: "ADDED caption", 21: "SECOND, edited"}},
	} {
		for _, video := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, video on %v", c.name, video), func(t *testing.T) {
				row, stub, logged := fallBackAtTheWrite(t, video, map[int]string{21: "SECOND caption"}, c.edits)

				assert.Equal(t, "ADDED caption", row.Text, "the edit of the message the row is written on is its caption")
				assert.Equal(t, 20, row.TelegramMessageID)
				assert.Equal(t, []int{20}, row.TelegramMessageIDs)
				assert.Len(t, row.ImageFileIDs, 1)
				assert.True(t, requestHas(t, stub, 0, "ADDED caption"), "the model is asked about the edit")
				assert.False(t, requestHas(t, stub, 0, "SECOND"), "never about the deleted item's caption")
				assert.NotContains(t, logged, "not applied", "the applied edit is not logged as not applied, nor is the deleted item's")
			})
		}
	}
}

// P2b: item 20 came captioned FIRST and was handled first, so the row names
// it as its own message from its arrival; its caption is edited while the
// photos upload, and item 21, whose caption the album keeps, is deleted as
// the record is written. The row is written on item 20, with its edit, and
// that edit is not logged as not applied. (At 76744bf the row was right,
// but the log said the edit was not applied.)
func TestAlbumEdit_AnEditAppliedToTheRowFallenBackToIsNotLoggedAsNotApplied(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, video := range []bool{true, false} {
		t.Run(fmt.Sprintf("video on %v", video), func(t *testing.T) {
			row, stub, logged := fallBackAtTheWrite(t, video,
				map[int]string{20: "FIRST caption", 21: "SECOND caption"}, map[int]string{20: "FIRST, edited"})

			assert.Equal(t, "FIRST, edited", row.Text)
			assert.Equal(t, 20, row.TelegramMessageID)
			assert.Equal(t, []int{20}, row.TelegramMessageIDs)
			assert.True(t, requestHas(t, stub, 0, "FIRST, edited"))
			assert.Contains(t, logged, fmt.Sprintf("edit to the caption of message 20 in chat %d via business connection bc1 kept for its album's record", customer.ID))
			assert.NotContains(t, logged, "not applied", "the edit applied is not logged as not applied")
		})
	}
}

// P2c, the control: P2a's album, the same edit of item 20 handled just
// after the record write, as the recorded row joins memory: the row is
// written on item 20 with no caption, and the edit then goes to it. The
// row ends as P2a's does.
func TestAlbumEdit_TheSameEditJustAfterTheWriteGivesTheSameRow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, video := range []bool{true, false} {
		t.Run(fmt.Sprintf("video on %v", video), func(t *testing.T) {
			b, stub, logged := earlyEditBot(t, video)
			fired := atAlbumRecordWrite(t, b, func() {
				b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
			})
			joined := atJoinRead(t, b, func() {
				b.handleUpdate(context.Background(), nil, captionEdited(customer, 20, "ADDED caption"))
			})

			photosOfAlbum(b, map[int]string{21: "SECOND caption"}, 20, 21)
			albumAnswered(t, b, stub)

			require.True(t, fired.Load(), "item 21 was deleted as the record was written")
			require.True(t, joined.Load(), "the edit came as the recorded row joined memory")
			row := albumRow(t, b, rowOfAlbum(t, b))
			assert.Equal(t, "ADDED caption", row.Text)
			assert.Equal(t, 20, row.TelegramMessageID)
			assert.Equal(t, []int{20}, row.TelegramMessageIDs)
			assert.NotContains(t, logged.String(), "not applied")
			assert.NotContains(t, logged.String(), "kept for its album's record", "a recorded album keeps no edit")
		})
	}
}

// A contended record write (writeRecord reads the row again and writes what
// albumOnto makes of it then) logs a kept edit not applied once, by the
// write that was made: items 20 FIRST, 21 SECOND and 22, item 20's caption
// edited while the photos upload, and item 22 deleted as the record is first
// tried, so that try misses and the next writes the row on item 21.
func TestAlbumEdit_AnEditNotAppliedIsLoggedOnceThoughTheWriteIsTriedAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, video := range []bool{true, false} {
		t.Run(fmt.Sprintf("video on %v", video), func(t *testing.T) {
			var b *Bot
			var stub *anthropicStub
			var logged *lockedBuffer
			if video {
				b, stub, _, _, _ = albumBot(t, 20, 21, 22)
				logged = captureInfoLocked(t)
			} else {
				b, stub, logged = earlyEditBot(t, false) // every file served
			}
			started, release := stub.holdUploads(t)
			fired := atAlbumRecordWrite(t, b, func() {
				b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 22))
			})

			photosOfAlbum(b, map[int]string{20: "FIRST caption", 21: "SECOND caption"}, 20, 21, 22)
			await(t, started, "the album's uploads")
			b.handleUpdate(context.Background(), nil, captionEdited(customer, 20, "FIRST, edited"))
			release()
			albumAnswered(t, b, stub)

			require.True(t, fired.Load(), "item 22 was deleted as the record was first tried")
			row := albumRow(t, b, rowOfAlbum(t, b))
			assert.Equal(t, "SECOND caption", row.Text)
			assert.Equal(t, 21, row.TelegramMessageID)
			assert.Equal(t, []int{20, 21}, row.TelegramMessageIDs)
			assert.Equal(t, 1, strings.Count(logged.String(), notAppliedLine(20, row.ID)), "logged once, by the write that was made")
			assert.False(t, storedAnywhere(t, b, "FIRST, edited"))
		})
	}
}
