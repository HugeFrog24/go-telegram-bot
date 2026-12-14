package main

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// R3 (blind #3, scoped F12, Concern 2; user decision D3): rows stored before
// rows carried their conversation (a NULL business_connection_id) are never
// loaded again, but a clear still reaches them:
//
//   - every own-scope clear, in any chat, deletes the sender's own legacy rows
//     in that chat;
//   - a clear of a user's private chat with the bot deletes that chat's legacy
//     rows whole, the bot's old replies included (D3);
//   - a whole clear of a group that is not a forum deletes the group's legacy
//     rows; in a forum they cannot be told by topic, so only the clearer's go.
//
// /clear deletes them soft, as it does every row; /clear_hard deletes them,
// rows soft-deleted before included, with their Files API uploads.

// legacyRow stores a row as the bot stored it before rows carried their
// conversation: no connection and no topic.
func legacyRow(t *testing.T, b *Bot, chatID, userID int64, isUser bool, text string, files ...string) Message {
	t.Helper()
	row := Message{BotID: b.botID, ChatID: chatID, UserID: userID, UserRole: "user", Text: text, IsUser: isUser,
		Timestamp: time.Now(), ImageFileIDs: files}
	require.NoError(t, b.db.Create(&row).Error)
	require.NoError(t, b.db.Exec("UPDATE messages SET business_connection_id = NULL, thread_id = NULL WHERE id = ?", row.ID).Error)
	return row
}

// rowExists reports whether row id is in the database, soft-deleted or not,
// and whether it is live.
func rowExists(t *testing.T, b *Bot, id uint) (stored, live bool) {
	t.Helper()
	var n, alive int64
	require.NoError(t, b.db.Unscoped().Model(&Message{}).Where("id = ?", id).Count(&n).Error)
	require.NoError(t, b.db.Model(&Message{}).Where("id = ?", id).Count(&alive).Error)
	return n == 1, alive == 1
}

// Blind #3 and RV1-9 inverted: a user's own /clear_hard in their private chat
// deletes their legacy rows, a row soft-deleted before included, and the
// Files API uploads they hold, and the bot's old replies to them (D3).
func TestClear_AUsersClearHardReachesTheirLegacyRows(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	mine := legacyRow(t, b, customer.ID, customer.ID, true, "LEGACY-PRIVATE: my old secret", "file_legacy")
	cleared := legacyRow(t, b, customer.ID, customer.ID, true, "LEGACY: cleared softly before", "file_soft")
	require.NoError(t, b.db.Delete(&Message{}, cleared.ID).Error)
	reply := legacyRow(t, b, customer.ID, 0, false, "LEGACY-REPLY: about your secret")
	other := legacyRow(t, b, 8999, 8999, true, "LEGACY of another user")

	b.handleUpdate(context.Background(), nil, privateCommand(customer, 70, "/clear_hard"))

	for _, row := range []Message{mine, cleared, reply} {
		stored, _ := rowExists(t, b, row.ID)
		assert.False(t, stored, "%q is gone for good", row.Text)
	}
	assert.ElementsMatch(t, []string{"/v1/files/file_legacy", "/v1/files/file_soft"}, stub.deletedFiles(), "with its uploads")
	stored, live := rowExists(t, b, other.ID)
	assert.True(t, stored && live, "another user's legacy row stays")
}

// R3: a bare /clear deletes the user's legacy rows softly, as every row it
// deletes, and leaves their uploads for a later /clear_hard.
func TestClear_AUsersClearReachesTheirLegacyRowsSoftly(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	mine := legacyRow(t, b, customer.ID, customer.ID, true, "LEGACY: old", "file_legacy")
	reply := legacyRow(t, b, customer.ID, 0, false, "LEGACY-REPLY: old reply")

	b.handleUpdate(context.Background(), nil, privateCommand(customer, 70, "/clear"))

	for _, row := range []Message{mine, reply} {
		stored, live := rowExists(t, b, row.ID)
		assert.True(t, stored && !live, "%q is soft-deleted", row.Text)
	}
	assert.Empty(t, stub.deletedFiles())
}

// R3: a Business customer's own clear reaches their own legacy rows with
// that chat ID, and no one else's: another customer's legacy Business row,
// and the bot's legacy replies, which a Business chat cannot tell from the
// direct chat's, stay.
func TestClear_ABusinessCustomersClearReachesOnlyTheirOwnLegacyRows(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	mine := legacyRow(t, b, customer.ID, customer.ID, true, "LEGACY: mine", "file_mine")
	reply := legacyRow(t, b, customer.ID, 0, false, "LEGACY-REPLY: to me")
	owner := legacyRow(t, b, customer.ID, testShopID, false, "LEGACY: the shop's")
	otherCustomer := legacyRow(t, b, 8999, 8999, true, "LEGACY: another customer's Business row")

	b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 70, customer, "/clear_hard"))

	stored, _ := rowExists(t, b, mine.ID)
	assert.False(t, stored, "the customer's own legacy row went")
	assert.Equal(t, []string{"/v1/files/file_mine"}, stub.deletedFiles())
	for _, row := range []Message{reply, owner, otherCustomer} {
		stored, live := rowExists(t, b, row.ID)
		assert.True(t, stored && live, "%q stays", row.Text)
	}
}

// R3: a group member's own clear deletes their legacy rows in the group, and
// no other member's.
func TestClear_AMembersClearLeavesOtherMembersLegacyRows(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	mine := legacyRow(t, b, groupChatID, mallory.ID, true, "LEGACY: mallory's")
	theirs := legacyRow(t, b, groupChatID, alice.ID, true, "LEGACY: alice's")
	reply := legacyRow(t, b, groupChatID, 0, false, "LEGACY-REPLY: in the group")

	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 70, mallory, "/clear"))

	_, live := rowExists(t, b, mine.ID)
	assert.False(t, live, "mallory's own legacy row went")
	for _, row := range []Message{theirs, reply} {
		_, live := rowExists(t, b, row.ID)
		assert.True(t, live, "%q stays", row.Text)
	}
}

// R3: an admin's whole clear of a group that is not a forum deletes the
// group's legacy rows, everyone's; of a forum, only the admin's own, as the
// rows cannot be told by topic.
func TestClear_AWholeClearOfAGroupReachesItsLegacyRows(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, forum := range []bool{false, true} {
		name := "a group"
		if forum {
			name = "a forum"
		}
		t.Run(name, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			b, _ := historyTestBot(t, stub)
			admin := createUserWithRole(t, b, 7301, "groupadmin", "admin")
			own := legacyRow(t, b, groupChatID, admin.ID, true, "LEGACY: the admin's")
			theirs := legacyRow(t, b, groupChatID, alice.ID, true, "LEGACY: alice's")
			reply := legacyRow(t, b, groupChatID, 0, false, "LEGACY-REPLY: in the group")
			clearIt := commandUpdate(groupChatID, 70, admin, "/clear")
			clearIt.Message.Chat.IsForum = forum

			b.handleUpdate(context.Background(), nil, clearIt)

			_, live := rowExists(t, b, own.ID)
			assert.False(t, live, "the admin's own legacy row went")
			for _, row := range []Message{theirs, reply} {
				_, live := rowExists(t, b, row.ID)
				assert.Equal(t, forum, live, "%q", row.Text)
			}
		})
	}
}

// R3 with D3: an admin's /clear <user_id> clears the user's private chat
// whole, its legacy rows (the bot's old replies there included) too.
func TestClear_AnAdminsClearOfAUserReachesTheirChatsLegacyRows(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	owner := &models.User{ID: 123, Username: "owner"}
	createUserWithRole(t, b, customer.ID, customer.Username, "user")
	mine := legacyRow(t, b, customer.ID, customer.ID, true, "LEGACY: the user's")
	reply := legacyRow(t, b, customer.ID, 0, false, "LEGACY-REPLY: to the user")
	other := legacyRow(t, b, 8999, 0, false, "LEGACY-REPLY: to someone else")

	b.handleUpdate(context.Background(), nil, privateCommand(owner, 70, "/clear "+strconv.FormatInt(customer.ID, 10)))

	for _, row := range []Message{mine, reply} {
		_, live := rowExists(t, b, row.ID)
		assert.False(t, live, "%q went", row.Text)
	}
	_, live := rowExists(t, b, other.ID)
	assert.True(t, live)
}

// Scoped G1 F3 (a pin, README:665): an admin's /clear <user_id> [chat_id]
// sent in the group takes the member's legacy rows there, which have no
// connection (the rest of its delete split at the chat it is sent in,
// business_connection_id IS NULL), and leaves alice's.
func TestClear_AnAdminsUserClearSentInAGroupTakesTheTargetsLegacyRowsThere(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, form := range []string{"/clear 7001", "/clear 7001 -100500", "/clear_hard 7001"} {
		t.Run(form, func(t *testing.T) {
			b, _, admin, member := adminClearBot(t, 1)
			theirs := legacyRow(t, b, groupChatID, member.ID, true, "LEGACY-G: the member's old row in the group")
			others := legacyRow(t, b, groupChatID, alice.ID, true, "LEGACY-G: alice's old row in the group")

			b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, admin, form))
			waitAllIdle(t, b)

			_, live := rowExists(t, b, theirs.ID)
			assert.False(t, live, "the member's legacy row in the chat the clear is sent in goes")
			_, live = rowExists(t, b, others.ID)
			assert.True(t, live, "alice's stays")
		})
	}
}
