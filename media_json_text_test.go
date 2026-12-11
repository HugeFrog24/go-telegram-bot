package main

// Video Task 4 round 2, N3 (blind #2): labels and notes are the first free
// text the compare-and-sets carry. They are written only through gorm's
// json serializer, never through SQLite's JSON functions, so the column
// holds what Go's encoder writes, the bytes jsonColumn marshals from the
// row as read: every compare holds on its first try. Since HC2-31 and
// HC2-32 (option B) each compare holds the columns byte for byte, as read
// when the writer read the row with them (readStored), so a value no writer
// here makes (the JSON text null, the empty text, keys in another order, a
// field more) matches as it is on the first try that read it, and is
// written over only where that writer writes the column (a blanking writes
// no image_labels, an album's record no media_notes).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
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

// C0 (c), Task 4 blind r2 #1: a compare-and-set of a row the bot stored, or
// read without its JSON columns (writtenJSON), holds media_notes and
// image_labels against jsonColumn's marshalling of the row, so a stored
// value must re-marshal to its own bytes for that compare to hold on its
// first try (since HC2-31, one that does not is written on the next try,
// its text read). The fixtures are the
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

// oddAlbum stores, in shopChat, the customer's album of items ids (the
// caption "ALBUM" on the first), each with its upload f<id>, its column
// column then set to value by a raw UPDATE, as no writer here sets it.
func oddAlbum(t *testing.T, b *Bot, column string, value any, ids ...int) Message {
	t.Helper()
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ALBUM", true)
	row.TelegramMessageID = ids[0]
	for _, id := range ids {
		row.ImageFileIDs, row.TelegramMessageIDs = append(row.ImageFileIDs, fmt.Sprintf("f%d", id)), append(row.TelegramMessageIDs, id)
	}
	require.NoError(t, b.storeMessage(&row))
	require.NoError(t, b.db.Exec("UPDATE messages SET "+column+" = ? WHERE id = ?", value, row.ID).Error)
	return row
}

// rawColumn is row id's column as stored, its text, or "NULL".
func rawColumn(t *testing.T, b *Bot, id uint, column string) string {
	t.Helper()
	var v struct{ V *string }
	require.NoError(t, b.db.Raw("SELECT "+column+" AS v FROM messages WHERE id = ?", id).Scan(&v).Error)
	if v.V == nil {
		return "NULL"
	}
	return *v.V
}

// HC2-31 and HC2-32 (option B): an album's trim compares the JSON columns as
// read, byte for byte (col IS ?), so a Business deletion of an item of a
// row whose image_labels hold the JSON text null, or whose media_notes
// hold their keys in another order, a field more or the empty text (no
// writer here makes any of them), trims it on its first try. Before,
// json(col) IS json(?) held them against the re-marshalled row and never
// matched (the trim gave up, and was owed), or failed in json() on the
// empty text.
func TestJSONColumns_ATrimComparesTheColumnsAsRead(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, c := range map[string]struct{ column, value string }{
		"image_labels null":             {"image_labels", "null"},
		"media_notes keys reordered":    {"media_notes", `[{"note":"x","id":5}]`},
		"media_notes with a field more": {"media_notes", `[{"id":5,"note":"x","extra":1}]`},
		"media_notes the empty text":    {"media_notes", ""},
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := businessVideoBot(t)
			_ = captureInfo(t)
			logged := captureErrors(t)
			row := oddAlbum(t, b, c.column, c.value, 5, 6, 7)
			writes := countStatements(t, b, "update", "messages")

			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 5))
			waitAllIdle(t, b)

			assert.EqualValues(t, 1, writes.Load(), "the trim's first compare-and-set held")
			assert.False(t, owes(b, shopChat), "nothing owed")
			got := albumRow(t, b, row.ID)
			assert.Equal(t, []int{6, 7}, got.TelegramMessageIDs, "item 5 is out")
			assert.Equal(t, []string{"f6", "f7"}, got.ImageFileIDs)
			assert.Empty(t, got.Text, "with its caption")
			assert.Equal(t, "NULL", rawColumn(t, b, row.ID, "media_notes"), "the deleted item's note goes")
			assert.NotContains(t, logged.String(), errAlbumRowContended.Error())
		})
	}
}

// HC2-31 and HC2-32 (option B): every read a writer makes of the row it
// writes reads the JSON columns as stored, and its compare holds them byte
// for byte, so a row whose image_labels hold the JSON text null matches as
// it is on the first try that read it, and that try writes: a trim's or a
// strip's retry, after another write changed the row before its first try
// (one miss, then the write), and the payment of an owed trim or of a
// deletion whose lookup failed (one write).
func TestJSONColumns_ARetryAndAPaymentReadTheColumnsAsStored(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("a trim's retry", func(t *testing.T) {
		b, _ := businessVideoBot(t)
		_ = captureInfo(t)
		logged := captureErrors(t)
		row := oddAlbum(t, b, "image_labels", "null", 5, 6, 7)
		contendTrims(t, b, row.ID, 1)
		writes := countStatements(t, b, "update", "messages")

		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 6))
		waitAllIdle(t, b)

		assert.EqualValues(t, 2, writes.Load(), "the try that missed, and the write onto the row as read")
		assert.False(t, owes(b, shopChat))
		assert.Equal(t, []int{5, 7}, albumRow(t, b, row.ID).TelegramMessageIDs)
		assert.NotContains(t, logged.String(), errAlbumRowContended.Error())
	})
	for _, misses := range []int32{0, 1} {
		t.Run(fmt.Sprintf("the cleanup's strip, %d misses", misses), func(t *testing.T) {
			b, _ := businessVideoBot(t)
			_ = captureInfo(t)
			row := oddAlbum(t, b, "image_labels", "null", 5, 6, 7)
			contendStrips(t, b, row.ID, misses)
			writes := countStatements(t, b, "update", "messages")

			left, err := b.stripUploads(row.ID, map[string]bool{"f6": true})

			require.NoError(t, err)
			files, _ := meanwhile(int(misses))
			assert.Equal(t, 2+len(files), left)
			assert.EqualValues(t, 1+misses, writes.Load(), "the tries that missed, and the write onto the row as read")
			assert.Equal(t, append([]string{"f5", "f7"}, files...), albumRow(t, b, row.ID).ImageFileIDs)
		})
	}
	t.Run("a trim again, after one that failed", func(t *testing.T) {
		b, _ := businessVideoBot(t)
		_ = captureInfo(t)
		_ = captureErrors(t)
		row := oddAlbum(t, b, "image_labels", "null", 5, 6, 7)
		var failed atomic.Bool
		require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:fail_one_trim", func(db *gorm.DB) {
			if db.Statement.Table == "messages" && slices.Contains(db.Statement.Selects, "TelegramMessageIDs") && failed.CompareAndSwap(false, true) {
				_ = db.AddError(errors.New("disk I/O error"))
			}
		}))
		t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:fail_one_trim") })
		writes := countStatements(t, b, "update", "messages")

		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 6))
		waitAllIdle(t, b)

		require.True(t, failed.Load())
		assert.EqualValues(t, 2, writes.Load(), "the trim that failed, and the one again (reapplyTombstones) onto the row as read")
		assert.Equal(t, []int{5, 7}, albumRow(t, b, row.ID).TelegramMessageIDs)
	})
	for name, lookupFails := range map[string]bool{"an owed trim's payment": false, "the payment of a deletion whose lookup failed": true} {
		t.Run(name, func(t *testing.T) {
			b, album := albumOwedIn(t)
			arm := failTrims(t, b.db)
			if lookupFails {
				arm.Store(false)
				arm = failRowsRead(t, b.db, "json_each")
			}
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 11))
			waitAllIdle(t, b)
			require.True(t, owes(b, shopChat))
			require.NoError(t, b.db.Exec("UPDATE messages SET image_labels = 'null' WHERE id = ?", album.ID).Error)
			arm.Store(false)
			writes := countStatements(t, b, "update", "messages")

			assert.Equal(t, 1, b.payDebts())

			assert.EqualValues(t, 1, writes.Load(), "its first compare-and-set held")
			assert.False(t, owes(b, shopChat))
			assert.Equal(t, []int{10, 12}, albumRow(t, b, album.ID).TelegramMessageIDs)
		})
	}
}

// HC2-31: the blanking of an album's first item, deleted as its row was
// stored, onto a row whose media_notes another write set to the empty text
// meanwhile, alone or with a later item recorded: the compare (media_notes
// IS ?, against the row as stored) misses rather than failing in json() on
// the empty text, the row is read again with its columns as read and the
// deletion applied to it (discardIfDeletedAsRead): the deleted caption and
// message leave the database. With a later item, the trim writes on its
// first try and the later item stays; with none, the row goes whole.
func TestJSONColumns_TheBlankingOfAnArrivalHoldingAnEmptyText(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, items := range map[string]string{"its notes alone": "[20]", "a later item recorded too": "[20,21]"} {
		t.Run(name, func(t *testing.T) {
			b, _ := businessVideoBot(t)
			_ = captureInfo(t)
			logged := captureErrors(t)
			row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "SECRET caption", true)
			row.TelegramMessageID, row.TelegramMessageIDs, row.Aside = 20, []int{20}, true
			require.NoError(t, b.storeMessage(&row))
			require.Equal(t, "[20]", rawColumn(t, b, row.ID, "telegram_message_ids"), "the list as stored")
			require.NoError(t, b.db.Exec("UPDATE messages SET telegram_message_ids = ?, media_notes = '' WHERE id = ?", items, row.ID).Error)
			b.buryMessages(shopChat, []int{20})

			writes := countStatements(t, b, "update", "messages")

			b.blankDeletedArrival(row)

			assert.False(t, storedAnywhere(t, b, "SECRET caption"), "the deleted caption leaves the database")
			assert.NotContains(t, logged.String(), "malformed JSON")
			if items == "[20]" {
				var left int64
				require.NoError(t, b.db.Unscoped().Model(&Message{}).Where("id = ?", row.ID).Count(&left).Error)
				assert.Zero(t, left, "the row stood for the deleted item alone: it goes whole")
				return
			}
			assert.EqualValues(t, 2, writes.Load(), "the blanking that missed, and the trim of the row as read")
			got := albumRow(t, b, row.ID)
			assert.Empty(t, got.Text, "the deleted caption leaves the row")
			assert.Zero(t, got.TelegramMessageID, "and its message")
			assert.Equal(t, []int{21}, got.TelegramMessageIDs, "the later item stays")
		})
	}
}

// HC2-31: a record write onto an arrival row whose media_notes another
// write set to the JSON text null or the empty text meanwhile: its first
// compare misses (rather than failing in json() on the empty text), and
// the row read again matches as read, so it writes on its second try,
// rather than missing trimAttempts times and giving up.
func TestJSONColumns_ARecordWriteOntoOddNotes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, value := range []string{"null", ""} {
		t.Run(fmt.Sprintf("media_notes %q", value), func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			row := storeArrival(t, b, 70)
			require.NoError(t, b.db.Exec("UPDATE messages SET media_notes = ? WHERE id = ?", value, row.ID).Error)
			writes := countStatements(t, b, "update", "messages")

			_, recorded, err := b.recordMedia(row, mediaRecord{images: []string{"f70"}, items: []int{70}})

			require.NoError(t, err)
			require.True(t, recorded)
			assert.EqualValues(t, 2, writes.Load(), "the write that missed, and the write onto the row as read")
			got := albumRow(t, b, row.ID)
			assert.Equal(t, []string{"f70"}, got.ImageFileIDs)
			assert.Equal(t, []int{70}, got.TelegramMessageIDs)
		})
	}
}

// HC2-31, ruling 2: an album's later item is recorded onto its row's list
// when the list holds the JSON text null or the empty text, as onto none:
// json_insert takes either as an empty array, so the item is neither
// hidden (json_insert onto null gives null) nor fails the write (the empty
// text is malformed JSON).
func TestJSONColumns_ALaterItemIsRecordedOntoAnOddList(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, value := range []string{"null", ""} {
		t.Run(fmt.Sprintf("telegram_message_ids %q", value), func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			logged := captureErrors(t)
			row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ALBUM", true)
			row.TelegramMessageID, row.Aside = 20, true
			require.NoError(t, b.storeMessage(&row))
			require.NoError(t, b.db.Exec("UPDATE messages SET telegram_message_ids = ? WHERE id = ?", value, row.ID).Error)

			b.recordAlbumItem(row.ID, shopChat, 21)

			assert.Equal(t, "[21]", rawColumn(t, b, row.ID, "telegram_message_ids"))
			assert.Empty(t, logged.String())
		})
	}
}

// HC2-31, ruling 2: the reads that take a row's lists apart (json_each)
// read a list that is not a JSON array as an empty one, so a row of the
// chat whose list holds the empty text (malformed JSON; no writer here
// makes it) neither fails them nor keeps them from the chat's other rows:
// a deletion's lookup (rowsOfMessages), a clear with its message's id
// (clearReach.rows: a customer's /clear, on their own row, and a whole
// conversation's clear, on a reply's row, through itemsSentSQL), and a
// reconcile page's lookup of the uploads held (heldUploadsQuery).
func TestJSONColumns_TheListReadsStandAnOddRowElsewhere(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("a deletion's lookup", func(t *testing.T) {
		b, _ := businessVideoBot(t)
		_ = captureInfo(t)
		logged := captureErrors(t)
		odd := storeTgIn(t, b, shopChat, 30, "ODD")
		require.NoError(t, b.db.Exec("UPDATE messages SET telegram_message_ids = '' WHERE id = ?", odd.ID).Error)
		storeTgIn(t, b, shopChat, 21, "DELETE-ME")

		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
		waitAllIdle(t, b)

		assert.False(t, storedAnywhere(t, b, "DELETE-ME"), "deleted at once")
		assert.False(t, owes(b, shopChat), "its lookup went through")
		assert.True(t, storedAnywhere(t, b, "ODD"))
		assert.NotContains(t, logged.String(), "malformed JSON")
	})
	t.Run("a customer's /clear past their own row", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		_ = captureInfo(t)
		logged := captureErrors(t)
		older := storeTgIn(t, b, shopChat, 30, "OLDER")
		odd := storeTgIn(t, b, shopChat, 31, "ODD")
		require.NoError(t, b.db.Exec("UPDATE messages SET telegram_message_ids = '' WHERE id = ?", odd.ID).Error)

		b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 99, customer, "/clear"))
		waitAllIdle(t, b)

		assert.True(t, albumRow(t, b, older.ID).DeletedAt.Valid, "the clear went through")
		assert.True(t, albumRow(t, b, odd.ID).DeletedAt.Valid, "the odd row with it: it came before the clear")
		assert.NotContains(t, logged.String(), "malformed JSON")
	})
	t.Run("a whole conversation's clear past a reply's row", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		_ = captureInfo(t)
		older := storeTgIn(t, b, shopChat, 30, "OLDER")
		odd := b.createMessage(shopChat, customer.ID, customer.Username, "assistant", "ODD", false)
		require.NoError(t, b.storeMessage(&odd))
		require.NoError(t, b.db.Exec("UPDATE messages SET telegram_message_ids = '' WHERE id = ?", odd.ID).Error)

		_, _, err := b.clearChat(context.Background(), false, shopChat, clearMark{msgID: 99})

		require.NoError(t, err, "the clear went through")
		assert.True(t, albumRow(t, b, older.ID).DeletedAt.Valid)
		assert.True(t, albumRow(t, b, odd.ID).DeletedAt.Valid, "the odd reply with it: no message of it went out after the clear's")
	})
	t.Run("a reconcile page", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		k := chatKey(7100)
		for _, file := range []string{"f-held", "f-odd"} {
			row := b.createMessage(k, 555, "tester", "user", file, true)
			row.ImageFileIDs = []string{file}
			require.NoError(t, b.storeMessage(&row))
			if file == "f-odd" {
				require.NoError(t, b.db.Exec("UPDATE messages SET image_file_ids = '' WHERE id = ?", row.ID).Error)
			}
		}

		left, err := b.unrecordedUploads([]listedUpload{{id: "f-held", chat: 7100}, {id: "f-free", chat: 7100}})

		require.NoError(t, err)
		require.Len(t, left, 1)
		assert.Equal(t, "f-free", left[0].id, "the upload a row holds is held; the other is not")
	})
}
