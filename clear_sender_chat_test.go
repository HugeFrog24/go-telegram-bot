package main

import (
	"context"
	"strconv"
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// R8 (scoped RV1-11, blind #7): an admin's /clear <id> clears a user's
// private chat with the bot whole only when the ID is a user's. The ID of a
// sender chat (a channel posting in a group, or the group itself for its
// anonymous admins) is negative: /clear of it deletes only that sender's own
// rows, as of any sender in a shared chat.

// RV1-11 inverted: /clear <the group's ID> deletes the anonymous admins'
// posts, which carry the group as their sender, and leaves Alice's.
func TestClear_AnAdminsClearOfASenderChatLeavesTheOthers(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	owner := &models.User{ID: 123, Username: "owner"}
	b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 1, alice, "ALICE in the group"))
	b.handleUpdate(context.Background(), nil, asAnonymousAdmin(textUpdate(groupChatID, 2, anonymousAdmin, "ANON admin post")))
	waitIdle(t, b, groupChatID)
	require.Contains(t, liveTexts(t, b, groupChatID, groupChatID), "ANON admin post")

	b.handleUpdate(context.Background(), nil, commandUpdate(owner.ID, 3, owner, "/clear "+strconv.FormatInt(groupChatID, 10)))

	assert.Equal(t, []string{"ALICE in the group"}, liveTexts(t, b, groupChatID, alice.ID), "Alice's own rows stay")
	assert.Empty(t, liveTexts(t, b, groupChatID, groupChatID), "the anonymous admins' posts went")
	assert.NotEmpty(t, liveTexts(t, b, groupChatID, 0), "the bot's replies in the group stay")
	assert.Contains(t, memoryTexts(b, groupChatID), "ALICE in the group")
	assert.NotContains(t, memoryTexts(b, groupChatID), "ANON admin post")
}

// Blind #7 inverted: /clear <a channel's ID> deletes that channel's posts in
// the group, and nothing of anyone else's.
func TestClear_AnAdminsClearOfAChannelPosterLeavesTheGroup(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	owner := &models.User{ID: 123, Username: "owner"}
	b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 1, alice, "ALICE: hello"))
	b.handleUpdate(context.Background(), nil, asChannel(textUpdate(groupChatID, 2, channelBot, "A-POST: as channel A"), channelA))
	waitIdle(t, b, groupChatID)

	b.handleUpdate(context.Background(), nil, commandUpdate(owner.ID, 3, owner, "/clear "+strconv.FormatInt(channelA.ID, 10)))

	assert.Equal(t, []string{"ALICE: hello"}, liveTexts(t, b, groupChatID, alice.ID))
	assert.Empty(t, liveTexts(t, b, groupChatID, channelA.ID))
	assert.NotEmpty(t, liveTexts(t, b, groupChatID, 0), "the bot's replies stay")
}
