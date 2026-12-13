package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// HC2-59: a message a clear deleted before it could join (placeJoining's
// deletedByClear) was refused, and its row left as it was stored: aside,
// live, with its text or caption, after a /clear_hard too. The join now
// deletes it as the clear did (deleteCleared): soft for a /clear, for good
// with its uploads for a /clear_hard, whichever of deletedByClear's sources
// reached it (deletedHard), and owes that delete when it fails.

// photoAside stores, in conversation k, sender from's photo row aside, as a
// photo's row is at its arrival: Telegram message 20, holding upload file.
func photoAside(t *testing.T, b *Bot, k convKey, from int64, text, file string) Message {
	t.Helper()
	m := b.createMessage(k, from, "sender", "user", text, true)
	m.ImageFileIDs, m.TelegramMessageIDs, m.TelegramMessageID, m.Aside = []string{file}, []int{20}, 20, true
	require.NoError(t, b.storeMessage(&m))
	return m
}

// filesDeleted is how often the Files API stub was asked to delete file.
func filesDeleted(stub *anthropicStub, file string) int {
	n := 0
	for _, path := range stub.deletedFiles() {
		if path == "/v1/files/"+file {
			n++
		}
	}
	return n
}

// clearSource is a clear that sets one of deletedByClear's sources for
// conversation k of sender user, run with hard for a /clear_hard: the
// clear's message, when it has one there, is Telegram message 21.
type clearSource struct {
	name  string
	k     func(user int64) convKey
	clear func(b *Bot, k convKey, user int64, hard bool) error
}

// clearSources are deletedByClear's five sources (deletedEverywhere's two
// maps apart), each set by the clear that sets it alone for the row's
// conversation. chatClears' row is in a topic of the private chat whose
// memory is not loaded as the clear runs (as when it was unloaded while
// the photo uploaded): every loaded topic's memory is replaced with the
// clear's cutoff (clearedThrough), which then decides too.
var clearSources = []clearSource{
	{"clearedThrough: a clear with no message there", chatKey, func(b *Bot, k convKey, _ int64, hard bool) error {
		_, _, err := b.clearChat(context.Background(), hard, k, clearMark{hard: hard})
		return err
	}},
	{"sentClear: a clear of the whole conversation sent there", chatKey, func(b *Bot, k convKey, _ int64, hard bool) error {
		_, _, err := b.clearChat(context.Background(), hard, k, clearMark{msgID: 21, hard: hard})
		return err
	}},
	{"userCutoffs: the sender's own clear sent there", chatKey, func(b *Bot, k convKey, user int64, hard bool) error {
		_, _, err := b.clearUserMessages(context.Background(), hard, userClear{userID: user, conv: &k, mark: clearMark{msgID: 21, hard: hard}})
		return err
	}},
	{"chatCutoffs: an admin's clear of the sender in the chat", chatKey, func(b *Bot, k convKey, user int64, hard bool) error {
		_, _, err := b.clearUserMessages(context.Background(), hard, userClear{userID: user, chatID: k.chatID})
		return err
	}},
	{"allChatsCutoffs: an admin's clear of the sender in every chat", chatKey, func(b *Bot, _ convKey, user int64, hard bool) error {
		_, _, err := b.clearUserMessages(context.Background(), hard, userClear{userID: user})
		return err
	}},
	{"chatClears: an admin's clear of the private chat, the topic unloaded", func(user int64) convKey { return convKey{chatID: user, threadID: 7} },
		func(b *Bot, _ convKey, user int64, hard bool) error {
			_, _, err := b.clearDirectChat(context.Background(), hard, user)
			return err
		}},
}

// HC2-59, one red per source: the clear's own delete fails, so its row
// is left, aside and live, and then it is read to join. It does not join,
// and its row goes as the clear's: soft for a /clear, for good with its
// upload for a /clear_hard, the hardness read from that source. At dce4e22
// it stayed, live, with its text.
func TestClear_ARowAClearLeftGoesAtItsJoinAsTheClearsDid(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const user = int64(555)
	for _, src := range clearSources {
		for _, hard := range []bool{false, true} {
			t.Run(src.name+map[bool]string{false: ", /clear", true: ", /clear_hard"}[hard], func(t *testing.T) {
				stub := newAnthropicStub(t)
				b, _ := historyTestBot(t, stub)
				_ = captureInfo(t)
				_ = captureErrors(t)
				k := src.k(user)
				row := photoAside(t, b, k, user, "PHOTO-SECRET: sent before the clear", "f-cleared")
				arm := failAllDeletes(t, b.db)
				arm.Store(true)
				require.Error(t, src.clear(b, k, user, hard), "the clear's delete failed: its row is left")
				arm.Store(false)
				require.True(t, storedAnywhere(t, b, "PHOTO-SECRET: sent before the clear"))

				_, ok := b.joinConversation(row)

				require.False(t, ok, "it does not join")
				stored, live := rowExists(t, b, row.ID)
				assert.False(t, live, "its row goes")
				assert.Equal(t, !hard, stored, "soft for a /clear, for good for a /clear_hard")
				assert.Equal(t, map[bool]int{false: 0, true: 1}[hard], filesDeleted(stub, "f-cleared"), "its upload goes with it for good")
				assert.NotContains(t, memoryIn(b, k), "PHOTO-SECRET: sent before the clear")
			})
		}
	}
}

// HC2-59: a /clear_hard whose cutoff created the memory (clearedThrough, no
// message there), then a /clear sent there replacing it: the row the
// /clear_hard reached still goes for good, its hardness carried with the
// cutoff (clearedHard), though the newest clear is soft.
func TestClear_AHardCutoffStaysHardUnderALaterSoftClear(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const user = int64(556)
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	k := chatKey(user)
	row := photoAside(t, b, k, user, "PHOTO-SECRET: before both clears", "f-both")
	arm := failAllDeletes(t, b.db)
	arm.Store(true)
	require.Error(t, clearSources[0].clear(b, k, user, true))
	require.Error(t, clearSources[1].clear(b, k, user, false))
	arm.Store(false)

	_, ok := b.joinConversation(row)

	require.False(t, ok)
	stored, _ := rowExists(t, b, row.ID)
	assert.False(t, stored, "for good, as the /clear_hard deleted")
	assert.Equal(t, 1, filesDeleted(stub, "f-both"))
}

// HC2-59, the failure case: the join's own delete of the row fails too. It
// is owed, for good for a /clear_hard's, and the tidy tick pays it once
// the database takes deletes again: soft, or for good, the row kept
// blanked for its upload's cleanup job (payHardPart).
func TestClear_ARefusedJoinsFailedDeleteIsOwed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const user = int64(557)
	for _, hard := range []bool{false, true} {
		t.Run(map[bool]string{false: "/clear", true: "/clear_hard"}[hard], func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t))
			_ = captureInfo(t)
			_ = captureErrors(t)
			k := chatKey(user)
			row := photoAside(t, b, k, user, "PHOTO-SECRET: its delete owed", "f-owed")
			arm := failAllDeletes(t, b.db)
			arm.Store(true)
			require.Error(t, clearSources[1].clear(b, k, user, hard))

			_, ok := b.joinConversation(row)

			require.False(t, ok)
			assert.Equal(t, hard, owedRecord(t, b, k, row.ID, owedDelete).hard, "owed, for good for a /clear_hard's")
			arm.Store(false)
			b.sweepState()
			assert.False(t, owes(b, k), "paid")
			_, live := rowExists(t, b, row.ID)
			assert.False(t, live)
			assert.Equal(t, !hard, storedAnywhere(t, b, "PHOTO-SECRET: its delete owed"), "its text kept only by a soft clear's delete")
		})
	}
}

// HC2-59: the clear's own delete took the row, soft or for good, and the
// join is refused after it: the row is left as that delete left it, not
// deleted twice. A row a /clear soft-deleted stays so (its deletion time
// the clear's), even where a /clear_hard whose own delete failed covers it
// too; one a /clear_hard deleted, its upload with it, is not asked by the
// join to be deleted again.
func TestClear_ARowTheClearsOwnDeleteTookIsNotDeletedAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const user = int64(558)
	for _, how := range []string{"/clear", "/clear_hard", "a /clear, a failed /clear_hard covering it too"} {
		t.Run(how, func(t *testing.T) {
			stub := newAnthropicStub(t)
			b, _ := historyTestBot(t, stub)
			_ = captureInfo(t)
			_ = captureErrors(t)
			k := chatKey(user)
			row := photoAside(t, b, k, user, "PHOTO-SECRET: deleted by the clear", "f-once")
			hard := how == "/clear_hard"
			if how == "a /clear, a failed /clear_hard covering it too" {
				arm := failAllDeletes(t, b.db)
				arm.Store(true)
				require.Error(t, clearSources[0].clear(b, k, user, true))
				arm.Store(false)
			}
			require.NoError(t, clearSources[1].clear(b, k, user, hard))
			before := albumRowUnscoped(t, b, row.ID)

			_, ok := b.joinConversation(row)

			require.False(t, ok)
			stored, live := rowExists(t, b, row.ID)
			assert.False(t, live)
			assert.Equal(t, !hard, stored)
			assert.Equal(t, map[bool]int{false: 0, true: 1}[hard], filesDeleted(stub, "f-once"), "its upload deleted once, by the clear, if at all")
			if !hard {
				assert.Equal(t, before.DeletedAt, albumRowUnscoped(t, b, row.ID).DeletedAt, "deleted once, by the clear")
			}
		})
	}
}

// albumRowUnscoped is row id as the database holds it, deleted or not; the
// zero row when it is gone for good.
func albumRowUnscoped(t *testing.T, b *Bot, id uint) Message {
	t.Helper()
	var rows []Message
	require.NoError(t, b.db.Unscoped().Where("id = ?", id).Find(&rows).Error)
	if len(rows) == 0 {
		return Message{}
	}
	return rows[0]
}

// HC2-59's pin: a row no clear covers joins, as before: live, out of aside.
func TestClear_ARowNoClearCoversJoins(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const user = int64(559)
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	k := chatKey(user)
	b.getOrCreateChatMemory(k)
	row := photoAside(t, b, k, user, "PHOTO: no clear covers it", "f-kept")

	_, ok := b.joinConversation(row)

	require.True(t, ok)
	stored, live := rowExists(t, b, row.ID)
	assert.True(t, stored && live)
	assert.False(t, albumRowUnscoped(t, b, row.ID).Aside, "out of aside")
	assert.Zero(t, filesDeleted(stub, "f-kept"))
}

// HC2-59's red, the digest's: the customer's album straddles a clear, items
// 20 (its caption) and 22, the clear sent as 21: the customer's own /clear
// or /clear_hard (userCutoffs), or a clear of the whole conversation sent
// there (sentClear, clearChat, which no one can send in a Business chat
// yet). The clear is handled once the album's uploads are recorded, as
// its row is read to join, and leaves it, item 22 being sent after it
// (albumsSentAfter). Item 22 is then deleted, before the row is read: the
// clear now reaches the row, and the join is refused. The row goes as the
// clear's did: soft for a /clear, for good for a /clear_hard, its caption
// with it. At dce4e22 it stayed, live and aside, with its caption.
func TestClear_AnAlbumLeftForAnItemDeletedLaterGoesAtItsJoin(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, by := range []string{"the customer's own clear", "a clear of the whole conversation"} {
		for _, hard := range []bool{false, true} {
			t.Run(by+map[bool]string{false: ", /clear", true: ", /clear_hard"}[hard], func(t *testing.T) {
				stub := newAnthropicStub(t, candleFarmStream())
				b, tg := historyTestBot(t, stub)
				_ = captureInfo(t)
				_ = captureErrors(t)
				b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
				serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
				joining, join := holdMediaJoin(t, b)
				b.getOrCreateChatMemory(shopChat)
				const caption = "ALBUM-CAPTION: photo 20, sent before the clear"
				b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 20, customer, "alb", caption))
				b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 22, customer, "alb", ""))
				b.albumBuffersMu.Lock()
				row := b.albumBuffers[albumKey{conv: shopChat, mediaGroupID: "alb"}].row.ID
				b.albumBuffersMu.Unlock()
				await(t, joining, "the album's join") // its uploads recorded; its row read to join

				if by == "a clear of the whole conversation" {
					_, _, err := b.clearChat(context.Background(), hard, shopChat, clearMark{msgID: 21, hard: hard})
					require.NoError(t, err)
				} else {
					b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 21, customer, map[bool]string{false: "/clear", true: "/clear_hard"}[hard]))
					require.Equal(t, 1, noticesSent(tg.sent(), ownClearedNotice), "the clear ran")
				}
				stored, live := rowExists(t, b, row)
				require.True(t, stored && live, "the clear leaves the album: item 22 was sent after it")
				b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 22))
				close(join)
				require.Eventually(t, func() bool { return inFlight(b) == 0 }, 10*time.Second, 5*time.Millisecond)
				waitAllIdle(t, b)

				stored, live = rowExists(t, b, row)
				assert.False(t, live, "the album's row goes at its join")
				assert.Equal(t, !hard, stored, "soft for a /clear, for good for a /clear_hard")
				assert.Equal(t, !hard, storedAnywhere(t, b, caption), "its caption kept only by a soft clear, deleted")
				assert.Empty(t, stub.requestBetas(), "the album, its items before the clear or deleted, is not answered")
				assert.NotContains(t, memoryIn(b, shopChat), caption)
				unloadShop(b)
				assert.NotContains(t, memoryIn(b, shopChat), caption, "no reload brings it back")
			})
		}
	}
}

// holdMediaJoin holds the first media row's read as it joins (asStored),
// telling joining, until join is closed.
func holdMediaJoin(t *testing.T, b *Bot) (joining, join chan struct{}) {
	t.Helper()
	joining, join = make(chan struct{}), make(chan struct{})
	var once sync.Once
	read := []string{"id", "text", "image_file_ids", "image_labels", "telegram_message_ids", "telegram_message_id", "media_notes"} // asStored
	name := "hc259:hold_join"
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register(name, func(db *gorm.DB) {
		if _, ok := db.Statement.Dest.(*Message); ok && slices.Equal(db.Statement.Selects, read) {
			once.Do(func() { close(joining); <-join })
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove(name) })
	return joining, join
}

// R2-3 (the scoped F2 reviewer's sc_hardfor_no_carry): the bot-wide held
// cutoffs carry a /clear_hard's hardness under a later /clear from the same
// source, as the memory's own cutoff does (clearedHard,
// TestClear_AHardCutoffStaysHardUnderALaterSoftClear): an admin's clear of
// the sender in the chat (chatCutoffs), in every chat (allChatsCutoffs), or
// of the whole private chat, the topic unloaded (chatClears). The
// /clear_hard's delete fails, then the /clear's: the row both reached goes
// at its join for good, its upload with it, as the /clear_hard deleted.
func TestClear_AHeldHardCutoffStaysHardUnderALaterSoftClear(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const user = int64(559)
	for _, src := range clearSources {
		if held, _, _ := strings.Cut(src.name, ":"); held != "chatCutoffs" && held != "allChatsCutoffs" && held != "chatClears" {
			continue
		}
		t.Run(src.name, func(t *testing.T) {
			stub := newAnthropicStub(t)
			b, _ := historyTestBot(t, stub)
			_ = captureInfo(t)
			_ = captureErrors(t)
			k := src.k(user)
			row := photoAside(t, b, k, user, "PHOTO-SECRET: before both held clears", "f-held")
			arm := failAllDeletes(t, b.db)
			arm.Store(true)
			require.Error(t, src.clear(b, k, user, true))
			require.Error(t, src.clear(b, k, user, false))
			arm.Store(false)

			_, ok := b.joinConversation(row)

			require.False(t, ok)
			stored, live := rowExists(t, b, row.ID)
			assert.False(t, live)
			assert.False(t, stored, "for good, as the /clear_hard deleted")
			assert.Equal(t, 1, filesDeleted(stub, "f-held"), "its upload with it")
		})
	}
}

// failReReadAfterSoftDelete fails the first Unscoped read of message rows
// after a soft delete of row id took it: deleteAsCleared's re-read of the
// row, to delete it for good by the row as the database then holds it.
func failReReadAfterSoftDelete(t *testing.T, b *Bot, id uint) {
	t.Helper()
	var armed atomic.Bool
	deleted, read := "test:arm_reread_failure", "test:fail_reread"
	require.NoError(t, b.db.Callback().Delete().After("gorm:delete").Register(deleted, func(db *gorm.DB) {
		if db.Error == nil && !db.Statement.Unscoped && db.Statement.Table == "messages" && db.RowsAffected == 1 &&
			slices.ContainsFunc(db.Statement.Vars, func(v any) bool { return fmt.Sprint(v) == fmt.Sprint(id) }) {
			armed.Store(true)
		}
	}))
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register(read, func(db *gorm.DB) {
		if _, ok := db.Statement.Dest.(*[]Message); ok && db.Statement.Unscoped && armed.CompareAndSwap(true, false) {
			_ = db.AddError(errors.New("test: the row's re-read fails"))
		}
	}))
	t.Cleanup(func() {
		_ = b.db.Callback().Delete().Remove(deleted)
		_ = b.db.Callback().Query().Remove(read)
	})
}

// R2-3 (the scoped F2 reviewer's sc_reread_owe_soft): a join a /clear_hard
// refused (its delete failed, so the row was left), whose own soft delete
// takes the row, and whose re-read of it, to delete it for good, fails:
// that delete is owed for good, and the tidy tick pays it so: it hands the
// row's upload to the cleanup job (payHardPart), which deletes the upload
// and then the row.
func TestClear_ARefusedJoinsFailedReReadOwesItsRowForGood(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const user = int64(560)
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	k := chatKey(user)
	row := photoAside(t, b, k, user, "PHOTO-SECRET: its re-read fails", "f-reread")
	arm := failAllDeletes(t, b.db)
	arm.Store(true)
	require.Error(t, clearSources[1].clear(b, k, user, true), "the /clear_hard's delete failed: its row is left")
	arm.Store(false)
	failReReadAfterSoftDelete(t, b, row.ID)

	_, ok := b.joinConversation(row)

	require.False(t, ok)
	_, live := rowExists(t, b, row.ID)
	assert.False(t, live, "the join's soft delete took it")
	assert.True(t, owedRecord(t, b, k, row.ID, owedDelete).hard, "its delete for good owed")
	b.sweepState()
	assert.False(t, owes(b, k), "paid")
	done, _ := b.runFileCleanup(context.Background())
	assert.Equal(t, 1, done, "its upload handed to the cleanup job")
	stored, _ := rowExists(t, b, row.ID)
	assert.False(t, stored, "for good")
	assert.Equal(t, 1, filesDeleted(stub, "f-reread"), "its upload with it")
	assert.False(t, storedAnywhere(t, b, "PHOTO-SECRET: its re-read fails"))
}
