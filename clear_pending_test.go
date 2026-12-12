package main

import (
	"context"
	"errors"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// B1-3 (EXT-6): /clear_hard reports the truth. When some of the uploads it
// deletes cannot be deleted from the Files API yet, its confirmation says
// their deletion is pending and will be retried; the cleanup job then
// deletes them.

const pendingOne = " One uploaded file could not be deleted yet: its deletion is pending and will be retried."

// sendPhotoIn has user send a photo with caption in chat, its message msgID,
// and waits until it is answered.
func sendPhotoIn(t *testing.T, b *Bot, chat models.Chat, user *models.User, msgID int, caption string) {
	t.Helper()
	b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: msgID, Chat: chat, From: user,
		Caption: caption, Photo: []models.PhotoSize{{FileID: "p" + strconv.Itoa(msgID), Width: 1, Height: 1}}}})
	waitAllIdle(t, b)
}

// Each form of /clear_hard, with the delete of one of two uploads failing:
// the confirmation says one is pending, the delete is recorded, and the
// cleanup job retries it to success. With every delete through, the
// confirmation says nothing more.
func TestClearHard_APartialFailureIsReportedThenRetried(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	member := &models.User{ID: 8701, Username: "member"}
	for _, c := range []struct {
		name, command, confirmation string
		chat                        models.Chat
		from                        *models.User
	}{
		{"a private chat", "/clear_hard", clearedNotice, models.Chat{ID: member.ID, Type: models.ChatTypePrivate}, member},
		{"one's own messages in a group", "/clear_hard", "Your messages in this chat were cleared.",
			models.Chat{ID: -100870, Type: models.ChatTypeSupergroup}, member},
		{"an admin's form", "/clear_hard " + strconv.FormatInt(member.ID, 10),
			"Chat history for user @member (ID: 8701) has been cleared.", models.Chat{ID: member.ID, Type: models.ChatTypePrivate}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			stub.numberFiles = true
			b, tg := historyTestBot(t, stub)
			liftFilesPace(b)
			_ = captureErrors(t)
			serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
			sendPhotoIn(t, b, c.chat, member, 10, "first photo")
			sendPhotoIn(t, b, c.chat, member, 11, "second photo")
			require.Equal(t, 2, stub.uploadCount())
			stub.failDeletesOf("file_stub_2")

			from := c.from
			if from == nil {
				from = &models.User{ID: b.config.OwnerTelegramID, Username: "owner"}
			}
			commandChat := c.chat
			if c.from == nil {
				commandChat = models.Chat{ID: from.ID, Type: models.ChatTypePrivate}
			}
			sent := len(tg.sent())
			b.handleUpdate(context.Background(), nil, commandUpdateIn(commandChat, 20, from, c.command))
			waitAllIdle(t, b)

			require.Equal(t, []string{c.confirmation + pendingOne}, sentTexts(tg.sent)[sent:], "the confirmation tells the truth")
			due := pendingDeletes(t, b)
			require.Len(t, due, 1)
			assert.Equal(t, "file_stub_2", due[0].FileID)

			stub.failDeletesOf()
			advance(b, cleanupBackoffMin)
			done, _ := b.runFileCleanup(context.Background())
			assert.Equal(t, 1, done, "retried to success")
			assert.Empty(t, pendingDeletes(t, b))
			assert.False(t, storedAnywhere(t, b, "second photo"))
			var left int64
			require.NoError(t, b.db.Unscoped().Model(&Message{}).Where("user_id = ?", member.ID).Count(&left).Error)
			assert.Zero(t, left, "nothing of the member's is left")
		})
	}
	t.Run("every delete through", func(t *testing.T) {
		stub := newAnthropicStub(t, candleFarmStream())
		stub.numberFiles = true
		b, tg := historyTestBot(t, stub)
		serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
		chat := models.Chat{ID: member.ID, Type: models.ChatTypePrivate}
		sendPhotoIn(t, b, chat, member, 10, "a photo")
		sent := len(tg.sent())
		b.handleUpdate(context.Background(), nil, commandUpdateIn(chat, 20, member, "/clear_hard"))
		waitAllIdle(t, b)
		assert.Equal(t, []string{clearedNotice}, sentTexts(tg.sent)[sent:])
		assert.Empty(t, pendingDeletes(t, b))
	})
}

// A soft /clear deletes no upload, and says nothing of any.
func TestClear_ASoftClearSaysNothingOfUploads(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	stub.failDeletes = true
	b, tg := historyTestBot(t, stub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	user := &models.User{ID: 8702, Username: "soft"}
	chat := models.Chat{ID: user.ID, Type: models.ChatTypePrivate}
	sendPhotoIn(t, b, chat, user, 10, "a photo")
	sent := len(tg.sent())
	b.handleUpdate(context.Background(), nil, commandUpdateIn(chat, 20, user, "/clear"))
	waitAllIdle(t, b)
	assert.Equal(t, []string{clearedNotice}, sentTexts(tg.sent)[sent:])
	assert.Empty(t, stub.deletedFiles())
	assert.Empty(t, pendingDeletes(t, b))
}

// commandUpdateIn is a message from user in chat that starts with a bot
// command.
func commandUpdateIn(chat models.Chat, msgID int, user *models.User, text string) *models.Update {
	u := commandUpdate(chat.ID, msgID, user, text)
	u.Message.Chat = chat
	return u
}

// The note counts each upload once, however often a clear's steps met it;
// one whose delete could not even be recorded is only said to be undeleted.
func TestClearHard_TheNoteCountsEachFileOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assert.Empty(t, pendingDeletionNote(undeleted{}))
	assert.Equal(t, pendingOne, pendingDeletionNote(undeleted{pending: []string{"a", "a"}}))
	assert.Equal(t, " 2 uploaded files could not be deleted yet: their deletion is pending and will be retried.",
		pendingDeletionNote(undeleted{pending: []string{"a", "b", "a"}}))
	assert.Equal(t, lostOne, pendingDeletionNote(undeleted{lost: []string{"c", "c"}}))
	assert.Equal(t, pendingOne+" 2 uploaded files could not be deleted.",
		pendingDeletionNote(undeleted{pending: []string{"a"}, lost: []string{"c", "d"}}))
	steps := undeleted{pending: []string{"a"}}.with(undeleted{lost: []string{"c"}}).with(undeleted{lost: []string{"d"}})
	assert.Equal(t, undeleted{pending: []string{"a"}, lost: []string{"c", "d"}}, steps, "a clear's steps add up")
}

const lostOne = " One uploaded file could not be deleted."

// failCleanupRecords makes the next n stores of cleanup records fail, as a
// full disk or a locked database would.
func failCleanupRecords(t *testing.T, b *Bot, n int) {
	t.Helper()
	var failed atomic.Int32
	require.NoError(t, b.db.Callback().Create().Before("gorm:begin_transaction").Register("test:fail_cleanups", func(db *gorm.DB) {
		if db.Statement.Table == "file_cleanups" && failed.Add(1) <= int32(n) {
			_ = db.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Create().Remove("test:fail_cleanups") })
}

// Scoped M4 inverted: a /clear_hard whose upload delete fails records it
// for the cleanup job, trying the store again when it fails; only when no
// try stores it does the confirmation say no more than that the file could
// not be deleted. The row keeps its id, and its delete for good is owed
// (HC2-55: ...AnUnrecordedDeleteIsTriedAgainByTheTick).
func TestClearHard_AnUnrecordedDeleteIsNotPromised(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	member := &models.User{ID: 8705, Username: "member"}
	chat := models.Chat{ID: member.ID, Type: models.ChatTypePrivate}
	for _, c := range []struct {
		name     string
		failures int
		note     string
		recorded bool
	}{
		{"a store that fails once is tried again", 1, pendingOne, true},
		{"a store that keeps failing", recordCleanupAttempts, lostOne, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			b, tg := historyTestBot(t, stub)
			liftFilesPace(b)
			_ = captureErrors(t)
			serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
			sendPhotoIn(t, b, chat, member, 10, "a photo")
			stub.failDeletesOf("file_stub")
			failCleanupRecords(t, b, c.failures)

			sent := len(tg.sent())
			b.handleUpdate(context.Background(), nil, commandUpdateIn(chat, 20, member, "/clear_hard"))
			waitAllIdle(t, b)

			assert.Equal(t, []string{clearedNotice + c.note}, sentTexts(tg.sent)[sent:])
			assert.Equal(t, c.recorded, len(pendingDeletes(t, b)) == 1)
			assert.False(t, storedAnywhere(t, b, "a photo"))
		})
	}
}

// HC2-55: a /clear_hard whose upload delete fails, and whose cleanup record
// cannot be stored either, says so as before (the confirmation is
// unchanged), and owes the row it keeps a delete for good: the next tick,
// the records going through, records the upload for the cleanup job. At
// 742b9e3 nothing was owed, and nothing retried it.
func TestClearHard_AnUnrecordedDeleteIsTriedAgainByTheTick(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	member := &models.User{ID: 8706, Username: "member"}
	chat := models.Chat{ID: member.ID, Type: models.ChatTypePrivate}
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	liftFilesPace(b)
	_ = captureInfo(t)
	_ = captureErrors(t)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	sendPhotoIn(t, b, chat, member, 10, "a photo")
	row := storedRow(t, b, member.ID, "a photo")
	stub.failDeletesOf("file_stub")
	failCleanupRecords(t, b, recordCleanupAttempts)

	sent := len(tg.sent())
	b.handleUpdate(context.Background(), nil, commandUpdateIn(chat, 20, member, "/clear_hard"))
	waitAllIdle(t, b)

	assert.Equal(t, []string{clearedNotice + lostOne}, sentTexts(tg.sent)[sent:], "the confirmation as before")
	assert.Empty(t, pendingDeletes(t, b), "not recorded yet")
	k := chatKey(member.ID)
	assert.True(t, owedRecord(t, b, k, row.ID, owedDelete).hard, "its delete owed for good")
	b.payDebts()
	assert.False(t, owes(b, k), "paid")
	due := pendingDeletes(t, b)
	require.Len(t, due, 1, "recorded for the cleanup job by the tick")
	assert.Equal(t, "file_stub", due[0].FileID)
	assert.Equal(t, row.ID, albumRow(t, b, row.ID).ID, "the row kept for it")
}

// Every step of each /clear_hard form reports its pending deletes: the
// legacy rows it reaches (a whole private chat's, one's own in a group, an
// admin's clear of a private chat) and an admin's clear of a user's
// messages in a group.
func TestClearHard_EveryStepReportsItsPendingDeletes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	member := &models.User{ID: 8703, Username: "member"}
	const group = int64(-100871)
	private := models.Chat{ID: member.ID, Type: models.ChatTypePrivate}
	for _, c := range []struct {
		name, command, confirmation string
		chat                        models.Chat // where the command is sent
		admin                       bool
		legacyChat                  int64 // 0: a photo of the member's in the group, not a legacy row
	}{
		{"a private chat's legacy rows", "/clear_hard", clearedNotice, private, false, member.ID},
		{"one's own legacy rows in a group", "/clear_hard", "Your messages in this chat were cleared.",
			models.Chat{ID: group, Type: models.ChatTypeSupergroup}, false, group},
		{"an admin's clear of a private chat's legacy rows", "/clear_hard 8703",
			"Chat history for user @member (ID: 8703) has been cleared.", models.Chat{}, true, member.ID},
		{"an admin's clear of a member's messages in a group", "/clear_hard 8703 " + strconv.FormatInt(group, 10),
			"Chat history for user @member (ID: 8703) has been cleared.", models.Chat{}, true, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			stub.numberFiles = true
			b, tg := historyTestBot(t, stub)
			liftFilesPace(b)
			_ = captureErrors(t)
			serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
			b.handleUpdate(context.Background(), nil, directText(1, member, "hello")) // the member is a user of the bot
			waitAllIdle(t, b)
			stuck := "file_legacy_stuck"
			if c.legacyChat != 0 {
				legacyRow(t, b, c.legacyChat, member.ID, true, "an old photo", stuck)
			} else {
				sendPhotoIn(t, b, models.Chat{ID: group, Type: models.ChatTypeSupergroup}, member, 10, "a photo in the group")
				stuck = "file_stub_1"
			}
			stub.failDeletesOf(stuck)
			from, chat := member, c.chat
			if c.admin {
				from = &models.User{ID: b.config.OwnerTelegramID, Username: "owner"}
				chat = models.Chat{ID: from.ID, Type: models.ChatTypePrivate}
			}
			sent := len(tg.sent())
			b.handleUpdate(context.Background(), nil, commandUpdateIn(chat, 20, from, c.command))
			waitAllIdle(t, b)

			assert.Equal(t, []string{c.confirmation + pendingOne}, sentTexts(tg.sent)[sent:])
			due := pendingDeletes(t, b)
			require.Len(t, due, 1)
			assert.Equal(t, stuck, due[0].FileID)
		})
	}
}
