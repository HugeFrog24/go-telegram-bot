package main

import (
	"context"
	"strconv"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// T1 (blind r3 F1): a /clear or /clear_hard always runs, whatever order it
// is handled in. One sent before a later /clear but handled after it is that
// clear's sibling (siblingCleared): its row goes as that clear deleted the
// rest, and the command still runs, so a /clear_hard deletes for good what
// the soft /clear only soft-deleted, the Files API uploads included.

// storePhotoFrom puts a photo message of from's, with the upload fileID, into
// conversation k's database and memory, as a photo that joined does.
func storePhotoFrom(t *testing.T, b *Bot, k convKey, from *models.User, msgID int, fileID string) Message {
	t.Helper()
	b.getOrCreateChatMemory(k)
	photo := b.createMessage(k, from.ID, from.Username, "user", "PHOTO of "+from.Username, true)
	photo.ImageFileIDs, photo.TelegramMessageID, photo.TelegramMessageIDs = []string{fileID}, msgID, []int{msgID}
	require.NoError(t, b.storeMessage(&photo))
	joined, ok := b.joinConversation(photo)
	require.True(t, ok)
	return joined
}

// noticesSent counts the sends whose text is notice.
func noticesSent(sent []bot.SendMessageParams, notice string) int {
	n := 0
	for _, s := range sent {
		if s.Text == notice {
			n++
		}
	}
	return n
}

// Blind r3 F1 inverted (TestProbeB3_ClearHardSentBeforeAClearNeverRuns): a
// user's /clear_hard (99) and /clear (100), handled in the other order: the
// /clear_hard still runs, and deletes the photo's row and its upload for good.
func TestClear_AClearHardHandledAfterALaterClearStillRuns(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	user := &models.User{ID: 8301, Username: "hardclearer"}
	k := chatKey(user.ID)
	b.handleUpdate(context.Background(), nil, directText(10, user, "hello"))
	waitAllIdle(t, b)
	photo := storePhotoFrom(t, b, k, user, 11, "file_passport")

	b.handleUpdate(context.Background(), nil, privateCommand(user, 100, "/clear"))
	b.handleUpdate(context.Background(), nil, privateCommand(user, 99, "/clear_hard"))
	waitAllIdle(t, b)

	stored, _ := rowExists(t, b, photo.ID)
	assert.False(t, stored, "the photo's row is gone for good")
	assert.Contains(t, stub.deletedFiles(), "/v1/files/file_passport", "and its upload")
	assert.Equal(t, 2, noticesSent(tg.sent(), clearedNotice), "both clears ran")
	assert.False(t, storedAnywhere(t, b, "hello"), "the soft-cleared text is gone for good too")
}

// T1: a member's own /clear_hard (99) handled after an admin's whole /clear
// (100) of the group: the member's photo goes for good with its upload.
func TestClear_AMembersClearHardHandledAfterAnAdminsWholeClearStillRuns(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	admin := createUserWithRole(t, b, 301, "groupadmin", "admin")
	createUserWithRole(t, b, mallory.ID, mallory.Username, "user")
	photo := storePhotoFrom(t, b, chatKey(groupChatID), mallory, 11, "file_mallory")

	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 100, admin, "/clear"))
	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 99, mallory, "/clear_hard"))
	waitAllIdle(t, b)

	stored, _ := rowExists(t, b, photo.ID)
	assert.False(t, stored, "the member's photo is gone for good")
	assert.Contains(t, stub.deletedFiles(), "/v1/files/file_mallory")
	assert.Equal(t, 1, noticesSent(tg.sent(), ownClearedNotice), "the member's clear ran")

	// A message of hers sent before both and handled last goes as her
	// /clear_hard deleted the rest: for good, though the admin's /clear,
	// which covers it too, only soft-deleted.
	b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 98, mallory, "MALLORY: before her clear_hard"))
	waitAllIdle(t, b)
	assert.False(t, storedAnywhere(t, b, "MALLORY: before her clear_hard"))
}

// T1: an admin's /clear_hard <user_id> (99), sent just before another
// admin's whole /clear (100) of the group and handled after it: the user's
// photo goes for good with its upload.
func TestClear_AnAdminsClearHardOfAUserHandledAfterAnotherAdminsClearStillRuns(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	first := createUserWithRole(t, b, 301, "firstadmin", "admin")
	second := createUserWithRole(t, b, 302, "secondadmin", "admin")
	createUserWithRole(t, b, mallory.ID, mallory.Username, "user")
	photo := storePhotoFrom(t, b, chatKey(groupChatID), mallory, 11, "file_mallory")

	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 100, second, "/clear"))
	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 99, first, "/clear_hard "+strconv.FormatInt(mallory.ID, 10)))
	waitAllIdle(t, b)

	stored, _ := rowExists(t, b, photo.ID)
	assert.False(t, stored, "the user's photo is gone for good")
	assert.Contains(t, stub.deletedFiles(), "/v1/files/file_mallory")
}

// T1 and S12: a clear handled late keeps the newer clear's mark. With
// /clear_hard (98) handled after /clear (100), a message sent between them
// (99) and handled last is still cleared, as the /clear deleted the rest
// (soft); one sent before both (97) goes for good, as the /clear_hard
// deleted the rest.
func TestClear_ALateClearKeepsTheNewerClearsMark(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	user := &models.User{ID: 8303, Username: "twoclears"}

	b.handleUpdate(context.Background(), nil, privateCommand(user, 100, "/clear"))
	b.handleUpdate(context.Background(), nil, privateCommand(user, 98, "/clear_hard"))
	b.handleUpdate(context.Background(), nil, directText(99, user, "BETWEEN: sent before the /clear"))
	b.handleUpdate(context.Background(), nil, directText(97, user, "BEFORE BOTH: sent before the /clear_hard"))
	waitAllIdle(t, b)

	assert.Empty(t, stub.requestBetas(), "nothing is answered")
	assert.Empty(t, memoryIn(b, chatKey(user.ID)))
	var between Message
	require.NoError(t, b.db.Unscoped().Where("text = ?", "BETWEEN: sent before the /clear").Take(&between).Error)
	assert.True(t, between.DeletedAt.Valid, "soft-deleted, as the /clear deleted the rest")
	assert.False(t, storedAnywhere(t, b, "BEFORE BOTH: sent before the /clear_hard"), "deleted for good, as the /clear_hard deleted the rest")
}

// T1 and S12 in a shared chat: a member's own /clear_hard (98) handled after
// her own /clear (100) keeps the /clear's mark for her messages: one sent
// between them (99), handled last, is soft-deleted as the /clear deleted the
// rest, and one sent before both (97) goes for good.
func TestClear_AMembersOwnClearsKeepBothMarks(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	createUserWithRole(t, b, mallory.ID, mallory.Username, "user")

	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 100, mallory, "/clear"))
	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 98, mallory, "/clear_hard"))
	b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 99, mallory, "MALLORY: between"))
	b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 97, mallory, "MALLORY: before both"))
	waitAllIdle(t, b)

	assert.Empty(t, stub.requestBetas(), "nothing of hers is answered")
	var between Message
	require.NoError(t, b.db.Unscoped().Where("text = ?", "MALLORY: between").Take(&between).Error)
	assert.True(t, between.DeletedAt.Valid, "soft-deleted, as her /clear deleted the rest")
	assert.False(t, storedAnywhere(t, b, "MALLORY: before both"), "deleted for good, as her /clear_hard deleted the rest")
}
