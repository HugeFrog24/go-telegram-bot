package main

// Video Task 4 round 2, N3 (blind #2): labels and notes are the first free
// text the compare-and-sets carry. They are written only through gorm's
// json serializer, never through SQLite's JSON functions, so the column
// holds what Go's encoder writes, the bytes jsonColumn marshals from the
// row as read: every compare holds on its first try.

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// freeText holds what an encoder writes in more than one way: <, > and &
// (Go's encoder escapes them as \u003c, \u003e and \u0026; SQLite's JSON
// functions leave them as they are), U+2028 and U+2029 (escaped too), a
// quote, a backslash, and text that is not ASCII.
const freeText = "a<b>c&d \u2028 \u2029 \"quoted\" back\\slash ünïcødé 日本語"

// freeTextAlbum stores, in shopChat, the customer's album of items 20
// (captioned "ALBUM"), 21 and 22, each with its upload f<id>, aligned, each
// labelled with freeText, with freeText notes on 20 and 22, written
// through gorm (storeMessage).
func freeTextAlbum(t *testing.T, b *Bot) Message {
	t.Helper()
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ALBUM", true)
	row.TelegramMessageID = 20
	row.ImageFileIDs, row.TelegramMessageIDs = []string{"f20", "f21", "f22"}, []int{20, 21, 22}
	row.ImageLabels = []string{freeText + " 20", freeText + " 21", freeText + " 22"}
	row.MediaNotes = []MediaNote{{TelegramMessageID: 20, Note: freeText + " 20"}, {TelegramMessageID: 22, Note: freeText + " 22"}}
	require.NoError(t, b.storeMessage(&row))
	return row
}

// N3: free text in a label or a note, written through gorm, is stored as
// Go's encoder writes it, which is what jsonColumn marshals from the row
// as read; so a strip, an album's trim and the blanking of an album's first
// item as its row is stored each go through on their first compare-and-set:
// one write each, no miss.
func TestJSONColumns_FreeTextComparesOnTheFirstTry(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("as stored", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		row := freeTextAlbum(t, b)

		var stored struct{ Labels, Notes string }
		require.NoError(t, b.db.Raw("SELECT image_labels AS labels, media_notes AS notes FROM messages WHERE id = ?", row.ID).Scan(&stored).Error)

		read := albumRow(t, b, row.ID)
		assert.Equal(t, jsonColumn(read.ImageLabels), stored.Labels, "the bytes a compare holds")
		assert.Equal(t, jsonColumn(read.MediaNotes), stored.Notes)
		for _, escaped := range []string{`\u003c`, `\u003e`, `\u0026`, `\u2028`, `\u2029`, `\"`, `\\`} {
			assert.Contains(t, stored.Notes, escaped, "escaped as Go's encoder escapes it")
		}
		assert.Equal(t, row.MediaNotes, read.MediaNotes, "read back as written")
	})
	t.Run("a strip", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		row := freeTextAlbum(t, b)
		writes := countStatements(t, b, "update", "messages")

		left, err := b.stripUploads(row.ID, map[string]bool{"f22": true})

		require.NoError(t, err)
		assert.Equal(t, 2, left)
		assert.EqualValues(t, 1, writes.Load(), "its first compare-and-set held")
		got := albumRow(t, b, row.ID)
		assert.Equal(t, []string{"f20", "f21"}, got.ImageFileIDs)
		assert.Equal(t, []string{freeText + " 20", freeText + " 21"}, got.ImageLabels)
		assert.Equal(t, []MediaNote{{TelegramMessageID: 20, Note: freeText + " 20"}}, got.MediaNotes)
	})
	t.Run("an album's trim", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		row := freeTextAlbum(t, b)
		read := albumRow(t, b, row.ID)
		writes := countStatements(t, b, "update", "messages")

		_, _, kept, err := b.trimAlbumRow(read, map[int]bool{21: true})

		require.NoError(t, err)
		require.True(t, kept)
		assert.EqualValues(t, 1, writes.Load(), "its first compare-and-set held")
		got := albumRow(t, b, row.ID)
		assert.Equal(t, []string{freeText + " 20", freeText + " 22"}, got.ImageLabels)
		assert.Equal(t, row.MediaNotes, got.MediaNotes)
	})
	t.Run("the blanking of an album's first item", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		_ = captureInfo(t)
		arrival := b.createMessage(shopChat, customer.ID, customer.Username, "user", "CAPTION "+freeText, true)
		arrival.TelegramMessageID, arrival.TelegramMessageIDs, arrival.Aside = 20, []int{20}, true
		arrival.ImageLabels = []string{freeText} // an arrival row holds no images today: here for its labels' compare alone
		arrival.MediaNotes = []MediaNote{{TelegramMessageID: 20, Note: freeText}}
		require.NoError(t, b.storeMessage(&arrival))
		read := albumRow(t, b, arrival.ID)
		writes := countStatements(t, b, "update", "messages")

		b.blankDeletedArrival(read)

		assert.EqualValues(t, 1, writes.Load())
		got := albumRow(t, b, arrival.ID)
		assert.Empty(t, got.Text, "its compare-and-set held: blanked")
		assert.Zero(t, got.TelegramMessageID)
		assert.Nil(t, got.TelegramMessageIDs)
		assert.True(t, isNull(t, b, arrival.ID, "media_notes"))
	})
}

// C0 (c), Task 4 blind r2 #1: a compare-and-set holds media_notes and
// image_labels as read against jsonColumn's marshalling of the row as read,
// so a stored value must re-marshal to its own bytes. The fixtures are the
// exact bytes gorm's serializer writes today (a not-watched note and a
// sheet label, and free text Go's encoder escapes), as this test's store
// pins: decoded and marshalled again, each gives the same bytes. A field
// added without omitempty, or a tag renamed or reordered, fails it.
func TestJSONColumns_AStoredValueReMarshalsToItsBytes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const notesFixture = `[{"id":30,"note":"[Video 0:05, 1.2 MB: not watched — could not be decoded]"},{"id":31,"note":"a\u003cb\u003e\u0026 \u2028 \u2029 \"q\" \\ ü日"}]`
	const labelsFixture = `["Video v1 (0:05, 720×1280, 12 frames every 0.4 s; lookups until 2026-11-25 12:00 UTC)","a\u003cb \u0026 \u2028"]`
	var notes []MediaNote
	require.NoError(t, json.Unmarshal([]byte(notesFixture), &notes))
	var labels []string
	require.NoError(t, json.Unmarshal([]byte(labelsFixture), &labels))

	assert.Equal(t, notesFixture, jsonColumn(notes), "the notes re-marshal to their stored bytes")
	assert.Equal(t, labelsFixture, jsonColumn(labels), "the labels re-marshal to their stored bytes")

	b, _ := historyTestBot(t, nil)
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "", true)
	row.TelegramMessageID, row.TelegramMessageIDs, row.ImageFileIDs = 30, []int{30, 31}, []string{"f30", "f31"}
	row.ImageLabels, row.MediaNotes = labels, notes
	require.NoError(t, b.storeMessage(&row))
	var stored struct{ Labels, Notes string }
	require.NoError(t, b.db.Raw("SELECT image_labels AS labels, media_notes AS notes FROM messages WHERE id = ?", row.ID).Scan(&stored).Error)
	assert.Equal(t, notesFixture, stored.Notes, "gorm writes the notes as the fixture holds them")
	assert.Equal(t, labelsFixture, stored.Labels, "and the labels")
}
