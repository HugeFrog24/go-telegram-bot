package main

// Video Task 4 round 2, N1 (J1 for notes): a media note counts only on an
// item its row stands for, by the video store's rule (standsForItem): one
// of its TelegramMessageIDs when it lists any, else its own non-zero
// TelegramMessageID (noteCounts). Only a note that counts is shown, and only
// one keeps a row a deletion leaves nothing else of; a cut keeps exactly the
// notes that count on what it leaves. A note that does not count is a
// writer's bug: never shown, it keeps nothing, and the next cut of its row
// drops it, logged by the row's id alone where a trim writes the cut (a cut
// that takes the row whole drops it with the row, and memory's cut of a
// copy drops it, unlogged). The deletion lookups stay as they are, by a
// row's own message and its list, so a deletion of such a note's item alone
// never finds its row (the residue, pinned below).

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// requestNow is the request a turn would send from shopChat's memory now.
func requestNow(t *testing.T, b *Bot) string {
	t.Helper()
	mem := b.getOrCreateChatMemory(shopChat)
	b.chatMemoriesMu.RLock()
	msgs := slices.Clone(mem.Messages)
	b.chatMemoriesMu.RUnlock()
	raw, err := json.Marshal(b.buildContextMessages(msgs))
	require.NoError(t, err)
	return string(raw)
}

// strayNoted stores, in shopChat, the customer's album of photos 20
// (captioned "ALBUM") and 21, aligned, labelled "" and L-21, holding a note
// on item 22, which it does not list: a writer's bug (blind P1's shape), as
// Task 6's mixed album would be if it left its video's item out of the list.
func strayNoted(t *testing.T, b *Bot) Message {
	t.Helper()
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ALBUM", true)
	row.TelegramMessageID = 20
	row.ImageFileIDs, row.TelegramMessageIDs, row.ImageLabels = []string{"f20", "f21"}, []int{20, 21}, []string{"", "L-21"}
	row.MediaNotes = []MediaNote{{TelegramMessageID: 22, Note: "N-22-STRAY"}}
	require.NoError(t, b.storeMessage(&row))
	return row
}

// reloadMemory drops shopChat's memory, as an unload would (its debt kept),
// and loads it again.
func reloadMemory(b *Bot) {
	b.chatMemoriesMu.Lock()
	delete(b.chatMemories, shopChat)
	b.chatMemoriesMu.Unlock()
	b.getOrCreateChatMemory(shopChat)
}

// N1, the definition: a note counts on an item its row stands for, by
// standsForItem's rule without the cases in which no message tells
// anything: an item of the row's list when it lists any, its own message
// alone being no exception; the row's own message when it lists none; never
// item 0, and nothing on a row that names no message.
func TestNoteCounts_OnAnItemItsRowStandsFor(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	album := Message{TelegramMessageID: 20, TelegramMessageIDs: []int{20, 22}}
	single := Message{TelegramMessageID: 30}
	for name, c := range map[string]struct {
		row    Message
		item   int
		counts bool
	}{
		"a listed item":                           {album, 22, true},
		"the captioned item, listed":              {album, 20, true},
		"an item the list leaves out":             {album, 21, false},
		"the row's own message, left out":         {Message{TelegramMessageID: 20, TelegramMessageIDs: []int{21}}, 20, false},
		"no item, on a listed row":                {album, 0, false},
		"no list: the row's own message":          {single, 30, true},
		"an empty list: the row's own message":    {Message{TelegramMessageID: 30, TelegramMessageIDs: []int{}}, 30, true},
		"an empty list, no message of its own":    {Message{TelegramMessageIDs: []int{}}, 30, false}, // RM7: an empty list is no list
		"no list: another message":                {single, 31, false},
		"no list: no item":                        {single, 0, false},
		"a row that names no message":             {Message{}, 30, false},
		"a row that names no message, no item":    {Message{}, 0, false},
		"a row with images that names no message": {Message{ImageFileIDs: []string{"f"}}, 30, false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, c.counts, noteCounts(c.row, c.item))
			if c.counts {
				assert.True(t, standsForItem(c.row, c.item), "the video store's rule says the same")
			}
		})
	}
}

// N1, rendering: only a note that counts is shown; one that names an item
// its row does not stand for (a writer's bug), item 0, or any item on a row
// that names no message, is not. Rendering logs nothing of it.
func TestNotesText_ShowsOnlyNotesThatCount(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	logged := captureErrors(t)
	for name, c := range map[string]struct {
		msg  Message
		want []string
	}{
		"a note of a listed item": {Message{IsUser: true, Text: "t", TelegramMessageID: 20, ImageFileIDs: []string{"a"}, TelegramMessageIDs: []int{20},
			MediaNotes: []MediaNote{{TelegramMessageID: 20, Note: "N-20"}}}, []string{"image:a", "N-20", "t"}},
		"a note of an item the list leaves out": {Message{IsUser: true, Text: "t", TelegramMessageID: 20, ImageFileIDs: []string{"a"}, TelegramMessageIDs: []int{20},
			MediaNotes: []MediaNote{{TelegramMessageID: 22, Note: "N-22"}}}, []string{"image:a", "t"}},
		"only the notes that count, in their order": {Message{IsUser: true, TelegramMessageIDs: []int{20, 21},
			MediaNotes: []MediaNote{{TelegramMessageID: 21, Note: "N-21"}, {TelegramMessageID: 22, Note: "N-22"}, {TelegramMessageID: 20, Note: "N-20"}}},
			[]string{"N-21\nN-20"}},
		"a note on the row's own message": {Message{IsUser: true, TelegramMessageID: 30, MediaNotes: []MediaNote{{TelegramMessageID: 30, Note: notWatched}}},
			[]string{notWatched}},
		"a note on another message": {Message{IsUser: true, Text: "t", TelegramMessageID: 30, MediaNotes: []MediaNote{{TelegramMessageID: 31, Note: "N-31"}}},
			[]string{"t"}},
		"a note of item 0": {Message{IsUser: true, Text: "t", TelegramMessageID: 30, MediaNotes: []MediaNote{{TelegramMessageID: 0, Note: "N-0"}}},
			[]string{"t"}},
		"a note on a row that names no message": {Message{IsUser: true, Text: "t", MediaNotes: []MediaNote{{TelegramMessageID: 30, Note: "N-30"}}},
			[]string{"t"}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, c.want, blockTexts(contentBlocksForMessage(c.msg)))
		})
	}
	assert.Empty(t, logged.String(), "never logged at render time")
}

// N1: a row whose notes all fail to count is answered, or not, exactly as
// it would be without them: one with nothing else is no content.
func TestAnswerable_ANoteThatDoesNotCountIsNoContent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stray := []MediaNote{{TelegramMessageID: 31, Note: notWatched}}
	assert.False(t, answerable(Message{IsUser: true, TelegramMessageID: 30, MediaNotes: stray}), "a note on another message")
	assert.False(t, answerable(Message{IsUser: true, MediaNotes: stray}), "a row that names no message")
	assert.False(t, answerable(Message{IsUser: true, TelegramMessageID: 30, MediaNotes: []MediaNote{{Note: notWatched}}}), "a note of item 0")
	assert.True(t, answerable(Message{IsUser: true, TelegramMessageID: 30, Text: "hi", MediaNotes: stray}), "its text, as without it")
	assert.True(t, answerable(Message{IsUser: true, TelegramMessageID: 31, MediaNotes: stray}), "the note on its own message")
}

// N1 (blind P2, scoped SQ4): an album of photos 20 and 22 holding a note on
// item 21, which it does not list (a writer's bug). The deletion of 20 and
// 22 leaves it standing for no item its note names, so it goes whole, for
// good, from the database and from memory: nothing of it is left to answer,
// and a later deletion of 21 has nothing to find.
func TestDeletion_AnAlbumLeftWithANoteOfNoItemItStandsForGoesWhole(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ALBUM", true)
	row.TelegramMessageID = 20
	row.ImageFileIDs, row.TelegramMessageIDs, row.ImageLabels = []string{"f20", "f22"}, []int{20, 22}, []string{"", ""}
	row.MediaNotes = []MediaNote{{TelegramMessageID: 21, Note: "N-21 unwatched"}}
	require.NoError(t, b.storeMessage(&row))
	b.getOrCreateChatMemory(shopChat)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20, 22))
	waitAllIdle(t, b)

	assert.Zero(t, albumRow(t, b, row.ID).ID, "it goes whole, for good")
	_, held := heldCopy(b, row.ID)
	assert.False(t, held, "and out of memory")
	assert.NotContains(t, requestNow(t, b), "N-21")
	mem := b.getOrCreateChatMemory(shopChat)
	b.chatMemoriesMu.RLock()
	assert.False(t, slices.ContainsFunc(mem.Messages, answerable), "nothing is left to answer")
	b.chatMemoriesMu.RUnlock()

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
	waitAllIdle(t, b)

	assert.Zero(t, albumRow(t, b, row.ID).ID)
}

// N1 (blind P2b): the customer's album row, photo 20 with its caption and a
// note on item 21, which it does not list, and their text 30 wait for a
// running turn; the customer deletes 20 and 30, all they sent. Once 20 goes
// the album stands for no item its note names, so it goes whole with the
// text: the turn answers only deleted messages, and stops silently, as it
// did before rows carried notes. No turn reruns, or answers, for a note
// that does not count.
func TestDeletion_NoTurnRerunsForANoteThatDoesNotCount(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newHoldingStubOf(t, [][]string{candleFarmStream()}, 1, 0)
	b, _ := historyTestBot(t, stub.anthropicStub)
	liftFilesPace(b)
	_ = captureInfo(t)
	_ = captureErrors(t)
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "CAP", true)
	row.TelegramMessageID, row.ImageFileIDs, row.TelegramMessageIDs = 20, []string{"f20"}, []int{20}
	row.MediaNotes = []MediaNote{{TelegramMessageID: 21, Note: "N-21-STRAY"}}
	require.NoError(t, b.storeMessage(&row))
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 30, customer, "what is this?"))
	}()
	stub.waitRequests(t, 1)
	require.NotContains(t, string(stub.body(t, 0)), "N-21-STRAY", "the note is not shown")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20, 30))
	stub.open(0)
	<-done
	waitAllIdle(t, b)

	assert.Len(t, stub.requestBetas(), 1, "everything the customer sent is deleted: no rerun")
	got := albumRow(t, b, row.ID)
	assert.True(t, got.ID == 0 || got.DeletedAt.Valid, "the album goes whole")
	_, held := heldCopy(b, row.ID)
	assert.False(t, held)
}

// N1 (blind P1 and P4's shape, a writer's bug): an album of photos 20 and
// 21 holding a note on item 22, which it does not list. The note is never
// shown and keeps nothing, and the next cut of the row drops it: the
// deletion of another of its items, in the database and in memory, logged
// by the row's id alone; with that deletion's trim failing, memory's cut at
// once, a load as the debt leaves the row (owedView), and the debt's
// payment; and the row's own deletion takes it with the row.
func TestNoteThatDoesNotCount_TheNextCutDropsIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("never shown", func(t *testing.T) {
		b, _ := businessVideoBot(t)
		_ = captureInfo(t)
		row := strayNoted(t, b)

		assert.Equal(t, []string{"Image 1:", "image:f20", "L-21", "image:f21", "ALBUM"}, blockTexts(contentBlocksForMessage(row)))
		assert.NotContains(t, requestNow(t, b), "N-22-STRAY")
	})
	t.Run("a deletion of another item", func(t *testing.T) {
		b, _ := businessVideoBot(t)
		_ = captureInfo(t)
		logged := captureErrors(t)
		row := strayNoted(t, b)
		b.getOrCreateChatMemory(shopChat)

		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
		waitAllIdle(t, b)

		got := albumRow(t, b, row.ID)
		assert.Equal(t, "ALBUM", got.Text)
		assert.Equal(t, []string{"f20"}, got.ImageFileIDs)
		assert.Equal(t, []int{20}, got.TelegramMessageIDs)
		assert.True(t, isNull(t, b, row.ID, "media_notes"), "the note that did not count goes with the cut")
		held, ok := heldCopy(b, row.ID)
		require.True(t, ok)
		assert.Nil(t, held.MediaNotes, "memory's copy's too")
		assert.Contains(t, logged.String(), fmt.Sprintf("message row %d: a media note", row.ID), "a writer's bug, logged by its row")
		assert.NotContains(t, logged.String(), "N-22")
	})
	t.Run("the debt's payment", func(t *testing.T) {
		b, _ := businessVideoBot(t)
		_ = captureInfo(t)
		_ = captureErrors(t)
		row := strayNoted(t, b)
		b.getOrCreateChatMemory(shopChat)
		arm := failTrims(t, b.db)

		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21, 22))
		waitAllIdle(t, b)

		require.True(t, owes(b, shopChat), "the trim failed, and is owed")
		held, ok := heldCopy(b, row.ID)
		require.True(t, ok)
		assert.Nil(t, held.MediaNotes, "memory, cut at once")
		reloadMemory(b)
		held, ok = heldCopy(b, row.ID)
		require.True(t, ok)
		assert.Equal(t, []string{"f20"}, held.ImageFileIDs)
		assert.Nil(t, held.MediaNotes, "a load, as the debt leaves the row")

		arm.Store(false)
		b.payDebts()

		assert.False(t, owes(b, shopChat), "paid")
		assert.Equal(t, []int{20}, albumRow(t, b, row.ID).TelegramMessageIDs)
		assert.True(t, isNull(t, b, row.ID, "media_notes"), "the payment's trim drops it")
	})
	t.Run("the row's deletion", func(t *testing.T) {
		b, _ := businessVideoBot(t)
		_ = captureInfo(t)
		_ = captureErrors(t)
		row := strayNoted(t, b)
		b.getOrCreateChatMemory(shopChat)

		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20, 21))
		waitAllIdle(t, b)

		assert.Zero(t, albumRow(t, b, row.ID).ID, "the note keeps nothing: the row goes whole, for good")
		_, held := heldCopy(b, row.ID)
		assert.False(t, held)
	})
}

// N1's residue, pinned as it is (blind P1 and P5's shape, a writer's bug):
// the deletion lookups go by a row's own message and its list
// (rowsOfMessages, buriedOf), never inside its notes, so a deletion of the
// note's item 22 alone, handled after the row is stored or before it, does
// not find the row. The note stays on it in the database until a cut or a
// strip of the row or the row's own deletion. Memory's copy loses it at the
// deletion handled after the row is stored: a deletion that finds no row
// still cuts memory by its Telegram ids (HC2-37), and that cut, as a
// deletion's cut of memory does on every copy memory holds, drops a note
// that does not count (keepNotes). Meanwhile it is never shown and keeps
// nothing. This is what a writer's bug leaves, not a path of today: no
// writer stores a note of an item its row does not stand for.
func TestNoteThatDoesNotCount_ADeletionOfItsItemAloneDoesNotReachIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("after the row is stored", func(t *testing.T) {
		b, _ := businessVideoBot(t)
		_ = captureInfo(t)
		_ = captureErrors(t)
		row := strayNoted(t, b)
		b.getOrCreateChatMemory(shopChat)

		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 22))
		waitAllIdle(t, b)

		got := albumRow(t, b, row.ID)
		assert.Equal(t, row.ImageFileIDs, got.ImageFileIDs)
		assert.Equal(t, row.MediaNotes, got.MediaNotes, "the residue: no deletion lookup finds the row by its note")
		held, ok := heldCopy(b, row.ID)
		require.True(t, ok)
		assert.Nil(t, held.MediaNotes, "memory's copy loses it: the deletion cuts memory by its ids (HC2-37), dropping a note that does not count")
		assert.NotContains(t, requestNow(t, b), "N-22-STRAY", "never shown")
	})
	t.Run("before it (a tombstone)", func(t *testing.T) {
		b, _ := businessVideoBot(t)
		_ = captureInfo(t)
		_ = captureErrors(t)
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 22)) // no row stands for it yet: a tombstone
		waitAllIdle(t, b)
		row := strayNoted(t, b)

		cut, whole := b.discardIfDeleted(row)

		assert.False(t, whole)
		assert.Equal(t, row.MediaNotes, cut.MediaNotes, "the residue: buriedOf goes by the row's own message and its list")
		assert.Equal(t, row.MediaNotes, albumRow(t, b, row.ID).MediaNotes)
	})
}

// N1: a single message's note on its own message (Task 5's video it could
// not watch) counts: it is shown, the message is answerable, and the
// deletion of that message takes its row whole, from the database and from
// memory.
func TestNoteOnItsOwnMessage_GoesWithThatMessage(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "", true)
	row.TelegramMessageID = 30
	row.MediaNotes = []MediaNote{{TelegramMessageID: 30, Note: notWatched}}
	require.NoError(t, b.storeMessage(&row))
	b.getOrCreateChatMemory(shopChat)
	held, ok := heldCopy(b, row.ID)
	require.True(t, ok)
	assert.Equal(t, []string{notWatched}, blockTexts(contentBlocksForMessage(held)), "it renders")
	assert.True(t, answerable(held))

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 30))
	waitAllIdle(t, b)

	assert.Zero(t, albumRow(t, b, row.ID).ID, "the deletion of its message takes it whole")
	_, ok = heldCopy(b, row.ID)
	assert.False(t, ok)
}

// N1 and S8: a running turn restarts for a deletion that takes away a note
// it read (TestDeletion_ATurnThatReadANoteItTakesRestarts), and only then.
// Here the customer deletes a message of theirs that was set aside (its row
// never joined memory): the turn answers nothing deleted, and memory's
// album, cut by the deletion as every copy is, keeps every photo, its
// caption and every note the turn read, so the turn goes on and nothing
// reruns. That holds as well when the cut drops a note that did not count
// (a writer's bug), which the turn never read.
func TestDeletion_ATurnRestartsOnlyForANoteItRead(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, album := range map[string]func(t *testing.T, b *Bot) Message{
		"the album keeps the notes the turn read":  labelledAlbum,
		"the cut drops a note the turn never read": strayNoted,
	} {
		t.Run(name, func(t *testing.T) {
			stub := newHoldingStubOf(t, [][]string{candleFarmStream()}, 1, 0)
			b, _ := historyTestBot(t, stub.anthropicStub)
			_ = captureInfo(t)
			_ = captureErrors(t)
			album(t, b)
			aside := b.createMessage(shopChat, customer.ID, customer.Username, "user", "set aside", true)
			aside.TelegramMessageID, aside.Aside = 40, true
			require.NoError(t, b.storeMessage(&aside))
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(context.Background(), nil, businessText("bc1", 30, customer, "what about those?"))
			}()
			stub.waitRequests(t, 1)

			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 40))
			stub.open(0)
			<-done
			waitAllIdle(t, b)

			assert.Len(t, stub.requestBetas(), 1, "the turn goes on: nothing it read changed")
			deleted := albumRow(t, b, aside.ID)
			assert.True(t, deleted.ID == 0 || deleted.DeletedAt.Valid, "the deletion went through")
		})
	}
}

// N1: a cut that drops a note that did not count before it (a writer's
// bug) reports it, as a strip reports misaligned labels, for the trim that
// writes the cut to log by the row's id alone (logStray; HC2-36): the cut
// itself logs nothing. A cut that drops a note that counted (its item
// deleted) reports nothing; nor does rendering a row whose note does not
// count log anything.
func TestNoteThatDoesNotCount_ItsDropIsLoggedByTheRowAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	logged := captureErrors(t)
	row := Message{Model: gorm.Model{ID: 77}, IsUser: true, Text: "T", TelegramMessageID: 20, ImageFileIDs: []string{"f20", "f21"},
		TelegramMessageIDs: []int{20, 21}, MediaNotes: []MediaNote{{TelegramMessageID: 20, Note: "SECRET-20"}, {TelegramMessageID: 22, Note: "SECRET-22"}}}

	_ = contentBlocksForMessage(row)
	require.Empty(t, logged.String(), "never at render time")

	cut, _, whole, stray := cutRowStray(row, map[int]bool{21: true})

	require.False(t, whole)
	assert.Equal(t, []MediaNote{{TelegramMessageID: 20, Note: "SECRET-20"}}, cut.MediaNotes)
	assert.Equal(t, strayMedia{notes: true}, stray, "reported")
	assert.Empty(t, logged.String(), "not logged by the cut")

	counted := row
	counted.MediaNotes = []MediaNote{{TelegramMessageID: 20, Note: "SECRET-20"}}
	cut, _, whole, stray = cutRowStray(counted, map[int]bool{20: true})

	require.False(t, whole)
	assert.Nil(t, cut.MediaNotes, "the deleted item's note goes")
	assert.Equal(t, strayMedia{}, stray, "a note that counted: no writer's bug")
	assert.Empty(t, logged.String())
}

// stripsOf are the two database strips of a row's uploads: the dead
// upload's (markFilesPendingCleanup, the self-heal's, on the conversation's
// live rows) and the expired upload's (stripUploads, on the row whatever its
// state).
var stripsOf = map[string]func(t *testing.T, b *Bot, row Message, dead ...string){
	"the dead-upload strip": func(t *testing.T, b *Bot, _ Message, dead ...string) {
		_, err := b.markFilesPendingCleanup(context.Background(), shopChat, dead)
		require.NoError(t, err)
	},
	"the uploads' strip": func(t *testing.T, b *Bot, row Message, dead ...string) {
		gone := make(map[string]bool)
		for _, fid := range dead {
			gone[fid] = true
		}
		_, err := b.stripUploads(row.ID, gone)
		require.NoError(t, err)
	},
}

// notedTwo stores, in shopChat, the customer's row of uploads a and b, the
// messages 1 (its own, captioned "T") and 2, labelled "" and SHEET-2, with a
// note on each item (blind P3's shape, a note on 1 added).
func notedTwo(t *testing.T, b *Bot) Message {
	t.Helper()
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "T", true)
	row.TelegramMessageID = 1
	row.ImageFileIDs, row.TelegramMessageIDs, row.ImageLabels = []string{"a", "b"}, []int{1, 2}, []string{"", "SHEET-2"}
	row.MediaNotes = []MediaNote{{TelegramMessageID: 1, Note: "NOTE-1"}, {TelegramMessageID: 2, Note: "NOTE-2"}}
	require.NoError(t, b.storeMessage(&row))
	return row
}

// N1 (blind P3): a strip, a dead upload's or an expired one's, that takes
// item 2's image out of the row takes the item out of its list, and so takes
// its note: what is left no longer stands for item 2. In the database, on
// both strips, and in memory; no writer's bug is logged, as the note
// counted. The deletion of item 2 then has nothing of it to take. A strip
// that empties the list keeps the note on the row's own message 1, which
// the row then stands for.
func TestStrip_TakesTheNoteOfAnItemItUnlists(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, strip := range stripsOf {
		t.Run(name, func(t *testing.T) {
			b, _ := businessVideoBot(t)
			_ = captureInfo(t)
			logged := captureErrors(t)
			row := notedTwo(t, b)

			strip(t, b, row, "b")

			got := albumRow(t, b, row.ID)
			assert.Equal(t, []string{"a"}, got.ImageFileIDs)
			assert.Equal(t, []int{1}, got.TelegramMessageIDs)
			assert.Equal(t, []MediaNote{{TelegramMessageID: 1, Note: "NOTE-1"}}, got.MediaNotes, "item 2's note goes with its listing")
			assert.Empty(t, logged.String(), "a note that counted: no writer's bug")

			b.getOrCreateChatMemory(shopChat)
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2))
			waitAllIdle(t, b)

			assert.NotContains(t, requestNow(t, b), "NOTE-2", "nothing of item 2 is left")

			strip(t, b, row, "a")

			got = albumRow(t, b, row.ID)
			assert.Empty(t, got.ImageFileIDs)
			assert.Nil(t, got.TelegramMessageIDs)
			assert.Equal(t, []MediaNote{{TelegramMessageID: 1, Note: "NOTE-1"}}, got.MediaNotes, "the row stands for its own message 1: its note stays")
		})
	}
	t.Run("memory", func(t *testing.T) {
		b, _ := businessVideoBot(t)
		logged := captureErrors(t)
		row := notedTwo(t, b)
		b.getOrCreateChatMemory(shopChat)

		b.stripDeadFileIDFromMemory(shopChat, "b")

		held, ok := heldCopy(b, row.ID)
		require.True(t, ok)
		assert.Equal(t, []int{1}, held.TelegramMessageIDs)
		assert.Equal(t, []MediaNote{{TelegramMessageID: 1, Note: "NOTE-1"}}, held.MediaNotes, "item 2's note goes with its listing")
		assert.NotContains(t, requestNow(t, b), "NOTE-2")

		b.stripDeadFileIDFromMemory(shopChat, "a")

		held, _ = heldCopy(b, row.ID)
		assert.Empty(t, held.ImageFileIDs)
		assert.Equal(t, []MediaNote{{TelegramMessageID: 1, Note: "NOTE-1"}}, held.MediaNotes, "the copy stands for its own message 1")
		assert.Empty(t, logged.String())
	})
}

// N1 (K1f/K1g's style, scoped SM5): the strips' compare-and-set holds the
// notes as read, as it holds the uploads, their messages and their labels
// (stripRow): a write of the notes alone between a strip's read and its
// write is never written over. The strip reads the row again and keeps the
// notes as they are then, but for the item it takes out of the list.
func TestStrip_NeverUndoesAWriteOfTheNotesAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, strip := range stripsOf {
		t.Run(name, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			row := threeLabelled(t, b)
			fired := beforeRowWrite(t, b, aStrip, func() {
				require.NoError(t, b.db.Session(&gorm.Session{NewDB: true}).
					Exec(`UPDATE messages SET media_notes = '[{"id":1,"note":"M-1"},{"id":2,"note":"M-2"}]' WHERE id = ?`, row.ID).Error)
			})

			strip(t, b, row, "b")

			require.True(t, fired.Load(), "the notes changed between the strip's read and its write")
			got := albumRow(t, b, row.ID)
			assert.Equal(t, []string{"a", "c"}, got.ImageFileIDs)
			assert.Equal(t, []int{1, 3}, got.TelegramMessageIDs)
			assert.Equal(t, []MediaNote{{TelegramMessageID: 1, Note: "M-1"}}, got.MediaNotes, "the notes written meanwhile stay, 2's gone with its listing")
		})
	}
}

// N1: a single message's note on its own message (Task 5's) stays through a
// strip of the row's image, on a row that lists no message and on one that
// lists its own alone: what is left stands for its own message. In the
// database and in memory, and it renders.
func TestStrip_KeepsTheNoteOnTheRowsOwnMessage(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, items := range map[string][]int{"no list": nil, "listing its own message": {30}} {
		t.Run(name, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			logged := captureErrors(t)
			row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "my clip", true)
			row.TelegramMessageID, row.ImageFileIDs, row.TelegramMessageIDs = 30, []string{"f30"}, items
			row.MediaNotes = []MediaNote{{TelegramMessageID: 30, Note: notWatched}}
			require.NoError(t, b.storeMessage(&row))
			b.getOrCreateChatMemory(shopChat)

			b.stripDeadFileIDFromMemory(shopChat, "f30")
			_, err := b.stripUploads(row.ID, map[string]bool{"f30": true})
			require.NoError(t, err)

			got := albumRow(t, b, row.ID)
			assert.Empty(t, got.ImageFileIDs)
			assert.Equal(t, row.MediaNotes, got.MediaNotes, "the row stands for its own message: its note stays")
			held, ok := heldCopy(b, row.ID)
			require.True(t, ok)
			assert.Equal(t, row.MediaNotes, held.MediaNotes, "memory's copy's too")
			assert.Equal(t, []string{notWatched, "my clip"}, blockTexts(contentBlocksForMessage(held)), "and it renders")
			assert.Empty(t, logged.String())
		})
	}
}

// N1 (a writer's bug, blind P1's shape): a strip of the album's photo 21
// drops the note on item 22, which the row does not list, from the
// database, on both strips, and from memory; each strip of the row logs it
// by the row's id alone, memory's strip does not (HC2-36).
func TestNoteThatDoesNotCount_AStripDropsIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, strip := range stripsOf {
		t.Run(name, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			logged := captureErrors(t)
			row := strayNoted(t, b)

			strip(t, b, row, "f21")

			got := albumRow(t, b, row.ID)
			assert.Equal(t, []string{"f20"}, got.ImageFileIDs)
			assert.Equal(t, []int{20}, got.TelegramMessageIDs)
			assert.True(t, isNull(t, b, row.ID, "media_notes"), "the note that did not count goes with the strip")
			assert.Contains(t, logged.String(), fmt.Sprintf("message row %d: a media note", row.ID))
			assert.NotContains(t, logged.String(), "N-22")
		})
	}
	t.Run("memory", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		logged := captureErrors(t)
		row := strayNoted(t, b)
		b.getOrCreateChatMemory(shopChat)

		b.stripDeadFileIDFromMemory(shopChat, "f21")

		held, ok := heldCopy(b, row.ID)
		require.True(t, ok)
		assert.Equal(t, []string{"f20"}, held.ImageFileIDs)
		assert.Nil(t, held.MediaNotes)
		assert.Empty(t, logged.String(), "memory's strip logs nothing: the row's strip does (HC2-36)")
	})
}

// outsideNoted stores, in shopChat, the customer's photo row of upload f20,
// item 20 its only listed message, whose own message 30 its list leaves
// out, holding a note on 30: a note that does not count (a writer's bug,
// blind r2 #2's shape).
func outsideNoted(t *testing.T, b *Bot) Message {
	t.Helper()
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "", true)
	row.TelegramMessageID, row.ImageFileIDs, row.TelegramMessageIDs = 30, []string{"f20"}, []int{20}
	row.MediaNotes = []MediaNote{{TelegramMessageID: 30, Note: "N-30-STRAY"}}
	require.NoError(t, b.storeMessage(&row))
	return row
}

// C0 (a), blind r2 #2 = scoped r2 #2: a note never comes to count. A note on
// a row's own message that its list leaves out does not count; a strip that
// empties the list, or a deletion of every listed photo, leaves the row
// standing for that message, and the note would count on what is left. It
// is kept only if it counted before as well, so it goes, logged by the row's
// id alone: never shown, never what makes the row answerable, never what
// keeps a row a deletion leaves nothing else of. (At a40a5e6 the strip
// showed it and made the row answerable: TestBlindR2_StrayOnOwnMessage
// PromotedByStrip.)
func TestNoteThatDoesNotCount_NeverComesToCount(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, strip := range stripsOf {
		t.Run(name, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			logged := captureErrors(t)
			row := outsideNoted(t, b)

			strip(t, b, row, "f20")

			got := albumRow(t, b, row.ID)
			assert.Empty(t, got.ImageFileIDs)
			assert.Nil(t, got.TelegramMessageIDs)
			assert.True(t, isNull(t, b, row.ID, "media_notes"), "the note that did not count goes, though the row now stands for its message")
			assert.Empty(t, blockTexts(contentBlocksForMessage(got)), "nothing is shown")
			assert.False(t, answerable(got), "and nothing makes it answerable")
			assert.Contains(t, logged.String(), fmt.Sprintf("message row %d: a media note", row.ID))
			assert.NotContains(t, logged.String(), "N-30")
		})
	}
	t.Run("memory", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		logged := captureErrors(t)
		row := outsideNoted(t, b)
		b.getOrCreateChatMemory(shopChat)

		b.stripDeadFileIDFromMemory(shopChat, "f20")

		held, ok := heldCopy(b, row.ID)
		require.True(t, ok)
		assert.Nil(t, held.MediaNotes)
		assert.NotContains(t, requestNow(t, b), "N-30")
		assert.Empty(t, logged.String(), "memory's strip logs nothing: the row's strip does (HC2-36)")
	})
	t.Run("the cut", func(t *testing.T) {
		b, _ := businessVideoBot(t)
		_ = captureInfo(t)
		logged := captureErrors(t)
		row := outsideNoted(t, b)
		b.getOrCreateChatMemory(shopChat)

		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20))
		waitAllIdle(t, b)

		assert.Zero(t, albumRow(t, b, row.ID).ID, "nothing that counted is left: the row goes whole, for good")
		_, held := heldCopy(b, row.ID)
		assert.False(t, held, "and out of memory")
		assert.NotContains(t, logged.String(), "N-30")
	})
}

// C0 (b), scoped r2 #1 (its RE2 shape): the strips' compare-and-set holds
// the row's own message as read too, since whether a note on it counts
// once the list is emptied turns on it (noteCounts). A write of
// telegram_message_id alone between a strip's read and its write is never
// written over with notes judged against the old one: the strip reads the
// row again, and keeps the notes that count on it as written.
func TestStrip_ComparesTheRowsOwnMessage(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name          string
		own, ownAfter int
		items         []int
		notes         []MediaNote
	}{
		// Own 31, list [30], a note on 30, which counts: the row is made to
		// stand for 30 meanwhile. Judged against own 31 the emptied list's
		// row would drop the note; it counts on the row as written.
		{"a note that counts as written stays", 31, 30, []int{30}, []MediaNote{{TelegramMessageID: 30, Note: "N-30"}}},
		// No list, own 30, a note on 30: the row is made to stand for 31
		// meanwhile, and the note no longer counts on it as written.
		{"a note that no longer counts goes", 30, 31, nil, nil},
	} {
		for name, strip := range stripsOf {
			t.Run(c.name+", "+name, func(t *testing.T) {
				b, _ := historyTestBot(t, nil)
				_ = captureErrors(t)
				row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "", true)
				row.TelegramMessageID, row.ImageFileIDs, row.TelegramMessageIDs = c.own, []string{"f30"}, c.items
				row.MediaNotes = []MediaNote{{TelegramMessageID: 30, Note: "N-30"}}
				require.NoError(t, b.storeMessage(&row))
				fired := beforeRowWrite(t, b, aStrip, func() {
					require.NoError(t, b.db.Session(&gorm.Session{NewDB: true}).
						Exec("UPDATE messages SET telegram_message_id = ? WHERE id = ?", c.ownAfter, row.ID).Error)
				})

				strip(t, b, row, "f30")

				require.True(t, fired.Load(), "the row's own message changed between the strip's read and its write")
				got := albumRow(t, b, row.ID)
				assert.Equal(t, c.ownAfter, got.TelegramMessageID, "the write meanwhile stays")
				assert.Empty(t, got.ImageFileIDs)
				assert.Equal(t, c.notes, got.MediaNotes)
				for _, n := range got.MediaNotes {
					assert.True(t, noteCounts(got, n.TelegramMessageID), "every note kept counts on the row as written")
				}
			})
		}
	}
}

// C0 (d), scoped Task 4 r2 RM4: a strip that strips nothing changes
// nothing, a note that does not count included: it is the next strip or cut
// that takes it, not one of another upload. In memory (the self-heal's
// strip of a dead upload that is not on the row) and in the helper itself.
func TestStrip_OfNothingLeavesANoteThatDoesNotCount(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	logged := captureErrors(t)
	row := strayNoted(t, b)
	b.getOrCreateChatMemory(shopChat)

	b.stripDeadFileIDFromMemory(shopChat, "f-not-on-the-row")

	held, ok := heldCopy(b, row.ID)
	require.True(t, ok)
	assert.Equal(t, row.MediaNotes, held.MediaNotes, "nothing stripped: the note stays as it is")
	assert.Empty(t, logged.String(), "and nothing is logged")
	m := row
	stripped, stray := withoutImages(&m, func(string, int) bool { return false })
	assert.False(t, stripped)
	assert.Equal(t, strayMedia{}, stray, "nor reported")
	assert.Equal(t, row.MediaNotes, m.MediaNotes)
}

// C0 (d), scoped Task 4 r2 RM12: a note of item 0 never counts, and nor
// does any note on a row that names no message (noteCounts, not
// standsForItem, whose 0 cases stand): a non-whole cut and a strip drop
// them. An uncaptioned row whose own message is 0 names none once a strip
// empties its list, so the note of the item it listed goes with it, though
// it counted before (no writer's bug, nothing logged).
func TestNoteThatDoesNotCount_ARowLeftNamingNoMessageKeepsNone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	uncaptioned := func(t *testing.T, b *Bot) Message {
		t.Helper()
		row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "", true)
		row.ImageFileIDs, row.TelegramMessageIDs = []string{"f20"}, []int{20}
		row.MediaNotes = []MediaNote{{TelegramMessageID: 20, Note: "N-20"}}
		require.NoError(t, b.storeMessage(&row))
		return row
	}
	for name, strip := range stripsOf {
		t.Run("a strip of an uncaptioned row, "+name, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			logged := captureErrors(t)
			row := uncaptioned(t, b)

			strip(t, b, row, "f20")

			got := albumRow(t, b, row.ID)
			assert.Zero(t, got.TelegramMessageID)
			assert.Nil(t, got.TelegramMessageIDs)
			assert.True(t, isNull(t, b, row.ID, "media_notes"), "the row names no message now: its note goes")
			assert.Empty(t, logged.String())
		})
	}
	t.Run("a strip of an uncaptioned row, memory", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		row := uncaptioned(t, b)
		b.getOrCreateChatMemory(shopChat)

		b.stripDeadFileIDFromMemory(shopChat, "f20")

		held, ok := heldCopy(b, row.ID)
		require.True(t, ok)
		assert.Nil(t, held.MediaNotes)
	})
	zero := Message{IsUser: true, ImageFileIDs: []string{"f20", "f21"}, TelegramMessageIDs: []int{20, 21},
		MediaNotes: []MediaNote{{TelegramMessageID: 0, Note: "N-0"}, {TelegramMessageID: 21, Note: "N-21"}}}
	t.Run("item 0 on a cut", func(t *testing.T) {
		_ = captureErrors(t)
		cut, _, whole := cutRow(zero, map[int]bool{20: true})
		require.False(t, whole)
		assert.Equal(t, []MediaNote{{TelegramMessageID: 21, Note: "N-21"}}, cut.MediaNotes)
	})
	t.Run("item 0 on a strip", func(t *testing.T) {
		_ = captureErrors(t)
		m := zero
		m.MediaNotes = slices.Clone(zero.MediaNotes)
		stripped, stray := withoutImages(&m, func(fid string, _ int) bool { return fid == "f20" })
		require.True(t, stripped)
		assert.Equal(t, strayMedia{notes: true}, stray, "the note of item 0 dropped, a writer's bug, reported")
		assert.Equal(t, []MediaNote{{TelegramMessageID: 21, Note: "N-21"}}, m.MediaNotes)
	})
}
