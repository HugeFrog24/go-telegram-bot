package main

// H-C2 batch C1, HC2-17 (blind Task 6 r6 #3; the controller's ruling 5):
// video stickers stand in a line of their own (stickerPlaces), with the
// video line's rule exactly: one place per person across every chat and
// every bot of the process, a try-take, so a person's second sticker while
// one of theirs waits or is watched is busy at once; and one place every
// sender chat's sticker shares, waited for as a sender chat's video's is.
// The two lines are apart: a sticker beside its sender's video is watched,
// and a video beside the sender's sticker too. Before the line a sticker
// took no place, and one account's stickers in K forum topics put K jobs on
// the one sticker slot. The place's freeing on every way out is
// TestVideoPlace_IsFreedHoweverTheJobEnds's (placeTakers).

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// HC2-17: one person's video stickers in K forum topics, each topic a
// conversation of its own, the slot wait's deadline its default (five
// minutes). While the first is being watched (its render held), the others
// are busy at once by the person's place in the sticker line: nothing of
// them fetched, their note, their own cause logged, each answered. The
// person's video meanwhile is watched: the video line is another line.
// Another person's sticker then waits for the one sticker slot behind the
// first alone, with a place of its own, and is watched. Before the line
// the person's K stickers each waited for the sticker slot ahead of it.
func TestVideoSticker_OnePersonsStickersInManyTopicsHoldOnePlace(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const k = 4
	b, stub, _, files := stickerBot(t)
	logged := captureInfo(t)
	tools := standInVideoTools(t)
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	forum := models.Chat{ID: -1009930, Type: models.ChatTypeSupergroup, IsForum: true}
	s, other := &models.User{ID: 9931, Username: "s"}, &models.User{ID: 9932, Username: "o"}
	for i := 0; i <= k; i++ {
		files.put(fmt.Sprintf("s%d", 400+i), standInClip)
	}
	files.put("v450", standInClip)

	first := sendIn(context.Background(), b, stickerIn(forum, 10, s, 400))
	await(t, entered, "the person's first sticker's render")
	require.Equal(t, 1, heldStickerPlaces(), "the person's place in the sticker line is taken")
	start := time.Now()
	for i := 1; i < k; i++ {
		await(t, sendIn(context.Background(), b, stickerIn(forum, 10+i, s, 400+i)), "the person's sticker in another topic, busy at once")
	}
	assert.Less(t, time.Since(start), 5*time.Second, "at once: no wait for the sticker slot")
	for i := 1; i < k; i++ {
		conv := convKey{chatID: forum.ID, threadID: 10 + i}
		row := rowOf(t, b, conv, 400+i)
		assert.Equal(t, []MediaNote{{TelegramMessageID: 400 + i, Note: stickerBusy}}, row.MediaNotes, "the sticker in topic %d is busy", 10+i)
		assert.Nil(t, row.ImageFileIDs)
		assert.Zero(t, files.gotten(fmt.Sprintf("s%d", 400+i)), "nothing of it fetched")
		assert.Contains(t, logged.String(), fmt.Sprintf("video message %d in chat %v not watched: its sender's other video sticker is waiting or being watched", row.ID, conv))
	}
	assert.Equal(t, 1, heldStickerPlaces(), "one place for the person's %d stickers", k)
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == k-1 }, 10*time.Second, time.Millisecond, "each busy sticker is answered")

	await(t, sendIn(context.Background(), b, videoIn(privateChatOf(s), s, 450)), "the person's video meanwhile")
	watchedNotBusy(t, b, chatKey(s.ID), 450)

	others := sendIn(context.Background(), b, stickerIn(forum, 30, other, 400+k))
	require.Eventually(t, func() bool { return heldStickerPlaces() == 2 }, 10*time.Second, time.Millisecond,
		"another person's sticker waits for the sticker slot, with a place of its own")
	assert.Zero(t, files.gotten(fmt.Sprintf("s%d", 400+k)), "behind the first")
	release()
	await(t, first, "the person's first sticker's update")
	await(t, others, "the other person's sticker's update")
	waitAllIdle(t, b)
	assert.Equal(t, []string{stickerWatched}, rowOf(t, b, convKey{chatID: forum.ID, threadID: 10}, 400).ImageLabels, "the person's first sticker is watched")
	row := rowOf(t, b, convKey{chatID: forum.ID, threadID: 30}, 400+k)
	assert.Equal(t, []string{stickerWatched}, row.ImageLabels, "the other person's sticker is watched")
	assert.Nil(t, row.MediaNotes, "not busy")
	requireJobsFree(t, b)
}

// HC2-17: a sender chat's video sticker waits for the stickers' shared
// place, not the videos'. While an anonymous admin's sticker in one group
// is being watched (its render held), holding the shared place of the
// sticker line, a channel's sticker in another group waits for that place,
// in the sticker line's queue, nothing of it fetched; the video line's
// shared place is free meanwhile, and a channel's video takes it at once
// and is watched. As the first sticker ends, the waiting one is watched.
func TestVideoSticker_ASenderChatsStickerWaitsForTheStickersSharedPlace(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, files := stickerBot(t)
	tools := standInVideoTools(t)
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	groupA := models.Chat{ID: -1009941, Type: models.ChatTypeSupergroup}
	groupB := models.Chat{ID: -1009942, Type: models.ChatTypeSupergroup}
	groupC := models.Chat{ID: -1009943, Type: models.ChatTypeSupergroup}
	channel := &models.Chat{ID: -1009944, Type: models.ChatTypeChannel, Title: "c"}
	other := &models.Chat{ID: -1009945, Type: models.ChatTypeChannel, Title: "d"}
	files.put("s410", standInClip)
	files.put("s411", standInClip)
	files.put("v412", standInClip)

	first := sendIn(context.Background(), b, asAnonymousAdmin(stickerIn(groupA, 0, anonymousAdmin, 410)))
	await(t, entered, "the anonymous admin's sticker's render")
	require.Equal(t, 1, heldStickerSharedPlaces(), "the shared place of the sticker line is taken")
	second := sendIn(context.Background(), b, asChannel(stickerIn(groupB, 0, channelBot, 411), channel))
	require.Eventually(t, func() bool { return stickerPlaceWaiters() == 1 }, 10*time.Second, time.Millisecond,
		"the channel's sticker waits for the stickers' shared place")
	assert.Zero(t, sharedPlaceWaiters(), "not for the videos'")
	assert.Zero(t, heldVideoPlaces(), "the video line holds no place")
	assert.Equal(t, 1, heldStickerPlaces(), "one place in the sticker line for the two sender chats")

	await(t, sendIn(context.Background(), b, channelVideoIn(groupC, 0, other, 412)), "a channel's video meanwhile")
	watchedNotBusy(t, b, chatKey(groupC.ID), 412)
	assert.Equal(t, 1, stickerPlaceWaiters(), "the sticker still waits")
	assert.Zero(t, files.gotten("s411"), "nothing of it fetched")

	release()
	await(t, first, "the anonymous admin's sticker's update")
	await(t, second, "the channel's sticker's update")
	waitAllIdle(t, b)
	for id, group := range map[int]models.Chat{410: groupA, 411: groupB} {
		row := rowOf(t, b, chatKey(group.ID), id)
		assert.Equal(t, []string{stickerWatched}, row.ImageLabels, "sticker %d is watched", id)
		assert.Nil(t, row.MediaNotes)
	}
	requireJobsFree(t, b)
}

// HC2-17: the sticker line is the process's, not a bot's: the same person's
// video stickers to two bots of one process. While the first bot's is being
// watched, the second bot's is busy at once, nothing fetched; once the
// first ended, the person's next sticker to the second bot is watched.
func TestVideoSticker_TwoBotsOfOneProcessShareTheStickerLine(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b1, _, _, files1 := videoTurnBot(t)
	b2, _, _, files2 := videoTurnBot(t)
	_ = captureInfo(t)
	tools := standInVideoTools(t)
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	s := &models.User{ID: 9951, Username: "s"}
	files1.put("s420", standInClip)
	files2.put("s421", standInClip)
	files2.put("s422", standInClip)

	first := sendIn(context.Background(), b1, stickerIn(privateChatOf(s), 0, s, 420))
	await(t, entered, "the first bot's render")
	start := time.Now()
	await(t, sendIn(context.Background(), b2, stickerIn(privateChatOf(s), 0, s, 421)), "the second bot's sticker, busy at once")
	assert.Less(t, time.Since(start), 5*time.Second, "at once")
	assert.Equal(t, []MediaNote{{TelegramMessageID: 421, Note: stickerBusy}}, rowOf(t, b2, chatKey(s.ID), 421).MediaNotes, "the second bot's is busy")
	assert.Zero(t, files2.gotten("s421"), "nothing fetched")

	release()
	await(t, first, "the first bot's update")
	waitAllIdle(t, b1)
	waitAllIdle(t, b2)
	assert.Equal(t, []string{stickerWatched}, rowOf(t, b1, chatKey(s.ID), 420).ImageLabels)
	await(t, sendIn(context.Background(), b2, stickerIn(privateChatOf(s), 0, s, 422)), "the person's next sticker to the second bot")
	waitAllIdle(t, b2)
	assert.Equal(t, []string{stickerWatched}, rowOf(t, b2, chatKey(s.ID), 422).ImageLabels, "once the first ended, the next is watched")
	requireJobsFree(t, b1)
	requireJobsFree(t, b2)
}
