package main

// L1 (video Task 3 round 5; scoped r4 finding 1, pre-existing): an edit
// never puts back what a deletion took. An edit checks R1's tombstone as it
// arrives, but a Business deletion of the edited message can land after
// that, while the edit is applied. A photo album trimmed of its captioned
// item keeps its row and its own message (cutRow's photo branch), so the
// edit's write, by row or by Telegram message, would give the deleted
// caption back to the row (PA1, SPA3), and to memory too (PA2); a copy cut
// by a deletion owed past its tombstone would take it back (SPA6). The edit
// checks again under the memory lock (buried, owedView), writes only the
// row that still stands for the message, and once written applies the
// deletions handled meanwhile to what it wrote (discardIfDeleted). A
// message found deleted at any of these checks re-arms no window, restarts
// no turn and spends no rate-limit token.

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// editedAlbum stores, in shopChat, the customer's album row as
// its record write (recordAlbum) writes it: items 20 (captioned "ALBUM"), 21 and 22,
// each with its upload f<id>, aligned. It is not aside, so a load of
// memory reads it.
func editedAlbum(t *testing.T, b *Bot) Message {
	t.Helper()
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ALBUM", true)
	row.TelegramMessageID = 20
	row.ImageFileIDs, row.TelegramMessageIDs = []string{"f20", "f21", "f22"}, []int{20, 21, 22}
	require.NoError(t, b.storeMessage(&row))
	return row
}

// textEdited is from's edit of the text of their message id in shopChat.
func textEdited(from *models.User, id int, text string) *models.Update {
	return &models.Update{EditedBusinessMessage: &models.Message{ID: id, Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate},
		From: from, BusinessConnectionID: "bc1", Text: text}}
}

// captionEdited is from's edit of the caption of their message id in
// shopChat.
func captionEdited(from *models.User, id int, caption string) *models.Update {
	u := textEdited(from, id, "")
	u.EditedBusinessMessage.Caption = caption
	return u
}

// atEditWrite counts the writes of an edit's text, text, onto a message
// row (gorm's Update("text", text)), and runs also, unless nil, just
// before the first of them.
func atEditWrite(t *testing.T, b *Bot, text string, also func()) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:at_edit_write", func(db *gorm.DB) {
		set, ok := db.Statement.Dest.(map[string]any)
		if ok && db.Statement.Table == "messages" && set["text"] == text && n.Add(1) == 1 && also != nil {
			also()
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:at_edit_write") })
	return &n
}

// atEditLookup runs also once, just after an edit looks up the row of the
// message it edits in a conversation whose memory is not loaded (editRow,
// without apply), and reports whether it ran.
func atEditLookup(t *testing.T, b *Bot, also func()) *atomic.Bool {
	t.Helper()
	var fired atomic.Bool
	require.NoError(t, b.db.Callback().Query().After("gorm:query").Register("test:at_edit_lookup", func(db *gorm.DB) {
		sql := strings.ToLower(db.Statement.SQL.String())
		if db.Statement.Table == "messages" && strings.Contains(sql, "count(") && strings.Contains(sql, "telegram_message_id = ?") &&
			strings.Contains(sql, "user_id = ?") && fired.CompareAndSwap(false, true) {
			also()
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:at_edit_lookup") })
	return &fired
}

// heldCopy is row id's copy in shopChat's memory, and whether memory holds
// one.
func heldCopy(b *Bot, id uint) (Message, bool) {
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	if mem := b.chatMemories[shopChat]; mem != nil {
		if i := slices.IndexFunc(mem.Messages, func(m Message) bool { return m.ID == id }); i >= 0 {
			return mem.Messages[i], true
		}
	}
	return Message{}, false
}

// tokensLeft is how many messages userID may still send this hour: an
// edit that acts takes one (B6).
func tokensLeft(b *Bot, userID int64) float64 {
	b.userLimitersMu.Lock()
	defer b.userLimitersMu.Unlock()
	limiter, now := b.limiterLocked(userID)
	return limiter.hourlyLimiter.TokensAt(now)
}

// PA1: memory holds the album, and the customer's deletion of its
// captioned item lands as the edit of that caption is written to the row,
// after memory took it. The trim kept the row and its own message, so the
// write lands on it; the edit then applies the deletion to what it wrote:
// the deleted caption leaves the row (D4) and memory, and the album's
// other photos stay.
func TestEditDeleted_ACaptionEditRacingItsDeletionAtTheWrite(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	row := editedAlbum(t, b)
	b.getOrCreateChatMemory(shopChat)
	writes := atEditWrite(t, b, "ALBUM, edited", func() {
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20))
	})

	b.handleUpdate(context.Background(), nil, captionEdited(customer, 20, "ALBUM, edited"))
	waitAllIdle(t, b)

	require.EqualValues(t, 1, writes.Load(), "the deletion landed as the edit was written")
	left := albumRow(t, b, row.ID)
	assert.Empty(t, left.Text, "the deleted caption leaves the row")
	assert.Equal(t, []int{21, 22}, left.TelegramMessageIDs, "its other photos stay")
	assert.Equal(t, []string{"f21", "f22"}, left.ImageFileIDs)
	held, ok := heldCopy(b, row.ID)
	require.True(t, ok, "memory keeps the album's other photos")
	assert.Empty(t, held.Text, "and not the deleted caption")
}

// PA2: memory is not loaded, and the deletion lands as the edit looks up
// the row, before memory is loaded and the edit applied. Memory then loads
// the trimmed row, which still names message 20 as its own; the edit, a
// deleted message's, is refused under the memory lock: neither memory nor
// the row takes the deleted caption, not even for a moment.
func TestEditDeleted_ACaptionEditRacingItsDeletionAtTheLookup(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	logged := captureInfo(t)
	_ = captureErrors(t)
	row := editedAlbum(t, b)
	fired := atEditLookup(t, b, func() {
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20))
	})
	writes := atEditWrite(t, b, "ALBUM, edited", nil)

	b.handleUpdate(context.Background(), nil, captionEdited(customer, 20, "ALBUM, edited"))
	waitAllIdle(t, b)

	require.True(t, fired.Load(), "the deletion landed at the edit's lookup")
	assert.Zero(t, writes.Load(), "a deleted message's edit writes nothing")
	assert.Empty(t, albumRow(t, b, row.ID).Text, "the deleted caption stays off the row")
	held, ok := heldCopy(b, row.ID)
	require.True(t, ok, "memory loaded the album's other photos")
	assert.Empty(t, held.Text, "and not the deleted caption")
	assert.Contains(t, logged.String(), "edit to message 20 in chat")
	assert.Contains(t, logged.String(), "not applied: the message was deleted")
}

// SPA3: memory is loaded but no longer holds the album (the window moved
// past it, or memory was loaded after a restart), so the edit goes to the
// row by its Telegram message alone (editRow). The deletion of the
// captioned item lands just before that write, and the trim kept the row's
// own message, so the write finds the row: the edit then reads again the
// rows it wrote, and applies the deletion to them.
func TestEditDeleted_AnEditOfARowMemoryDoesNotHoldRacingItsDeletion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	row := editedAlbum(t, b)
	b.getOrCreateChatMemory(shopChat)
	b.chatMemoriesMu.Lock()
	mem := b.chatMemories[shopChat]
	mem.Messages = slices.DeleteFunc(mem.Messages, func(m Message) bool { return m.ID == row.ID })
	b.chatMemoriesMu.Unlock()
	writes := atEditWrite(t, b, "ALBUM, edited", func() {
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20))
	})

	b.handleUpdate(context.Background(), nil, captionEdited(customer, 20, "ALBUM, edited"))
	waitAllIdle(t, b)

	require.EqualValues(t, 1, writes.Load(), "the deletion landed as the edit was written")
	left := albumRow(t, b, row.ID)
	assert.Empty(t, left.Text, "the deleted caption leaves the row")
	assert.Equal(t, []int{21, 22}, left.TelegramMessageIDs, "its other photos stay")
	_, held := heldCopy(b, row.ID)
	assert.False(t, held, "memory still does not hold it")
}

// SPA4b (latent until Tasks 5 and 6): an album row of its items' messages
// alone, before its uploads, not aside, so memory loads it. The deletion
// of the captioned item, landing as the edit is written, zeroes the row's
// own message (cutRow's first branch): the edit writes only the row that
// still stands for the message (its own message, from its sender), so it
// writes nothing.
func TestEditDeleted_AnItemsOnlyRowsEditRacingItsDeletion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ALBUM", true)
	row.TelegramMessageID, row.TelegramMessageIDs = 20, []int{20, 21, 22}
	require.NoError(t, b.storeMessage(&row))
	writes := atEditWrite(t, b, "ALBUM, edited", func() {
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20))
	})

	b.handleUpdate(context.Background(), nil, captionEdited(customer, 20, "ALBUM, edited"))
	waitAllIdle(t, b)

	require.EqualValues(t, 1, writes.Load(), "the deletion landed as the edit was written")
	left := albumRow(t, b, row.ID)
	assert.Empty(t, left.Text, "the deleted caption stays off the row")
	assert.Zero(t, left.TelegramMessageID)
	assert.Equal(t, []int{21, 22}, left.TelegramMessageIDs)
	held, ok := heldCopy(b, row.ID)
	require.True(t, ok)
	assert.Empty(t, held.Text, "nor does memory take it")
}

// SPA6: the trim of the album's captioned item fails twice (the deletion's
// pass and its second), so it is owed (M2), and memory's copy is cut. Past
// the tombstone's lifetime, with the trim still owed, an edit of that
// caption arrives: as on a load (owedView), memory's copy does not take it
// back, and the row, which the payment will trim, is not written.
func TestEditDeleted_AnEditOfACaptionWhoseTrimIsOwedPastItsTombstone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	logged := captureInfo(t)
	_ = captureErrors(t)
	row := editedAlbum(t, b)
	b.getOrCreateChatMemory(shopChat)
	failing := failTrims(t, b.db)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20))
	failing.Store(false)
	b.chatMemoriesMu.RLock()
	owed := b.owed[shopChat][owedKey{id: row.ID, op: owedTrim}] != nil
	b.chatMemoriesMu.RUnlock()
	require.True(t, owed, "the trim is owed")
	cut, ok := heldCopy(b, row.ID)
	require.True(t, ok)
	require.Empty(t, cut.Text, "memory's copy is cut")
	b.clock.(*MockClock).Advance(tombstoneTTL + time.Minute)
	require.False(t, b.buried(shopChat, 20), "past its tombstone")
	writes := atEditWrite(t, b, "ALBUM, edited", nil)

	b.handleUpdate(context.Background(), nil, captionEdited(customer, 20, "ALBUM, edited"))
	waitAllIdle(t, b)

	held, ok := heldCopy(b, row.ID)
	require.True(t, ok)
	assert.Empty(t, held.Text, "memory's copy does not take the deleted caption back")
	assert.Zero(t, writes.Load(), "nor does the row")
	assert.Equal(t, "ALBUM", albumRow(t, b, row.ID).Text, "which keeps what the owed trim takes")
	assert.Contains(t, logged.String(), "not applied: the message was deleted")
}

// L1's fourth step: an edit that would act on its message (restart the
// turn reading it, or re-arm the quiet window it waits in), whose deletion
// lands as the edit is written, does neither, and spends none of its
// sender's rate limit (B6): a deleted message's edit acts on nothing.
func TestEditDeleted_AnEditRacingItsDeletionActsOnNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("the turn reading it", func(t *testing.T) {
		b, _ := businessVideoBot(t)
		logged := captureInfo(t)
		_ = captureErrors(t)
		row := editedAlbum(t, b)
		b.getOrCreateChatMemory(shopChat)
		held, ok := heldCopy(b, row.ID)
		require.True(t, ok)
		req := turnRequest{ctx: context.Background(), userID: customer.ID, username: customer.Username}.
			to(replyTarget{chatID: customer.ID, businessConnectionID: "bc1"})
		turn, ctx, ok := b.beginTextTurn(req, held.Seq)
		require.True(t, ok)
		before := tokensLeft(b, customer.ID)
		writes := atEditWrite(t, b, "ALBUM, edited", func() {
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20))
		})

		b.handleUpdate(context.Background(), nil, captionEdited(customer, 20, "ALBUM, edited"))

		require.EqualValues(t, 1, writes.Load(), "the deletion landed as the edit was written")
		assert.NoError(t, ctx.Err(), "the edit restarted nothing")
		assert.NotContains(t, logged.String(), "restarted the running turn")
		assert.InDelta(t, before, tokensLeft(b, customer.ID), 0.5, "and spent no token")
		assert.Nil(t, b.finishTurn(turn), "nothing to rerun")
	})
	t.Run("the quiet window it waits in", func(t *testing.T) {
		b, _ := historyTestBot(t, newAnthropicStub(t, candleFarmStream()))
		b.config.DebounceMs = int(bufferOnly / time.Millisecond)
		logged := captureInfo(t)
		_ = captureErrors(t)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 50, customer, "CUSTOMER: price?"))
		b.handleUpdate(context.Background(), nil, businessText("bc1", 51, customer, "CUSTOMER: and shipping?"))
		require.True(t, b.hasPendingIntake(shopChat))
		b.intakeBuffersMu.Lock()
		timer := b.intakeBuffers[shopChat].timer
		b.intakeBuffersMu.Unlock()
		before := tokensLeft(b, customer.ID)
		writes := atEditWrite(t, b, "CUSTOMER: price, edited", func() {
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 50))
		})

		b.handleUpdate(context.Background(), nil, textEdited(customer, 50, "CUSTOMER: price, edited"))

		require.EqualValues(t, 1, writes.Load(), "the deletion landed as the edit was written")
		assert.NotContains(t, logged.String(), "re-armed the quiet window")
		assert.InDelta(t, before, tokensLeft(b, customer.ID), 0.5, "and spent no token")
		assert.Equal(t, []string{"CUSTOMER: and shipping?"}, memoryIn(b, shopChat))
		b.intakeBuffersMu.Lock()
		defer b.intakeBuffersMu.Unlock()
		require.Contains(t, b.intakeBuffers, shopChat, "the batch still waits for the other message")
		assert.Same(t, timer, b.intakeBuffers[shopChat].timer, "its window was not re-armed")
	})
}

// L1, the business owner's side: the owner edits their own message while
// a deletion of it lands, a deletion whose writes fail, so it is owed (M2)
// and the row stays live until the debt is paid. The owner's edited words
// stay out of the row and memory: an edit written as the deletion landed
// applies the deletion to the row it wrote; one that arrives after the
// deletion is refused. (A deletion whose writes go through takes an
// owner's row whole, as SPA5 showed: its edit then finds no live row.)
func TestEditDeleted_AnOwnersEditRacingTheDeletionOfTheirMessage(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, at := range []string{"at its write", "at its lookup"} {
		t.Run(at, func(t *testing.T) {
			b, _ := businessVideoBot(t)
			_ = captureInfo(t)
			_ = captureErrors(t)
			b.handleUpdate(context.Background(), nil, ownerText(70, "OWNER: we open at 9"))
			require.Equal(t, []string{"OWNER: we open at 9"}, memoryIn(b, shopChat))
			failing := failMessageDeletes(t, b.db, true, true)
			failing.Store(false)
			var deleted atomic.Bool
			deleteIt := func() {
				failing.Store(true) // its delete, and its delete for good
				b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 70))
				failing.Store(false)
				deleted.Store(true)
			}
			var atWrite func()
			if at == "at its write" {
				atWrite = deleteIt
			} else {
				dropMemory(b, shopChat)
				atEditLookup(t, b, deleteIt)
			}
			writes := atEditWrite(t, b, "OWNER: we open at 10", atWrite)

			b.handleUpdate(context.Background(), nil, textEdited(shop, 70, "OWNER: we open at 10"))
			waitAllIdle(t, b)

			require.True(t, deleted.Load(), "the deletion landed")
			if at == "at its write" {
				assert.EqualValues(t, 1, writes.Load(), "the deletion landed as the edit was written")
			}
			assert.False(t, storedAnywhere(t, b, "OWNER: we open at 10"), "the owner's deleted message keeps no edit")
			assert.NotContains(t, memoryIn(b, shopChat), "OWNER: we open at 10")
		})
	}
}
