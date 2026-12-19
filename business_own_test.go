package main

import (
	"context"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The bot's own messages are kept per Business chat, the newest
// ownMessagesPerChat of them, in at most ownMessageChats chats, the one
// noted least recently dropped first; none outside a Business chat.
func TestOwnMessages_AreBoundedPerChatAndInChats(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	chat := replyTarget{chatID: customer.ID, businessConnectionID: "bc1"}
	var ids []int
	for id := 1; id <= ownMessagesPerChat+10; id++ {
		b.noteOwnMessages(chat, id)
		ids = append(ids, id)
	}
	b.noteOwnMessages(chat, 11, 0, -3) // again, and ids that name no message
	assert.Equal(t, []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, b.notOwn(shopChat, ids), "the oldest are forgotten")
	assert.Equal(t, []int{0, -3, 5000}, b.notOwn(shopChat, []int{0, -3, 5000}))

	for c := range ownMessageChats {
		b.noteOwnMessages(replyTarget{chatID: int64(90000 + c), businessConnectionID: "bc2"}, 1)
	}
	b.ownMessages.mu.Lock()
	n := len(b.ownMessages.chats.entries)
	b.ownMessages.mu.Unlock()
	assert.Equal(t, ownMessageChats, n)
	assert.Equal(t, []int{11}, b.notOwn(shopChat, []int{11}), "the chat noted least recently is dropped")
	assert.Empty(t, b.notOwn(convKey{businessConnectionID: "bc2", chatID: 90001}, []int{1}))

	b.noteOwnMessages(replyTarget{chatID: customer.ID}, 7)
	assert.Equal(t, []int{7}, b.notOwn(chatKey(customer.ID), []int{7}), "none outside a Business chat")
}

// A status line the bot deletes counts as its own as it deletes it, and
// one it shows as it shows it: the customer may delete it first.
func TestOwnMessages_AStatusLineIsTheBotsOwnShownOrDeleted(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("deleted", func(t *testing.T) {
		b, mock := setupBotForTest(t, 123)
		mock.DeleteBusinessMessagesFunc = func(context.Context, *bot.DeleteBusinessMessagesParams) (bool, error) { return true, nil }
		line := b.newStatusLine(context.Background(), context.Background(), replyTarget{chatID: customer.ID, businessConnectionID: "bc1"})
		line.msgID = 777 // shown before this test looks
		line.deleteShown(context.Background())
		assert.Empty(t, b.notOwn(shopChat, []int{777}))
	})
	t.Run("shown", func(t *testing.T) {
		rec := newStatusRecorder()
		line := newTestStatusLine(t, rec, context.Background(), replyTarget{chatID: customer.ID, businessConnectionID: "bc1"})
		line.note("Looking it up...")
		rec.waitCalls(t, 2) // the rights, then the send, as 501
		require.Equal(t, "send", rec.snapshot()[1].kind)
		assert.Eventually(t, func() bool { return len(line.b.notOwn(shopChat, []int{501})) == 0 }, 5*time.Second, time.Millisecond,
			"on screen, not deleted yet")
	})
}

// F-C3 (G2 round 3, I-13.1): noteOwnTaken notes what the bot's own rows went
// out as, and never a customer's row's messages or the owner's: a
// customer's row and an owner's row, each standing for two messages, passed
// with a nil gone, leave notOwn as it was; a reply of the bot's passed so
// after them is noted.
func TestOwnMessages_TheCustomersAndTheOwnersRowsTakenAreNotNoted(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	row := func(id uint, isUser bool, role string, tg ...int) Message {
		m := Message{ID: id, IsUser: isUser, UserRole: role, TelegramMessageID: tg[0], TelegramMessageIDs: tg}
		m.inConv(shopChat)
		return m
	}
	ids := []int{4100, 4101, 4200, 4201}
	require.Equal(t, ids, b.notOwn(shopChat, ids), "none is the bot's own yet")

	b.noteOwnTaken([]Message{row(1, true, "user", 4100, 4101), row(2, false, roleBusinessOwner, 4200, 4201)}, nil)
	assert.Equal(t, ids, b.notOwn(shopChat, ids), "the customer's messages and the owner's are not the bot's own")

	b.noteOwnTaken([]Message{row(3, false, "assistant", 4300, 4301)}, nil)
	assert.Empty(t, b.notOwn(shopChat, []int{4300, 4301}), "the bot's reply is noted")
	assert.Equal(t, ids, b.notOwn(shopChat, ids), "and the others still are not")
}

// Blind H-B1 r2 #5 inverted: the ids of the messages the bot refused are
// kept in a table of their own, bounded alike (ownMessagesPerChat a chat,
// ownMessageChats chats, tombstoneTTL): refusals in more chats than that
// push out only other refusals, never a chat's own ids.
func TestOwnMessages_RefusalsNeverPushOwnIDsOut(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	b.noteOwnMessages(replyTarget{chatID: customer.ID, businessConnectionID: "bc1"}, 501) // its status line in a customer's chat
	refusedIn := func(c int) replyTarget { return replyTarget{chatID: int64(80000 + c), businessConnectionID: "bc3"} }
	for c := range ownMessageChats + 10 { // a flood of refusals across more chats than the table holds
		b.noteRefused(refusedIn(c), 1)
	}

	assert.Empty(t, b.notOwn(shopChat, []int{501}), "the bot's own message there is still its own")
	assert.Empty(t, b.notOwn(refusedIn(ownMessageChats+9).conv(), []int{1}), "the newest refusals are kept")
	assert.Equal(t, []int{1}, b.notOwn(refusedIn(0).conv(), []int{1}), "the chat refused in least recently is dropped")
}
