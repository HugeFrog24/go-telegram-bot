package main

// Video Task 4: per-image labels (Message.ImageLabels) and media notes
// (Message.MediaNotes) on stored messages. Nothing writes them yet (Task 5
// does); these pin how they render, and that every writer of a row's images
// or items keeps them aligned: the strips, the deletions, the debt,
// blanking and edits.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// sheetLabel is a watched video's sheet label as Task 5 writes it.
const sheetLabel = "Video v1 (0:37, 640×360, 12 frames every 3.1 s; lookups until 2026-11-25 12:00 UTC)"

// notWatched is a note on a video the bot did not watch, as Task 5 writes it.
const notWatched = "[Video 2:13, 48 MB: not watched — over the 20 MB limit]"

// labelledAlbum stores, in shopChat, the customer's album row with labels
// and notes: items 20 (captioned "ALBUM"), 21 and 22, each with its upload
// f<id>, aligned, labelled "", L-21 and L-22, with notes on 20 and 22. It
// is not aside, so a load of memory reads it.
func labelledAlbum(t *testing.T, b *Bot) Message {
	t.Helper()
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ALBUM", true)
	row.TelegramMessageID = 20
	row.ImageFileIDs, row.TelegramMessageIDs = []string{"f20", "f21", "f22"}, []int{20, 21, 22}
	row.ImageLabels = []string{"", "L-21", "L-22"}
	row.MediaNotes = []MediaNote{{TelegramMessageID: 20, Note: "N-20"}, {TelegramMessageID: 22, Note: "N-22"}}
	require.NoError(t, b.storeMessage(&row))
	return row
}

// blockTexts is blocks as one string per block: a text's text, or an
// image's file as "image:<id>".
func blockTexts(blocks []anthropic.BetaContentBlockParamUnion) []string {
	var out []string
	for _, block := range blocks {
		switch {
		case block.OfText != nil:
			out = append(out, block.OfText.Text)
		case block.OfImage != nil:
			out = append(out, "image:"+block.OfImage.Source.OfFile.FileID)
		default:
			out = append(out, "?")
		}
	}
	return out
}

// blocksJSON is blocks as the request sends them.
func blocksJSON(t *testing.T, blocks []anthropic.BetaContentBlockParamUnion) string {
	t.Helper()
	raw, err := json.Marshal(blocks)
	require.NoError(t, err)
	return string(raw)
}

// M2: a user message's image i shows its label, when it has one, before it;
// otherwise "Image i+1:" when there are several, as before. Its notes, all
// of them in one text block in their order, follow the images, and its
// text follows them. Only a user message's images and notes are shown.
func TestContentBlocksForMessage_Labels(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, c := range map[string]struct {
		msg  Message
		want []string
	}{
		"one image with its label": {Message{IsUser: true, Text: "what is this?", ImageFileIDs: []string{"sheet"}, ImageLabels: []string{sheetLabel}},
			[]string{sheetLabel, "image:sheet", "what is this?"}},
		"one image, the default label": {Message{IsUser: true, ImageFileIDs: []string{"photo"}, ImageLabels: []string{""}},
			[]string{"image:photo"}},
		"two images, the second labelled": {Message{IsUser: true, Text: "look", ImageFileIDs: []string{"a", "b"}, ImageLabels: []string{"", "GIF v2 (0:04, 320×240, 6 frames every 0.7 s; lookups until 2026-11-25 12:00 UTC)"}},
			[]string{"Image 1:", "image:a", "GIF v2 (0:04, 320×240, 6 frames every 0.7 s; lookups until 2026-11-25 12:00 UTC)", "image:b", "look"}},
		"a note and no image": {Message{IsUser: true, Text: "look", TelegramMessageID: 30, MediaNotes: []MediaNote{{TelegramMessageID: 30, Note: notWatched}}},
			[]string{notWatched, "look"}},
		"a note alone": {Message{IsUser: true, TelegramMessageID: 30, MediaNotes: []MediaNote{{TelegramMessageID: 30, Note: notWatched}}},
			[]string{notWatched}},
		"notes after the images, in their order": {Message{IsUser: true, Text: "both", ImageFileIDs: []string{"a", "b"},
			TelegramMessageID: 31, TelegramMessageIDs: []int{31, 32},
			MediaNotes: []MediaNote{{TelegramMessageID: 32, Note: "second"}, {TelegramMessageID: 31, Note: "first"}}},
			[]string{"Image 1:", "image:a", "Image 2:", "image:b", "second\nfirst", "both"}},
		"a blank note shows nothing": {Message{IsUser: true, Text: "t", TelegramMessageID: 30, MediaNotes: []MediaNote{{TelegramMessageID: 30, Note: " \n"}}},
			[]string{"t"}},
		"a blank note among others": {Message{IsUser: true, TelegramMessageIDs: []int{30, 31},
			MediaNotes: []MediaNote{{TelegramMessageID: 30, Note: ""}, {TelegramMessageID: 31, Note: "kept"}}},
			[]string{"kept"}},
		"a note of an item the row does not stand for (a writer's bug) shows nothing": {Message{IsUser: true, Text: "t", TelegramMessageID: 30,
			MediaNotes: []MediaNote{{TelegramMessageID: 31, Note: "stray"}}}, []string{"t"}},
		"labels that do not match the images (a writer's bug) show the defaults": {Message{IsUser: true, ImageFileIDs: []string{"a", "b"}, ImageLabels: []string{"stray"}},
			[]string{"Image 1:", "image:a", "Image 2:", "image:b"}},
		"labels longer than the images (a writer's bug) show the defaults": {Message{IsUser: true, ImageFileIDs: []string{"a", "b"},
			ImageLabels: []string{"L-a", "L-b", "L-c"}}, []string{"Image 1:", "image:a", "Image 2:", "image:b"}},
		"a label is trimmed; a blank one is the default": {Message{IsUser: true, ImageFileIDs: []string{"a", "b"}, ImageLabels: []string{" \t", "  L-b \n"}},
			[]string{"Image 1:", "image:a", "L-b", "image:b"}},
		"a blank label on a single image shows none": {Message{IsUser: true, ImageFileIDs: []string{"a"}, ImageLabels: []string{"\n "}},
			[]string{"image:a"}},
		// The note is on the message's own message, so it would count: only
		// the IsUser gate keeps it out.
		"the owner's message shows its text alone": {Message{UserRole: roleBusinessOwner, Text: "owner", TelegramMessageID: 30, ImageFileIDs: []string{"a"},
			TelegramMessageIDs: []int{30}, ImageLabels: []string{"L"}, MediaNotes: []MediaNote{{TelegramMessageID: 30, Note: notWatched}}}, []string{"owner"}},
		"the bot's message shows its text alone": {Message{Text: "reply", TelegramMessageID: 30, ImageFileIDs: []string{"a"}, TelegramMessageIDs: []int{30},
			ImageLabels: []string{"L"}, MediaNotes: []MediaNote{{TelegramMessageID: 30, Note: notWatched}}}, []string{"reply"}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, c.want, blockTexts(contentBlocksForMessage(c.msg)))
		})
	}
}

// M2, byte for byte: a row with no labels, or only default ones, and no
// notes renders exactly the blocks it rendered before (no image, one,
// several; an owner's and a bot's row), with the cache breakpoint where it
// was. The golden of a whole request is TestRequest_TodaysRowsAreByteIdentical.
func TestContentBlocksForMessage_DefaultLabelsAreToday(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, today := range map[string]Message{
		"no image":       {IsUser: true, Text: "hello"},
		"one image":      {IsUser: true, Text: "is this right?", ImageFileIDs: []string{"a"}},
		"several images": {IsUser: true, Text: "compare", ImageFileIDs: []string{"a", "b", "c"}},
		"an owner's row": {UserRole: roleBusinessOwner, Text: "owner", ImageFileIDs: []string{"a"}},
		"a bot's row":    {Text: "reply", ImageFileIDs: []string{"a", "b"}},
	} {
		t.Run(name, func(t *testing.T) {
			want := blocksJSON(t, contentBlocksForMessage(today))
			labelled := today
			labelled.ImageLabels = make([]string, len(today.ImageFileIDs))
			labelled.MediaNotes = []MediaNote{}
			assert.Equal(t, want, blocksJSON(t, contentBlocksForMessage(labelled)), "default labels and no notes render as today")

			b, _ := setupBotForTest(t, 123)
			wantReq, err := json.Marshal(b.buildContextMessages([]Message{today}))
			require.NoError(t, err)
			gotReq, err := json.Marshal(b.buildContextMessages([]Message{labelled}))
			require.NoError(t, err)
			assert.Equal(t, string(wantReq), string(gotReq), "the cache breakpoint where it was")
		})
	}
}

// M2: a user message holding only a note is answerable, as one holding only
// an image is: Task 5 has the model answer a video it could not watch in its
// own words. Nothing in Task 4 stores such a row. Notes go by the images'
// rule: an owner's or another business's message is answerable by neither.
// The note is on the message's own message (30): only a note that counts on
// its row is content (round 2, N1; TestAnswerable_ANoteThatDoesNotCountIsNoContent).
func TestAnswerable_ANoteAloneIsAnswerable(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	note := []MediaNote{{TelegramMessageID: 30, Note: notWatched}}
	assert.False(t, answerable(Message{IsUser: true, TelegramMessageID: 30}), "an empty message, as before")
	assert.True(t, answerable(Message{IsUser: true, TelegramMessageID: 30, MediaNotes: note}), "a note alone")
	assert.False(t, answerable(Message{IsUser: true, TelegramMessageID: 30, MediaNotes: []MediaNote{{TelegramMessageID: 30, Note: "  "}}}), "a blank note is no content")
	assert.False(t, answerable(Message{UserRole: roleBusinessOwner, TelegramMessageID: 30, MediaNotes: note}), "the owner's")
	assert.False(t, answerable(Message{IsUser: true, UserRole: rolePeerBusiness, TelegramMessageID: 30, MediaNotes: note}), "another business's")

	b, _ := setupBotForTest(t, 123)
	sent := b.buildContextMessages([]Message{{IsUser: true, TelegramMessageID: 30, MediaNotes: note}})
	require.Len(t, sent, 1, "a note alone goes to the model")
	assert.Equal(t, []string{notWatched}, blockTexts(sent[0].OfUser.Content))
}

// M1: a row's labels and notes are stored, and a memory's load reads them
// back with the rest of the row.
func TestLoadChatHistory_ReadsLabelsAndNotes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	row := labelledAlbum(t, b)

	mem := b.getOrCreateChatMemory(shopChat)

	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	i := slices.IndexFunc(mem.Messages, func(m Message) bool { return m.ID == row.ID })
	require.GreaterOrEqual(t, i, 0, "the album loads")
	assert.Equal(t, row.ImageLabels, mem.Messages[i].ImageLabels)
	assert.Equal(t, row.MediaNotes, mem.Messages[i].MediaNotes)
	stored := albumRow(t, b, row.ID)
	assert.Equal(t, row.ImageLabels, stored.ImageLabels)
	assert.Equal(t, row.MediaNotes, stored.MediaNotes)
}

// M1: a row stored without labels or notes, as every row is today, holds
// NULL in both columns: no backfill, nothing for a compare to trip on.
func TestStoreMessage_NoLabelsOrNotesIsNull(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "hi", true)
	row.ImageFileIDs = []string{"f"}
	require.NoError(t, b.storeMessage(&row))
	var nulls int64
	require.NoError(t, b.db.Raw("SELECT count(*) FROM messages WHERE id = ? AND image_labels IS NULL AND media_notes IS NULL", row.ID).Scan(&nulls).Error)
	assert.EqualValues(t, 1, nulls)
}

// M5 (Review Focus 1): editing a video's caption replaces only the caption.
// The sheet's label and the not-watched note live outside Text, and an
// edit writes text alone (L1): in memory and on the row, whether memory
// holds the row or not.
func TestHandleEditedMessage_VideoCaptionKeepsLabels(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, held := range []bool{true, false} {
		t.Run(map[bool]string{true: "held in memory", false: "not held"}[held], func(t *testing.T) {
			b, _ := businessVideoBot(t)
			_ = captureInfo(t)
			row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "my clip", true)
			row.TelegramMessageID = 30
			row.ImageFileIDs, row.TelegramMessageIDs, row.ImageLabels = []string{"file_sheet"}, []int{30}, []string{sheetLabel}
			row.MediaNotes = []MediaNote{{TelegramMessageID: 30, Note: notWatched}}
			require.NoError(t, b.storeMessage(&row))
			b.getOrCreateChatMemory(shopChat)
			if !held {
				b.chatMemoriesMu.Lock()
				mem := b.chatMemories[shopChat]
				mem.Messages = slices.DeleteFunc(mem.Messages, func(m Message) bool { return m.ID == row.ID })
				b.chatMemoriesMu.Unlock()
			}

			b.handleUpdate(context.Background(), nil, captionEdited(customer, 30, "my clip, edited"))
			waitAllIdle(t, b)

			got := albumRow(t, b, row.ID)
			assert.Equal(t, "my clip, edited", got.Text, "the caption is replaced")
			assert.Equal(t, row.ImageFileIDs, got.ImageFileIDs)
			assert.Equal(t, row.ImageLabels, got.ImageLabels, "the label stays")
			assert.Equal(t, row.MediaNotes, got.MediaNotes, "the note stays")
			copyOf, inMemory := heldCopy(b, row.ID)
			require.Equal(t, held, inMemory)
			if held {
				assert.Equal(t, "my clip, edited", copyOf.Text)
				assert.Equal(t, row.ImageLabels, copyOf.ImageLabels, "memory's label stays")
				assert.Equal(t, row.MediaNotes, copyOf.MediaNotes, "memory's note stays")
			}
		})
	}
}

// threeLabelled stores, in shopChat, the customer's row of uploads a, b and
// c, the messages 1, 2 and 3, labelled "", L-b and L-c.
func threeLabelled(t *testing.T, b *Bot) Message {
	t.Helper()
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "three", true)
	row.ImageFileIDs, row.TelegramMessageIDs, row.ImageLabels = []string{"a", "b", "c"}, []int{1, 2, 3}, []string{"", "L-b", "L-c"}
	require.NoError(t, b.storeMessage(&row))
	return row
}

// beforeRowWrite runs also once, just before the first write through a
// Message whose Select writes accepts (a strip's or a trim's
// compare-and-set): between that writer's read and its write. It reports
// whether it ran.
func beforeRowWrite(t *testing.T, b *Bot, writes func(selects []string) bool, also func()) *atomic.Bool {
	t.Helper()
	var fired atomic.Bool
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:before_row_write", func(db *gorm.DB) {
		if m, ok := db.Statement.Dest.(*Message); ok && m != nil && writes(db.Statement.Selects) && fired.CompareAndSwap(false, true) {
			also()
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:before_row_write") })
	return &fired
}

// aStrip is a strip's write (stripRow): the uploads, not the text.
func aStrip(selects []string) bool {
	return slices.Contains(selects, "ImageFileIDs") && !slices.Contains(selects, "Text")
}

// aTrim is an album trim's write (trimAlbumRow): the uploads and the text,
// not their expiry (recordMediaRow).
func aTrim(selects []string) bool {
	return slices.Contains(selects, "ImageFileIDs") && slices.Contains(selects, "Text") && !slices.Contains(selects, "UploadsExpireAt")
}

// isNull reports whether row id's column is NULL.
func isNull(t *testing.T, b *Bot, id uint, column string) bool {
	t.Helper()
	var n int64
	require.NoError(t, b.db.Raw("SELECT count(*) FROM messages WHERE id = ? AND "+column+" IS NULL", id).Scan(&n).Error)
	return n == 1
}

// M3 (Review Focus 2): when a sheet's upload dies and the self-heal strips
// it, its label goes with it, and the others stay against their images: in
// the database (markFilesPendingCleanup), in memory
// (stripDeadFileIDFromMemory), and as an expired upload leaves its row
// (stripUploads). The last image's strip leaves no labels: NULL.
func TestStripDeadFileID_KeepsLabelsAligned(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	strips := map[string]func(t *testing.T, b *Bot, row Message, dead ...string){
		"the database": func(t *testing.T, b *Bot, _ Message, dead ...string) {
			_, err := b.markFilesPendingCleanup(context.Background(), shopChat, dead)
			require.NoError(t, err)
		},
		"an expired upload": func(t *testing.T, b *Bot, row Message, dead ...string) {
			gone := make(map[string]bool)
			for _, fid := range dead {
				gone[fid] = true
			}
			_, err := b.stripUploads(row.ID, gone)
			require.NoError(t, err)
		},
	}
	for name, strip := range strips {
		t.Run(name, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			row := threeLabelled(t, b)

			strip(t, b, row, "b")

			got := albumRow(t, b, row.ID)
			assert.Equal(t, []string{"a", "c"}, got.ImageFileIDs)
			assert.Equal(t, []int{1, 3}, got.TelegramMessageIDs)
			assert.Equal(t, []string{"", "L-c"}, got.ImageLabels, "b's label goes with b")

			strip(t, b, row, "a", "c")

			assert.Empty(t, albumRow(t, b, row.ID).ImageFileIDs)
			assert.True(t, isNull(t, b, row.ID, "image_labels"), "no image, no labels")
		})
	}
	t.Run("memory", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		row := threeLabelled(t, b)
		b.getOrCreateChatMemory(shopChat)

		b.stripDeadFileIDFromMemory(shopChat, "b")

		held, ok := heldCopy(b, row.ID)
		require.True(t, ok)
		assert.Equal(t, []string{"a", "c"}, held.ImageFileIDs)
		assert.Equal(t, []int{1, 3}, held.TelegramMessageIDs)
		assert.Equal(t, []string{"", "L-c"}, held.ImageLabels)

		b.stripDeadFileIDFromMemory(shopChat, "a")
		b.stripDeadFileIDFromMemory(shopChat, "c")

		held, _ = heldCopy(b, row.ID)
		assert.Empty(t, held.ImageFileIDs)
		assert.Nil(t, held.ImageLabels)
	})
}

// M3 (K1f/K1g's style): the strips' compare-and-set holds the labels as
// read, as it holds the uploads and their messages: a write meanwhile that
// changes the labels alone is never written over. The strip reads the row
// again and strips the labels as they are then.
func TestStrip_NeverUndoesAWriteOfTheLabelsAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, strip := range map[string]func(b *Bot, row Message) error{
		"the dead-upload strip": func(b *Bot, _ Message) error {
			_, err := b.markFilesPendingCleanup(context.Background(), shopChat, []string{"a"})
			return err
		},
		"the uploads' strip": func(b *Bot, row Message) error {
			_, err := b.stripUploads(row.ID, map[string]bool{"a": true})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			row := threeLabelled(t, b)
			fired := beforeRowWrite(t, b, aStrip, func() {
				require.NoError(t, b.db.Session(&gorm.Session{NewDB: true}).
					Exec(`UPDATE messages SET image_labels = '["M-a","M-b","M-c"]' WHERE id = ?`, row.ID).Error)
			})

			require.NoError(t, strip(b, row))

			require.True(t, fired.Load(), "the labels changed between the strip's read and its write")
			got := albumRow(t, b, row.ID)
			assert.Equal(t, []string{"b", "c"}, got.ImageFileIDs)
			assert.Equal(t, []string{"M-b", "M-c"}, got.ImageLabels, "the labels written meanwhile stay, a's gone")
		})
	}
}

// M3: an album's trim takes the labels of the photos it takes out, and its
// compare-and-set holds the labels as read: a write meanwhile of the labels
// alone is not written over.
func TestTrimAlbumRow_KeepsLabelsAligned(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("aligned", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		row := labelledAlbum(t, b)

		_, _, kept, err := b.trimAlbumRow(row, map[int]bool{21: true})

		require.NoError(t, err)
		require.True(t, kept)
		got := albumRow(t, b, row.ID)
		assert.Equal(t, []string{"f20", "f22"}, got.ImageFileIDs)
		assert.Equal(t, []int{20, 22}, got.TelegramMessageIDs)
		assert.Equal(t, []string{"", "L-22"}, got.ImageLabels, "21's label goes with 21")
	})
	t.Run("the labels written meanwhile", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		row := labelledAlbum(t, b)
		fired := beforeRowWrite(t, b, aTrim, func() {
			require.NoError(t, b.db.Session(&gorm.Session{NewDB: true}).
				Exec(`UPDATE messages SET image_labels = '["M-20","M-21","M-22"]' WHERE id = ?`, row.ID).Error)
		})

		_, _, kept, err := b.trimAlbumRow(row, map[int]bool{21: true})

		require.NoError(t, err)
		require.True(t, kept)
		require.True(t, fired.Load())
		got := albumRow(t, b, row.ID)
		assert.Equal(t, []string{"f20", "f22"}, got.ImageFileIDs)
		assert.Equal(t, []string{"M-20", "M-22"}, got.ImageLabels, "the labels written meanwhile stay, 21's gone")
	})
}

// M3: labels that do not match their images (a writer's bug), fewer or
// more, all go when an image is stripped, and the images are stripped as
// ever. The strip reports them, for the writer of the row to log by the
// row's id alone (logStray; HC2-36), and logs nothing itself.
func TestWithoutImages_LabelsThatDoNotMatchAllGo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	logged := captureErrors(t)
	m := Message{Model: gorm.Model{ID: 77}, IsUser: true, ImageFileIDs: []string{"a", "b"}, TelegramMessageIDs: []int{1, 2},
		ImageLabels: []string{"SECRET-LABEL"}}

	stripped, stray := withoutImages(&m, func(fid string, _ int) bool { return fid == "a" })

	require.True(t, stripped)
	assert.Equal(t, []string{"b"}, m.ImageFileIDs)
	assert.Equal(t, []int{2}, m.TelegramMessageIDs)
	assert.Nil(t, m.ImageLabels)
	assert.Equal(t, strayMedia{labels: true}, stray, "reported")

	longer := Message{Model: gorm.Model{ID: 78}, IsUser: true, ImageFileIDs: []string{"a", "b"}, TelegramMessageIDs: []int{1, 2},
		ImageLabels: []string{"SECRET-A", "SECRET-B", "SECRET-C"}}
	stripped, stray = withoutImages(&longer, func(fid string, _ int) bool { return fid == "a" })
	require.True(t, stripped)
	assert.Equal(t, []string{"b"}, longer.ImageFileIDs)
	assert.Nil(t, longer.ImageLabels, "labels longer than the images do not match them either: they all go")
	assert.Equal(t, strayMedia{labels: true}, stray, "reported")
	assert.Empty(t, logged.String(), "the strip itself logs nothing")

	aligned := Message{ImageFileIDs: []string{"a"}, ImageLabels: []string{"L"}}
	stripped, stray = withoutImages(&aligned, func(string, int) bool { return false })
	assert.False(t, stripped, "nothing dropped, nothing changed")
	assert.Equal(t, strayMedia{}, stray)
	assert.Equal(t, []string{"L"}, aligned.ImageLabels)
}

// M3: an album's uploads are written with their labels (recordAlbum, the
// record write of albums since Task 6); a photo's are none, NULL.
func TestRecordAlbum_WritesTheLabels(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, labels := range map[string][]string{"labelled": {"L-1", ""}, "none": nil} {
		t.Run(name, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "", true)
			row.Aside, row.TelegramMessageIDs = true, []int{1, 2}
			require.NoError(t, b.storeMessage(&row))

			_, recorded, err := b.recordAlbum(row, mediaRecord{images: []string{"f1", "f2"}, items: []int{1, 2}, labels: labels, own: 1, album: true})

			require.NoError(t, err)
			require.True(t, recorded)
			assert.Equal(t, labels, albumRow(t, b, row.ID).ImageLabels)
			assert.Equal(t, labels == nil, isNull(t, b, row.ID, "image_labels"))
		})
	}
}

// M3: a media message joins as its row is now (asStored), its labels and
// notes too, whatever the turn held since its arrival.
func TestAsStored_ReadsTheLabelsAndNotes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	row := labelledAlbum(t, b)
	held := row
	held.ImageLabels, held.MediaNotes = nil, nil

	got, stored := b.asStored(held)

	require.True(t, stored)
	assert.Equal(t, row.ImageLabels, got.ImageLabels)
	assert.Equal(t, row.MediaNotes, got.MediaNotes)
}

// M3: recording an album's later item adds its message alone: the labels
// and notes stay as they are.
func TestRecordAlbumItem_LeavesTheLabelsAndNotes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "", true)
	row.TelegramMessageIDs = []int{20}
	row.MediaNotes = []MediaNote{{TelegramMessageID: 20, Note: "N-20"}}
	require.NoError(t, b.storeMessage(&row))

	b.recordAlbumItem(row.ID, shopChat, 21)

	got := albumRow(t, b, row.ID)
	assert.Equal(t, []int{20, 21}, got.TelegramMessageIDs)
	assert.Equal(t, row.MediaNotes, got.MediaNotes)
	assert.Nil(t, got.ImageLabels)
}

// HC2-36 (scoped Task 4 r1 #4 and r2 #3): a row whose labels do not match
// its images (three images, two labels), or that holds a note on no item it
// stands for, cut by a Business deletion of one of its items or stripped of
// one of its uploads (the cleanup job's strip, the self-heal's): the
// writer's bug is logged once, by the bot that writes the row, with its
// prefix, by the row's id alone; not by memory's cut of its copy, nor again
// by a compare-and-set's try that missed.
func TestStrayMedia_IsLoggedOnceByTheBotThatWritesTheRow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	shapes := map[string]struct {
		set  func(m *Message)
		line string
	}{
		"labels": {func(m *Message) { m.ImageLabels = []string{"SECRET-L20", "SECRET-L21"} },
			"its image labels do not match its images, a writer's bug: they are dropped"},
		"a note": {func(m *Message) { m.MediaNotes = []MediaNote{{TelegramMessageID: 99, Note: "SECRET-N99"}} },
			"a media note names no item the row stands for, a writer's bug: it is dropped"},
	}
	writes := map[string]func(t *testing.T, b *Bot, row uint, misses int32){
		"a Business deletion": func(t *testing.T, b *Bot, row uint, misses int32) {
			contendTrims(t, b, row, misses)
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
			waitAllIdle(t, b)
		},
		"the cleanup's strip": func(t *testing.T, b *Bot, row uint, misses int32) {
			contendStrips(t, b, row, misses)
			_, err := b.stripUploads(row, map[string]bool{"f21": true})
			require.NoError(t, err)
		},
		"the self-heal's strip": func(t *testing.T, b *Bot, row uint, misses int32) {
			contendStrips(t, b, row, misses)
			_, err := b.markFilesPendingCleanup(context.Background(), shopChat, []string{"f21"})
			require.NoError(t, err)
		},
	}
	for shape, s := range shapes {
		for write, do := range writes {
			for _, misses := range []int32{0, 1} {
				t.Run(fmt.Sprintf("%s, %s, %d misses", shape, write, misses), func(t *testing.T) {
					b, _ := businessVideoBot(t)
					_ = captureInfo(t)
					logged := captureErrors(t)
					row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ALBUM", true)
					row.TelegramMessageID, row.ImageFileIDs, row.TelegramMessageIDs = 20, []string{"f20", "f21", "f22"}, []int{20, 21, 22}
					s.set(&row)
					require.NoError(t, b.storeMessage(&row))
					b.getOrCreateChatMemory(shopChat)
					_, ok := b.joinConversation(row)
					require.True(t, ok)

					do(t, b, row.ID, misses)

					assert.Equal(t, []string{fmt.Sprintf("[test_bot] message row %d: %s", row.ID, s.line)},
						strings.Split(strings.TrimSpace(logged.String()), "\n"), "one line, by the row's id alone")
					got := albumRow(t, b, row.ID)
					assert.NotContains(t, got.ImageFileIDs, "f21", "the row is written")
					assert.Nil(t, got.MediaNotes, "without what the writer's bug left")
					assert.Nil(t, got.ImageLabels)
				})
			}
		}
	}
}
