package main

// Video Task 6, A5: an album's record write (recordAlbum) is one
// compare-and-set onto its row as its items' arrivals left it, as a single
// message's is (recordMedia), in place of recordPhotoUploads' blind write,
// and routed so by its caller (scoped Task 5 r1 SM13). A caption edited
// during the album's upload survives it (SPA9); a miss reads the row again
// and writes the items it still lists, whose own message is always one of
// them; the album's notes are none of its write's (Task 4 SM4). What an
// album keeps of its items (keptUploads) lists every item with its picture,
// its caption taken from whichever item holds it (blind Task 3 r3 #1).

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// SPA9 for albums (scoped Task 3 r4 #5, carried here by Task 5): an
// album's caption, on its first item, edited while the album's uploads
// run, survives the album's record write: the row keeps the new caption
// with both photos recorded, and the model is asked about it alone. (At
// 49bba7d recordPhotoUploads wrote the arrival's caption back over the
// edit.)
func TestRecordWrite_AnAlbumsCaptionEditedDuringItsUploadSurvives(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	started, release := stub.holdUploads(t)

	b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: shopPhoto(20, "alb", "OLD caption")})
	b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: shopPhoto(21, "alb", "")})
	await(t, started, "the album's uploads")
	b.handleUpdate(context.Background(), nil, captionEdited(customer, 20, "NEW caption"))
	release()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 10*time.Second, 5*time.Millisecond, "the album is answered")
	waitAllIdle(t, b)

	row := albumRow(t, b, rowOfAlbum(t, b))
	assert.Equal(t, "NEW caption", row.Text, "the edit survives the album's record write")
	assert.Equal(t, 20, row.TelegramMessageID)
	assert.Equal(t, []int{20, 21}, row.TelegramMessageIDs)
	assert.Len(t, row.ImageFileIDs, 2, "and the record is written")
	assert.True(t, requestHas(t, stub, 0, "NEW caption"))
	assert.False(t, requestHas(t, stub, 0, "OLD caption"), "the caption edited away is never sent")
}

// albumArrival stores, in the Business chat, an album's row as its items'
// arrivals leave it (storeAlbumArrival, recordAlbumItem): standing for the
// items ids, its own message own (0: none) with caption as its text.
func albumArrival(t *testing.T, b *Bot, own int, caption string, ids ...int) Message {
	t.Helper()
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", caption, true)
	row.TelegramMessageID, row.TelegramMessageIDs, row.Aside = own, ids, true
	require.NoError(t, b.storeMessage(&row))
	return row
}

// beforeFirstRecordWrite runs write, a statement on its own session, just
// before the first record write of an album's row (gorm's Updates with a
// *Message), as a deletion's trim or an edit landing then would.
func beforeFirstRecordWrite(t *testing.T, b *Bot, write string, args ...any) *atomic.Bool {
	t.Helper()
	var fired atomic.Bool
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:before_album_record", func(db *gorm.DB) {
		if _, ok := db.Statement.Dest.(*Message); ok && fired.CompareAndSwap(false, true) {
			require.NoError(t, b.db.Session(&gorm.Session{NewDB: true}).Exec(write, args...).Error)
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:before_album_record") })
	return &fired
}

// A5 (inputs §4.8): a miss reads the album's row again and writes onto it
// only the items it still lists, their pictures and labels aligned: a
// deletion's trim landing just before the write took item 21. Its upload
// is deleted again, as no row holds it; the caption, on item 20, stays.
// When the trim took the captioned item instead, its caption goes with it,
// and the row's own message is the first item kept, one of its list.
func TestRecordAlbum_AMissWritesTheItemsStillListed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name      string
		trim      string // the row after the deletion's trim, as SQL
		items     []int
		own       int
		text      string
		lostFiles []string
	}{
		{"a plain item", "telegram_message_ids = '[20,22]'", []int{20, 22}, 20, "ALBUM", []string{"/v1/files/f21"}},
		{"the captioned item", "telegram_message_ids = '[21,22]', telegram_message_id = 0, text = ''", []int{21, 22}, 21, "", []string{"/v1/files/f20"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			stub := newAnthropicStub(t)
			b, _ := historyTestBot(t, stub)
			_ = captureInfo(t)
			liftFilesPace(b)
			row := albumArrival(t, b, 20, "ALBUM", 20, 21, 22)
			fired := beforeFirstRecordWrite(t, b, "UPDATE messages SET "+c.trim+" WHERE id = ?", row.ID)
			rec := mediaRecord{images: []string{"f20", "f21", "f22"}, items: []int{20, 21, 22}, labels: []string{"", "L-21", "L-22"},
				text: "ALBUM", own: 20, album: true}

			kept, ok := b.recordMediaRow(context.Background(), row, rec, shopTarget, "photo")

			require.True(t, fired.Load())
			require.True(t, ok)
			got := albumRow(t, b, row.ID)
			for _, m := range []Message{kept, got} {
				assert.Equal(t, c.items, m.TelegramMessageIDs, "the items it still lists")
				assert.Len(t, m.ImageFileIDs, len(c.items))
				assert.Len(t, m.ImageLabels, len(c.items), "their labels aligned")
				assert.Equal(t, c.own, m.TelegramMessageID, "its own message one of them")
				assert.Equal(t, c.text, m.Text)
			}
			for i, id := range c.items {
				assert.Equal(t, fmt.Sprintf("f%d", id), got.ImageFileIDs[i])
			}
			assert.Eventually(t, func() bool { return slices.Equal(stub.deletedFiles(), c.lostFiles) }, 5*time.Second, 5*time.Millisecond,
				"the upload no row holds is deleted again")
		})
	}
}

// A5 (T4 r2 #2, blind T3 r3 #1): the album's own message is always one it
// lists. Its caption on a later item (the first uncaptioned: the row names
// no message of its own at arrival) is recorded with that item as its own;
// a caption on an item a deletion took meanwhile goes, and the row keeps
// its own message and caption, when it still lists that message, or the
// first item kept, with none.
func TestRecordAlbum_ItsOwnMessageIsAlwaysListed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name      string
		own       int
		caption   string
		trim      string
		recOwn    int
		recText   string
		wantOwn   int
		wantText  string
		wantItems []int
	}{
		{name: "a caption on a later item", recOwn: 22, recText: "ON 22", wantOwn: 22, wantText: "ON 22", wantItems: []int{20, 21, 22}},
		{name: "no caption at all", recOwn: 20, wantOwn: 20, wantItems: []int{20, 21, 22}},
		{name: "the later captioned item deleted meanwhile", own: 20, caption: "ON 20", trim: "telegram_message_ids = '[20,21]'",
			recOwn: 22, recText: "ON 22", wantOwn: 20, wantText: "ON 20", wantItems: []int{20, 21}},
		{name: "the captioned first item deleted meanwhile", own: 20, caption: "ON 20",
			trim: "telegram_message_ids = '[21,22]', telegram_message_id = 0, text = ''", recOwn: 20, recText: "ON 20",
			wantOwn: 21, wantItems: []int{21, 22}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			row := albumArrival(t, b, c.own, c.caption, 20, 21, 22)
			if c.trim != "" {
				beforeFirstRecordWrite(t, b, "UPDATE messages SET "+c.trim+" WHERE id = ?", row.ID)
			}

			written, recorded, err := b.recordAlbum(row, mediaRecord{images: []string{"f20", "f21", "f22"}, items: []int{20, 21, 22},
				text: c.recText, own: c.recOwn, album: true})

			require.NoError(t, err)
			require.True(t, recorded)
			got := albumRow(t, b, row.ID)
			for _, m := range []Message{written, got} {
				assert.Equal(t, c.wantItems, m.TelegramMessageIDs)
				assert.Equal(t, c.wantOwn, m.TelegramMessageID)
				assert.Contains(t, m.TelegramMessageIDs, m.TelegramMessageID, "its own message is listed")
				assert.Equal(t, c.wantText, m.Text)
			}
		})
	}
}

// A5: a row that lists none of the album's items (no writer leaves one so:
// a deletion that empties an album's list takes its row whole) is not
// written: nothing of the record would be listed.
func TestRecordAlbum_ARowListingNoneOfItsItemsIsNotWritten(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	row := albumArrival(t, b, 40, "OTHER", 40)

	_, recorded, err := b.recordAlbum(row, mediaRecord{images: []string{"f20"}, items: []int{20}, own: 20, text: "ALBUM", album: true})

	require.NoError(t, err)
	assert.False(t, recorded)
	got := albumRow(t, b, row.ID)
	assert.Nil(t, got.ImageFileIDs, "nothing is written")
	assert.Equal(t, "OTHER", got.Text)
	assert.Equal(t, 40, got.TelegramMessageID)
}

// Task 4 SM4, for albums: an album's record write leaves media_notes as
// they are (an album's record carries none); a note there still counts
// on the row as written. One that would not count is refused, a writer's
// bug, and so is a row holding uploads already: nothing is written.
func TestRecordAlbum_LeavesTheNotesAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	rec := mediaRecord{images: []string{"f20", "f21"}, items: []int{20, 21}, own: 20, text: "ALBUM", album: true}
	t.Run("a note that counts", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		row := albumArrival(t, b, 20, "ALBUM", 20, 21)
		require.NoError(t, b.db.Exec(`UPDATE messages SET media_notes = '[{"id":21,"note":"N-21"}]' WHERE id = ?`, row.ID).Error)
		row.MediaNotes = []MediaNote{{TelegramMessageID: 21, Note: "N-21"}}

		written, recorded, err := b.recordAlbum(row, rec)

		require.NoError(t, err)
		require.True(t, recorded)
		var stored string
		require.NoError(t, b.db.Raw("SELECT media_notes FROM messages WHERE id = ?", row.ID).Scan(&stored).Error)
		assert.Equal(t, `[{"id":21,"note":"N-21"}]`, stored, "the notes are left as they are")
		assert.True(t, noteCounts(written, 21))
		assert.Equal(t, []string{"f20", "f21"}, albumRow(t, b, row.ID).ImageFileIDs)
	})
	t.Run("a note that would not count", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		logged := captureErrors(t)
		row := albumArrival(t, b, 20, "ALBUM", 20, 21)
		row.MediaNotes = []MediaNote{{TelegramMessageID: 22, Note: "SECRET"}}
		require.NoError(t, b.db.Exec(`UPDATE messages SET media_notes = '[{"id":22,"note":"SECRET"}]' WHERE id = ?`, row.ID).Error)

		_, recorded, err := b.recordAlbum(row, rec)

		assert.ErrorIs(t, err, errNoteWouldNotCount)
		assert.False(t, recorded)
		assert.Nil(t, albumRow(t, b, row.ID).ImageFileIDs, "nothing is written")
		assert.NotContains(t, logged.String(), "SECRET")
	})
	t.Run("a row holding uploads", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		_ = captureErrors(t)
		row := albumArrival(t, b, 20, "ALBUM", 20, 21)
		require.NoError(t, b.db.Exec(`UPDATE messages SET image_file_ids = '["other"]' WHERE id = ?`, row.ID).Error)

		_, recorded, err := b.recordAlbum(row, rec)

		assert.ErrorIs(t, err, errRowHoldsMedia)
		assert.False(t, recorded)
		assert.Equal(t, []string{"other"}, albumRow(t, b, row.ID).ImageFileIDs, "never written over")
	})
}

// A5 (blind Task 3 r3 #1): what an album keeps of its items lists every
// item kept with its picture, in item order, and takes its caption from
// whichever item holds it, with that item as its own message: never an
// item with no picture, nor one dropped as deleted, whose captions go with
// them. A photo album has no labels (nil).
func TestKeptUploads_ListsEveryItemWithItsPicture(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	item := func(id int, caption string) *models.Message { return &models.Message{ID: id, Caption: caption} }
	items := []*models.Message{item(20, "NO PICTURE"), item(21, ""), item(22, "ON 22"), item(23, "DELETED")}

	up := keptUploads(items, []string{"", "f21", "f22", "f23"}, []string{"", "", "L-22", ""}, []bool{false, false, false, true})

	assert.Equal(t, []string{"f21", "f22"}, up.fileIDs)
	assert.Equal(t, []int{21, 22}, up.messageIDs)
	assert.Equal(t, []string{"", "L-22"}, up.labels)
	assert.Equal(t, "ON 22", up.caption)
	assert.Equal(t, 22, up.captionID)

	up = keptUploads(items[:2], []string{"", "f21"}, []string{"", ""}, []bool{false, false})
	assert.Equal(t, 21, up.captionID, "the first item kept, one it lists")
	assert.Empty(t, up.caption, "the caption of an item with no picture goes with it")
	assert.Nil(t, up.labels, "no labels at all")
}
