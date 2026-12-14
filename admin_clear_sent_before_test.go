package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Blind G1 F3: in the chat it is sent in, an admin's /clear <user_id>
// [chat_id] (or /clear_hard) takes what the target sent before it but is
// handled after it (its row stored after the cutoff, as two updates of one
// batch can be), as the target's own clear there does (R1): in a
// conversation of that chat in memory by its mark, and in one not in memory
// by its held clear, as the message is stored, joins or loads. Other chats
// have other Telegram ids: a message there is not taken, nor one in the
// chat of a form sent elsewhere.

// unreadVideo is a video sent in chatID as Telegram message id by from,
// which the bot does not watch (video off): stored aside, it never joins.
func unreadVideo(chatID int64, id int, from *models.User) *models.Update {
	return &models.Update{Message: &models.Message{ID: id, From: from,
		Chat: models.Chat{ID: chatID, Type: models.ChatTypeSupergroup}, Video: &models.Video{FileID: "late-video"}}}
}

// rowSentAs reports whether the row of chatID's Telegram message id is
// stored, and whether it is live.
func rowSentAs(t *testing.T, b *Bot, chatID int64, id int) (stored, live bool) {
	t.Helper()
	var rows []Message
	require.NoError(t, b.db.Unscoped().Where("chat_id = ? AND telegram_message_id = ?", chatID, id).Find(&rows).Error)
	if len(rows) == 0 {
		return false, false
	}
	return true, !rows[0].DeletedAt.Valid
}

// Blind P6: the form sent in the group as 10, the member's text sent as 8
// and a video sent as 7, both handled after it: both go, softly, as by the
// member's own /clear there (a pin); the text is not answered.
func TestClear_AnAdminsUserClearTakesWhatTheTargetSentBeforeItHandledAfterIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, form := range []string{"admin:/clear 7001", "admin:/clear 7001 -100500", "member:/clear"} {
		t.Run(form, func(t *testing.T) {
			b, stub, admin, member := adminClearBot(t, 2)
			k := chatKey(groupChatID)
			joinedQuestion(t, b, k, member, 5, "M5: long before")
			who, text, _ := strings.Cut(form, ":")
			from := admin
			if who == "member" {
				from = member
			}
			b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, from, text))
			waitAllIdle(t, b)
			const late = "M8: sent before the clear, handled after it"
			b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 8, member, late))
			b.handleUpdate(context.Background(), nil, unreadVideo(groupChatID, 7, member))
			waitAllIdle(t, b)

			assert.False(t, liveRow(t, b, "M5: long before"))
			assert.False(t, liveRow(t, b, late), "sent before the clear: it goes, as any clear sent there takes it")
			assert.True(t, storedAnywhere(t, b, late), "softly")
			assert.NotContains(t, memoryIn(b, k), late)
			assert.Zero(t, requestsEndingWith(t, stub, late), "not answered")
			stored, live := rowSentAs(t, b, groupChatID, 7)
			assert.True(t, stored && !live, "the video, which never joins, goes softly too")
		})
	}
}

// The same with /clear_hard: both go for good.
func TestClear_AnAdminsUserClearHardTakesForGoodWhatTheTargetSentBeforeItHandledAfterIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, form := range []string{"admin:/clear_hard 7001", "admin:/clear_hard 7001 -100500", "member:/clear_hard"} {
		t.Run(form, func(t *testing.T) {
			b, stub, admin, member := adminClearBot(t, 2)
			k := chatKey(groupChatID)
			joinedQuestion(t, b, k, member, 5, "M5: long before")
			who, text, _ := strings.Cut(form, ":")
			from := admin
			if who == "member" {
				from = member
			}
			b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, from, text))
			waitAllIdle(t, b)
			const late = "M8: sent before the clear, handled after it"
			b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 8, member, late))
			b.handleUpdate(context.Background(), nil, unreadVideo(groupChatID, 7, member))
			waitAllIdle(t, b)

			assert.False(t, storedAnywhere(t, b, late), "for good, as the /clear_hard deleted the rest")
			assert.NotContains(t, memoryIn(b, k), late)
			assert.Zero(t, requestsEndingWith(t, stub, late), "not answered")
			stored, _ := rowSentAs(t, b, groupChatID, 7)
			assert.False(t, stored, "the video for good too")
		})
	}
}

// A day on, the form's held clear is gone (clearKeep), and the group's
// memory, loaded all along, still holds the form's mark, as it holds an own
// clear's: what the member sent before the form and the bot handles only
// now goes by it, softly, or for good after a /clear_hard.
func TestClear_AnAdminsUserClearsMarkOutlivesItsHeldClear(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const late = "M8: sent before the clear, handled a day after it"
	for _, form := range []string{"admin:/clear 7001", "admin:/clear_hard 7001 -100500", "member:/clear_hard"} {
		t.Run(form, func(t *testing.T) {
			b, stub, admin, member := adminClearBot(t, 2)
			k := chatKey(groupChatID)
			joinedQuestion(t, b, k, member, 5, "M5: long before")
			who, text, _ := strings.Cut(form, ":")
			from := admin
			if who == "member" {
				from = member
			}
			b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, from, text))
			waitAllIdle(t, b)
			advance(b, clearKeep+time.Minute)
			b.sweepClears()
			b.chatMemoriesMu.RLock()
			held := len(b.allChatsCutoffs) + len(b.chatCutoffs)
			b.chatMemoriesMu.RUnlock()
			require.Zero(t, held, "the held clear is gone")
			require.True(t, loaded(b, k), "the group's memory is still loaded")

			b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 8, member, late))
			b.handleUpdate(context.Background(), nil, unreadVideo(groupChatID, 7, member))
			waitAllIdle(t, b)

			hard := strings.HasPrefix(text, "/clear_hard")
			assert.False(t, liveRow(t, b, late), "taken by the form's mark")
			assert.Equal(t, !hard, storedAnywhere(t, b, late), "softly, or for good after a /clear_hard")
			assert.Zero(t, requestsEndingWith(t, stub, late), "not answered")
			stored, live := rowSentAs(t, b, groupChatID, 7)
			assert.False(t, live, "the video too")
			assert.Equal(t, !hard, stored)
		})
	}
}

// The group's memory is not loaded when the form runs, so it holds no mark:
// the form's held clear takes the member's messages sent before it all the
// same, as they are stored (the video, aside), as they join, and as they
// load.
func TestClear_AnAdminsUserClearTakesWhatTheTargetSentBeforeItInAConversationNotInMemory(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const late = "M8: sent before the clear, handled after it"
	for _, form := range []string{"/clear 7001", "/clear_hard 7001 -100500"} {
		hard := strings.HasPrefix(form, "/clear_hard")
		cleared := func(t *testing.T, stored, live bool) {
			t.Helper()
			assert.False(t, live, "taken")
			assert.Equal(t, !hard, stored, "softly, or for good after a /clear_hard")
		}
		setup := func(t *testing.T) (*Bot, *anthropicStub, *models.User) {
			t.Helper()
			b, stub, admin, member := adminClearBot(t, 2)
			k := chatKey(groupChatID)
			joinedQuestion(t, b, k, member, 5, "M5: long before")
			dropMemory(b, k)
			b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, admin, form))
			waitAllIdle(t, b)
			require.False(t, loaded(b, k), "the form ran with the group's memory not loaded")
			return b, stub, member
		}
		t.Run(form+": stored and joined", func(t *testing.T) {
			b, stub, member := setup(t)
			b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 8, member, late))
			b.handleUpdate(context.Background(), nil, unreadVideo(groupChatID, 7, member))
			waitAllIdle(t, b)
			cleared(t, storedAnywhere(t, b, late), liveRow(t, b, late))
			stored, live := rowSentAs(t, b, groupChatID, 7)
			cleared(t, stored, live)
			assert.NotContains(t, memoryIn(b, chatKey(groupChatID)), late)
			assert.Zero(t, requestsEndingWith(t, stub, late), "not answered")
		})
		t.Run(form+": at its join", func(t *testing.T) {
			b, stub, member := setup(t)
			k := chatKey(groupChatID)
			b.getOrCreateChatMemory(k)
			m := b.createMessage(k, member.ID, member.Username, "user", late, true)
			m.TelegramMessageID = 8
			require.NoError(t, b.storeMessage(&m))
			_, joined := b.joinConversation(m)
			assert.False(t, joined, "refused")
			waitAllIdle(t, b)
			cleared(t, storedAnywhere(t, b, late), liveRow(t, b, late))
			assert.Zero(t, requestsEndingWith(t, stub, late))
		})
		t.Run(form+": at its load", func(t *testing.T) {
			b, _, member := setup(t)
			k := chatKey(groupChatID)
			m := b.createMessage(k, member.ID, member.Username, "user", late, true)
			m.TelegramMessageID = 8
			require.NoError(t, b.storeMessage(&m))
			require.False(t, loaded(b, k))
			assert.NotContains(t, memoryIn(b, k), late, "its held clear keeps it out as the memory loads")
		})
		t.Run(form+": a row that knows no message of its own", func(t *testing.T) {
			b, _, member := setup(t)
			k := chatKey(groupChatID)
			m := b.createMessage(k, member.ID, member.Username, "user", late, true) // no Telegram message
			require.NoError(t, b.storeMessage(&m))
			require.False(t, loaded(b, k))
			assert.Contains(t, memoryIn(b, k), late, "stored after the cutoff: it goes by the cutoff, and loads")
		})
	}
}

// What the form does not take: in another chat, a message of the member's
// sent as 8 (a number of that chat's) and handled after the form, sent in
// the group as 10, stays; so does one in the group after a form naming
// another chat, or one sent in the admin's private chat: those go by their
// cutoff alone.
func TestClear_AnAdminsUserClearLeavesWhatTheTargetSentInAnotherChat(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const late = "M8: handled after the clear"
	for _, c := range []struct {
		name string
		form *models.Update
		chat int64
	}{
		{"in another chat, the form sent in the group", commandUpdate(groupChatID, 10, nil, "/clear 7001"), otherGroupID},
		{"in another chat, a /clear_hard sent in the group", commandUpdate(groupChatID, 10, nil, "/clear_hard 7001"), otherGroupID},
		{"in the group, the form naming another chat", commandUpdate(groupChatID, 10, nil, "/clear 7001 -100600"), groupChatID},
		{"in the group, the form sent privately", commandUpdate(301, 10, nil, "/clear 7001"), groupChatID},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, _, admin, member := adminClearBot(t, 2)
			joinedQuestion(t, b, chatKey(groupChatID), member, 5, "M5: in the group")
			joinedQuestion(t, b, chatKey(otherGroupID), member, 5, "O5: in another group")
			c.form.Message.From = admin
			if c.form.Message.Chat.ID > 0 {
				c.form.Message.Chat.Type = models.ChatTypePrivate
			}
			b.handleUpdate(context.Background(), nil, c.form)
			waitAllIdle(t, b)
			b.handleUpdate(context.Background(), nil, textUpdate(c.chat, 8, member, late))
			b.handleUpdate(context.Background(), nil, unreadVideo(c.chat, 7, member))
			waitAllIdle(t, b)

			assert.True(t, liveRow(t, b, late), "not the form's to take")
			assert.Contains(t, memoryIn(b, chatKey(c.chat)), late)
			_, live := rowSentAs(t, b, c.chat, 7)
			assert.True(t, live, "the video stays too")
		})
	}
}

// The controller's G1 round 2 c22: two of the admin's forms, a /clear 7001
// and a /clear_hard 7001, sent in the group as 10 and 11 while its memory
// is not loaded, in either order, are held bot-wide; the member's message
// sent before both, handled after them, goes for good, by the /clear_hard
// among them (heldSiblingLocked), whichever came first.
func TestClear_HeldFormsTakeWhatWasSentBeforeThemForGoodWithAClearHardAmongThem(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const late = "M8: sent before both forms, handled after them"
	for _, forms := range [][]string{{"/clear 7001", "/clear_hard 7001"}, {"/clear_hard 7001", "/clear 7001"}} {
		t.Run(strings.Join(forms, " then "), func(t *testing.T) {
			b, stub, admin, member := adminClearBot(t, 2)
			k := chatKey(groupChatID)
			joinedQuestion(t, b, k, member, 5, "M5: long before")
			dropMemory(b, k)
			for i, form := range forms {
				b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10+i, admin, form))
				waitAllIdle(t, b)
			}
			require.False(t, loaded(b, k), "both ran with the group's memory not loaded")

			b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 8, member, late))
			waitAllIdle(t, b)
			assert.False(t, storedAnywhere(t, b, late), "for good: the /clear_hard among them takes it")
			assert.Zero(t, requestsEndingWith(t, stub, late), "not answered")
		})
	}
}

// The controller's G1 round 2 c22, against a mark in memory: the admin's
// /clear_hard 7001, sent in the group as 10 while its memory is not
// loaded, is held bot-wide; the member's own /clear, sent as 11, loads the
// memory and marks it, softly. The member's message sent before both,
// handled after them, goes for good: the held /clear_hard outranks the
// softer mark (clearedSibling).
func TestClear_AHeldClearHardOutranksASofterMarkInMemory(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const late = "M8: sent before the /clear_hard and the own /clear, handled after them"
	b, stub, admin, member := adminClearBot(t, 2)
	k := chatKey(groupChatID)
	joinedQuestion(t, b, k, member, 5, "M5: long before")
	dropMemory(b, k)
	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, admin, "/clear_hard 7001"))
	waitAllIdle(t, b)
	require.False(t, loaded(b, k), "the /clear_hard ran with the group's memory not loaded")
	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 11, member, "/clear"))
	waitAllIdle(t, b)
	require.True(t, loaded(b, k), "the member's own /clear marks the memory, loaded")

	b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 8, member, late))
	waitAllIdle(t, b)
	assert.False(t, storedAnywhere(t, b, late), "for good: the held /clear_hard, not the softer own /clear")
	assert.Zero(t, requestsEndingWith(t, stub, late), "not answered")
}
