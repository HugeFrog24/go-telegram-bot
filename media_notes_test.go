package main

// Video Task 4, M4: a row's media notes follow their item. A deletion of an
// item takes its note on every path that cuts a row by item (cutRow, and so
// the trims, the debt's view and its payment; the deletion of an album's
// first item as its row is stored; a deletion applied to a row stored late),
// and a row goes whole once no image, no text and no note that counts on
// what is left of it is left (round 2, N1: a note counts only on an item
// its row stands for; media_note_counts_test.go). Rows with no notes go
// exactly as before.

import (
	"context"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// labelledLeft is what labelledAlbum keeps once each of its items gone is
// deleted.
type labelledLeft struct {
	text   string
	files  []string
	items  []int
	labels []string
	notes  []MediaNote
}

// labelledAlbumWithout is labelledAlbum as the deletion of item gone leaves
// it.
var labelledAlbumWithout = map[int]labelledLeft{
	20: {"", []string{"f21", "f22"}, []int{21, 22}, []string{"L-21", "L-22"}, []MediaNote{{TelegramMessageID: 22, Note: "N-22"}}},
	21: {"ALBUM", []string{"f20", "f22"}, []int{20, 22}, []string{"", "L-22"},
		[]MediaNote{{TelegramMessageID: 20, Note: "N-20"}, {TelegramMessageID: 22, Note: "N-22"}}},
	22: {"ALBUM", []string{"f20", "f21"}, []int{20, 21}, []string{"", "L-21"}, []MediaNote{{TelegramMessageID: 20, Note: "N-20"}}},
}

// assertAlbumIs asserts that m, a row or a copy of labelledAlbum's, is as
// want.
func assertAlbumIs(t *testing.T, want labelledLeft, m Message, what string) {
	t.Helper()
	assert.Equal(t, want.text, m.Text, what)
	assert.Equal(t, want.files, m.ImageFileIDs, what)
	assert.Equal(t, want.items, m.TelegramMessageIDs, what)
	assert.Equal(t, want.labels, m.ImageLabels, what+": each label with its image")
	assert.Equal(t, want.notes, m.MediaNotes, what+": the deleted item's note goes")
}

// M4: the customer's deletion of one item of an album with labels and
// per-item notes takes that item's image, label and note, from the row and
// from memory; the others stay aligned.
func TestDeletion_AnAlbumItemTakesItsImageLabelAndNote(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for id, want := range labelledAlbumWithout {
		t.Run("item "+strconv.Itoa(id), func(t *testing.T) {
			b, _ := businessVideoBot(t)
			_ = captureInfo(t)
			_ = captureErrors(t)
			row := labelledAlbum(t, b)
			b.getOrCreateChatMemory(shopChat)

			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, id))
			waitAllIdle(t, b)

			assertAlbumIs(t, want, albumRow(t, b, row.ID), "the row")
			held, ok := heldCopy(b, row.ID)
			require.True(t, ok)
			assertAlbumIs(t, want, held, "memory")
		})
	}
}

// M4 with the trim failing: the deletion is owed (M2). Memory's copy is cut
// at once; a load cuts the row as the debt leaves it (owedView); and the
// debt's payment trims the row, the item's label and note with it.
func TestDeletion_AFailedTrimOwesTheItemsLabelAndNote(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	row := labelledAlbum(t, b)
	b.getOrCreateChatMemory(shopChat)
	arm := failTrims(t, b.db)
	want := labelledAlbumWithout[22]

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 22))
	waitAllIdle(t, b)

	require.True(t, owes(b, shopChat), "the trim failed, and is owed")
	require.Equal(t, []int{20, 21, 22}, albumRow(t, b, row.ID).TelegramMessageIDs, "the row is as it was")
	held, ok := heldCopy(b, row.ID)
	require.True(t, ok)
	assertAlbumIs(t, want, held, "memory, cut at once")

	b.chatMemoriesMu.Lock()
	delete(b.chatMemories, shopChat) // as an unload would, the debt kept
	b.chatMemoriesMu.Unlock()
	b.getOrCreateChatMemory(shopChat)
	held, ok = heldCopy(b, row.ID)
	require.True(t, ok)
	assertAlbumIs(t, want, held, "a load, as the debt leaves the row")

	arm.Store(false)
	b.payDebts()
	assert.False(t, owes(b, shopChat), "paid")
	assertAlbumIs(t, want, albumRow(t, b, row.ID), "the row, trimmed by the payment")
}

// M4: a deletion handled before the row recorded the message it lands on
// (discardIfDeleted, R1) takes that item's image, label and note, as the
// deletion would have.
func TestDeletion_HandledBeforeTheRowTakesTheItemsLabelAndNote(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 22)) // no row stands for it yet: a tombstone
	waitAllIdle(t, b)
	row := labelledAlbum(t, b)

	cut, whole := b.discardIfDeleted(row)

	require.False(t, whole)
	want := labelledAlbumWithout[22]
	assertAlbumIs(t, want, cut, "what the caller goes on with")
	assertAlbumIs(t, want, albumRow(t, b, row.ID), "the row")
}

// notedArrival stores the customer's album row as its first item, 20,
// arrives (storeAlbumArrival): standing for that item alone, its caption
// on it, with a note on it.
func notedArrival(t *testing.T, b *Bot) Message {
	t.Helper()
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "CAPTION", true)
	row.TelegramMessageID, row.TelegramMessageIDs, row.Aside = 20, []int{20}, true
	row.MediaNotes = []MediaNote{{TelegramMessageID: 20, Note: "N-20"}}
	require.NoError(t, b.storeMessage(&row))
	return row
}

// M4: the deletion of an album's first item, handled as its row was stored
// (blankDeletedArrival), takes the item's note with its message and
// caption, only while the row is still as stored (a compare-and-set): a
// write meanwhile of the notes alone, or of the labels alone, is never
// written over.
func TestBlankDeletedArrival_TakesTheItemsNote(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("as stored", func(t *testing.T) {
		b, _ := businessVideoBot(t)
		row := notedArrival(t, b)

		kept := b.blankDeletedArrival(row)

		assert.Nil(t, kept.MediaNotes, "the album keeps no note of it")
		got := albumRow(t, b, row.ID)
		assert.Empty(t, got.Text)
		assert.Zero(t, got.TelegramMessageID)
		assert.Nil(t, got.TelegramMessageIDs)
		assert.Nil(t, got.MediaNotes)
		assert.True(t, isNull(t, b, row.ID, "media_notes"), "none: NULL")
	})
	for column, meanwhile := range map[string]string{
		"media_notes":  `[{"id":20,"note":"N-20"},{"id":21,"note":"M-21"}]`,
		"image_labels": `["M-L"]`,
	} {
		t.Run(column+" written meanwhile", func(t *testing.T) {
			b, _ := businessVideoBot(t)
			_ = captureErrors(t)
			row := notedArrival(t, b)
			require.NoError(t, b.db.Session(&gorm.Session{NewDB: true}).
				Exec("UPDATE messages SET "+column+" = ? WHERE id = ?", meanwhile, row.ID).Error)

			b.blankDeletedArrival(row)

			got := albumRow(t, b, row.ID)
			assert.Equal(t, "CAPTION", got.Text, "the row is not as stored: not written")
			var now string
			require.NoError(t, b.db.Raw("SELECT "+column+" FROM messages WHERE id = ?", row.ID).Scan(&now).Error)
			assert.JSONEq(t, meanwhile, now, "what was written meanwhile stays")
		})
	}
}

// M4 and N1, the whole-row rule: an album goes whole once it keeps no
// image, no text and no note that counts on what is left of it (noteCounts):
// a note of an item it still stands for. A note of a live, listed item keeps
// it, its own message's once what is left lists none; a note of a deleted
// item, a blank one, one of an item the row does not list, or of item 0,
// does not. The cut keeps exactly the notes that count on what it leaves. A
// row with no notes goes as before. An album before its uploads (its items'
// messages alone) goes once no item is left, whatever its notes.
func TestCutRow_NotesOfLiveItemsKeepARow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureErrors(t) // a note that does not count is logged as it goes
	photo := func(notes ...MediaNote) Message {
		return Message{IsUser: true, Text: "CAP", TelegramMessageID: 20, ImageFileIDs: []string{"f20"}, TelegramMessageIDs: []int{20},
			ImageLabels: []string{"L-20"}, MediaNotes: notes}
	}
	album := func(notes ...MediaNote) Message {
		return Message{IsUser: true, TelegramMessageID: 20, ImageFileIDs: []string{"f20", "f21"}, TelegramMessageIDs: []int{20, 21}, MediaNotes: notes}
	}
	// outside is a photo row whose own message 30 its list leaves out: once
	// its photo goes, what is left lists nothing, and so stands for 30; but a
	// note on 30 did not count before the cut, so it keeps nothing after it
	// either (C0 (a): a note never comes to count).
	outside := func(notes ...MediaNote) Message {
		return Message{IsUser: true, TelegramMessageID: 30, ImageFileIDs: []string{"f20"}, TelegramMessageIDs: []int{20}, MediaNotes: notes}
	}
	items := func(notes ...MediaNote) Message {
		return Message{IsUser: true, Text: "CAP", TelegramMessageID: 20, TelegramMessageIDs: []int{20, 21}, MediaNotes: notes}
	}
	for name, c := range map[string]struct {
		row   Message
		gone  []int
		whole bool
		notes []MediaNote
	}{
		"no notes, as before":                      {photo(), []int{20}, true, nil},
		"a note of the deleted item":               {photo(MediaNote{20, "N-20"}), []int{20}, true, nil},
		"a note of a live, listed item":            {album(MediaNote{21, "N-21"}), []int{20}, false, []MediaNote{{21, "N-21"}}},
		"a note of an unlisted item keeps nothing": {photo(MediaNote{21, "N-21"}), []int{20}, true, nil},
		"a note of item 0 keeps nothing":           {photo(MediaNote{0, "N-0"}), []int{20}, true, nil},
		"its own message's note, unlisted before":  {outside(MediaNote{30, "N-30"}), []int{20}, true, nil},
		"a blank note on it keeps nothing":         {outside(MediaNote{30, " "}), []int{20}, true, nil},
		"the cut drops a note that does not count": {album(MediaNote{21, "N-21"}, MediaNote{22, "N-22"}), []int{20}, false, []MediaNote{{21, "N-21"}}},
		"items: one left":                          {items(MediaNote{20, "N-20"}, MediaNote{21, "N-21"}), []int{20}, false, []MediaNote{{21, "N-21"}}},
		"items: none left":                         {items(MediaNote{20, "N-20"}, MediaNote{21, "N-21"}), []int{20, 21}, true, nil},
		"items: none left, a stray note":           {items(MediaNote{22, "N-22"}), []int{20, 21}, true, nil},
		"items: none left, a note on its own message": {Message{IsUser: true, Text: "CAP", TelegramMessageID: 30, TelegramMessageIDs: []int{20, 21},
			MediaNotes: []MediaNote{{30, "N-30"}}}, []int{20, 21}, true, nil},
		"items: nothing of them deleted":                  {items(MediaNote{20, "N-20"}), []int{30}, false, []MediaNote{{20, "N-20"}}},
		"items: the cut drops a note that does not count": {items(MediaNote{20, "N-20"}, MediaNote{22, "N-22"}), []int{21}, false, []MediaNote{{20, "N-20"}}},
		"a text row with a note of its own":               {Message{IsUser: true, Text: "T", TelegramMessageID: 30, MediaNotes: []MediaNote{{30, "N-30"}}}, []int{30}, true, nil},
	} {
		t.Run(name, func(t *testing.T) {
			gone := make(map[int]bool)
			for _, id := range c.gone {
				gone[id] = true
			}

			cut, _, whole := cutRow(c.row, gone)

			assert.Equal(t, c.whole, whole)
			if !whole {
				assert.Equal(t, c.notes, cut.MediaNotes)
			}
		})
	}
}

// M4 and N1, the whole-row rule in the database: the deletion of an
// album's last photo leaves what is left standing for no item its note
// names, its own or another's, so the row goes whole, for good, from the
// database and from memory, as one with no note does. (At b7dc085 another
// item's note kept the row, standing for the deleted message alone, holding
// a note no deletion reached: blind P2, scoped finding 2.)
func TestDeletion_ARowStandingForNoNotedItemGoesWhole(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, own := range []bool{true, false} {
		t.Run(map[bool]string{true: "its own note", false: "another item's note"}[own], func(t *testing.T) {
			b, _ := businessVideoBot(t)
			_ = captureInfo(t)
			_ = captureErrors(t)
			row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "CAP", true)
			row.TelegramMessageID, row.ImageFileIDs, row.TelegramMessageIDs, row.ImageLabels = 20, []string{"f20"}, []int{20}, []string{"L-20"}
			noted := 21
			if own {
				noted = 20
			}
			row.MediaNotes = []MediaNote{{TelegramMessageID: noted, Note: "N"}}
			require.NoError(t, b.storeMessage(&row))
			b.getOrCreateChatMemory(shopChat)

			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20))
			waitAllIdle(t, b)

			assert.Zero(t, albumRow(t, b, row.ID).ID, "nothing of it that counts is left: it goes for good")
			_, held := heldCopy(b, row.ID)
			assert.False(t, held, "and out of memory")
		})
	}
}

// M4 (S8): a running turn that read a note the deletion takes restarts
// without it, as one that read a photo or a caption the deletion takes
// does: an album the deletion changes is one that loses a photo, its
// caption, or a note. Here an album before its uploads, its items' messages
// alone with a note on each, loses item 21.
func TestDeletion_ATurnThatReadANoteItTakesRestarts(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newHoldingStubOf(t, [][]string{candleFarmStream()}, 1, 0)
	b, _ := historyTestBot(t, stub.anthropicStub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "", true)
	row.TelegramMessageIDs = []int{20, 21}
	row.MediaNotes = []MediaNote{{TelegramMessageID: 20, Note: "NOTE-20"}, {TelegramMessageID: 21, Note: "NOTE-21"}}
	require.NoError(t, b.storeMessage(&row))
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 30, customer, "what about those?"))
	}()
	stub.waitRequests(t, 1)
	require.Contains(t, string(stub.body(t, 0)), "NOTE-21", "the turn read the note")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
	stub.open(0)
	<-done
	stub.waitRequests(t, 2)
	waitAllIdle(t, b)

	assert.NotContains(t, string(stub.body(t, 1)), "NOTE-21", "the rerun reads the album without the deleted item's note")
	assert.Contains(t, string(stub.body(t, 1)), "NOTE-20")
}

// M4, blanking: a row kept for its uploads (keepForFileCleanup) loses its
// labels and notes with the rest of what made it a message, and keeps its
// uploads' ids for the cleanup, as before.
func TestKeptRow_BlankingTakesLabelsAndNotes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	row := labelledAlbum(t, b)
	require.NoError(t, b.db.Delete(&Message{}, row.ID).Error)

	require.True(t, b.keepForFileCleanup([]uint{row.ID}))

	got := albumRow(t, b, row.ID)
	assert.Equal(t, row.ImageFileIDs, got.ImageFileIDs, "kept for the cleanup")
	assert.Empty(t, got.Text)
	assert.True(t, isNull(t, b, row.ID, "image_labels"), "its labels go")
	assert.True(t, isNull(t, b, row.ID, "media_notes"), "its notes go")
}

// M4, blanking: the start's blanking pass (blankOldKeptRows) finds a kept
// row that holds nothing personal but labels, or nothing but notes
// (keptRowNotBlank), and blanks it.
func TestKeptRow_NotBlankFindsLabelsOrNotes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for column, value := range map[string]string{"image_labels": `["L"]`, "media_notes": `[{"id":20,"note":"N"}]`} {
		t.Run(column, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureInfo(t)
			oldKeptRows(t, b, 1)
			b.blankOldKeptRows()
			require.Zero(t, notBlank(t, b), "blank")
			require.NoError(t, b.db.Exec("UPDATE messages SET "+column+" = ? WHERE deleted_at IS NOT NULL", value).Error)
			require.EqualValues(t, 1, notBlank(t, b), column+" alone is not blank")

			b.keptCursor = 0
			b.blankOldKeptRows()

			assert.Zero(t, notBlank(t, b), "blanked")
		})
	}
}

// M5 (L1's reapply): a caption edit raced by the customer's deletion of the
// captioned item, which lands as the edit is written. The edit writes text
// alone; reading the row again, it applies the deletion to what it wrote
// (reapplyDeletions), whose trim takes the caption back off, and the
// item's image, label and note with it: the other items' stay aligned, on
// the row and in memory.
func TestEditDeleted_ARacedCaptionEditKeepsTheLabelsAndNotesAligned(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	row := labelledAlbum(t, b)
	b.getOrCreateChatMemory(shopChat)
	writes := atEditWrite(t, b, "ALBUM, edited", func() {
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20))
	})

	b.handleUpdate(context.Background(), nil, captionEdited(customer, 20, "ALBUM, edited"))
	waitAllIdle(t, b)

	require.EqualValues(t, 1, writes.Load(), "the deletion landed as the edit was written")
	want := labelledAlbumWithout[20]
	assertAlbumIs(t, want, albumRow(t, b, row.ID), "the row")
	held, ok := heldCopy(b, row.ID)
	require.True(t, ok)
	assertAlbumIs(t, want, held, "memory")
}

// M5: an edit of the caption while another item's trim is owed (its write
// failed): memory refuses nothing, as the owed trim leaves the caption
// (owedView of the edited copy), and the edit changes the text alone. The
// labels and notes stay as the owed trim left memory's copy, and the
// payment trims the row's, aligned.
func TestEditDeleted_AnEditWithAnotherItemsTrimOwedKeepsTheLabelsAndNotes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	row := labelledAlbum(t, b)
	b.getOrCreateChatMemory(shopChat)
	arm := failTrims(t, b.db)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 22))
	waitAllIdle(t, b)
	require.True(t, owes(b, shopChat))

	b.handleUpdate(context.Background(), nil, captionEdited(customer, 20, "ALBUM, edited"))
	waitAllIdle(t, b)

	want := labelledAlbumWithout[22]
	want.text = "ALBUM, edited"
	held, ok := heldCopy(b, row.ID)
	require.True(t, ok)
	assertAlbumIs(t, want, held, "memory: the edit, and the owed trim's cut")
	got := albumRow(t, b, row.ID)
	assert.Equal(t, "ALBUM, edited", got.Text, "the row takes the edit")
	assert.Equal(t, row.ImageLabels, got.ImageLabels, "and nothing else: its trim is owed")
	assert.Equal(t, row.MediaNotes, got.MediaNotes)

	arm.Store(false)
	b.payDebts()
	assertAlbumIs(t, want, albumRow(t, b, row.ID), "the row, once the trim is paid")
}

// M4: an album's trim compares the notes as read, as it does the lists and
// the labels: a write of the notes alone meanwhile is never written over.
// The trim reads the row again, and takes the deleted item's note out of
// the notes as they are then.
func TestTrimAlbumRow_NeverUndoesAWriteOfTheNotesAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	row := labelledAlbum(t, b)
	fired := beforeRowWrite(t, b, aTrim, func() {
		require.NoError(t, b.db.Session(&gorm.Session{NewDB: true}).
			Exec(`UPDATE messages SET media_notes = '[{"id":20,"note":"M-20"},{"id":21,"note":"M-21"},{"id":22,"note":"M-22"}]' WHERE id = ?`, row.ID).Error)
	})

	_, _, kept, err := b.trimAlbumRow(row, map[int]bool{21: true})

	require.NoError(t, err)
	require.True(t, kept)
	require.True(t, fired.Load(), "the notes changed between the trim's read and its write")
	got := albumRow(t, b, row.ID)
	assert.Equal(t, []string{"f20", "f22"}, got.ImageFileIDs)
	assert.Equal(t, []MediaNote{{TelegramMessageID: 20, Note: "M-20"}, {TelegramMessageID: 22, Note: "M-22"}}, got.MediaNotes,
		"the notes written meanwhile stay, 21's gone")
}
