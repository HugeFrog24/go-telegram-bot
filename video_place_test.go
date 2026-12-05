package main

// Video Task 6 r5, Q (the user's decision of 2026-11-26; blind Task 6 r4
// #1): each person holds one place at most in the process's video line
// (videoPlaces), from before a video job's wait for a slot until its slot
// is freed, across every chat and every bot of the process. A video whose
// sender's other video still waits for a slot or is being watched is busy
// at once: no wait, no download, no probe. Within one conversation a
// sender's next video waits for the conversation's job, as ever; an
// album's items take and free theirs one at a time; stickers take none in
// this line.
//
// Video Task 6 r6, S (the user's decision of 2026-11-27; blind Task 6 r5
// #1): every sender chat's post (an anonymous admin's, a channel's, a
// linked channel's automatic forward) takes one of the sender chats'
// shared places (maxSenderChatPlaces) instead of a place of its own, so one
// human posting as many sender chats holds one place in all.
//
// H-C2 batch C1, HC2-14 (blind Task 6 r6 #1): a sender chat's post waits for
// the shared place, within its one deadline, instead of being busy at once
// (video_line_test.go has the wait's own tests). A person's second video is
// busy at once, as before.
//
// H-C2 batch C1, HC2-17 (blind Task 6 r6 #3): video stickers stand in a
// line of their own (stickerPlaces) with the same rule, and still take no
// place in the video line, so a sticker beside its sender's video is
// watched (video_sticker_line_test.go has the sticker line's own tests).
//
// H-C2 batch C1, HC2-16: the scoped review of Task 6 r6's two tests,
// adopted for the rule as HC2-14 left it: R1
// (TestVideoPlace_APersonsVideoIsNextWhileOneHumansOtherSenderChatsWait)
// and R2 (TestVideoPlace_EveryKindOfPostTakesThePlaceOfWhoPostedIt).

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// videoIn is video id of file "v<id>", 5 s long, that user sends in chat.
func videoIn(chat models.Chat, user *models.User, id int) *models.Update {
	return &models.Update{Message: &models.Message{ID: id, Chat: chat, From: user,
		Video: &models.Video{FileID: fmt.Sprintf("v%d", id), Duration: 5}}}
}

// privateChatOf is user's private chat with the bot.
func privateChatOf(user *models.User) models.Chat {
	return models.Chat{ID: user.ID, Type: models.ChatTypePrivate}
}

// placeBusy is a 5 s video's note when it is busy.
const placeBusy = "[Video 0:05: not watched — the bot was busy]"

// sendIn handles update u on ctx in a goroutine of its own, and returns
// what is closed once it returned.
func sendIn(ctx context.Context, b *Bot, u *models.Update) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(ctx, nil, u)
	}()
	return done
}

// Q, two chats of one sender, on a "2-CPU" sizing (one video job): while
// the sender's video in their private chat renders, their video in a group
// is busy at once, with no wait (the slot wait's deadline is its default,
// five minutes), nothing fetched and nothing probed; answered from its
// note; logged by its cause. Another sender's video in a third chat still
// queues for the one slot, and is watched in its turn. Once the first
// ended, the sender's next video in the group is watched.
func TestVideoPlace_ASendersVideoInAnotherChatIsBusyAtOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	hostSizedFor(t, 2)
	require.Equal(t, 1, cap(videoJobSlots), "2 CPUs: one video job")
	b, stub, _, files := videoTurnBot(t)
	logged := captureInfo(t)
	tools := standInVideoTools(t)
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	s, other := &models.User{ID: 9601, Username: "s"}, &models.User{ID: 9602, Username: "o"}
	group := models.Chat{ID: -1009601, Type: models.ChatTypeSupergroup}
	third := models.Chat{ID: -1009602, Type: models.ChatTypeSupergroup}
	for id := 80; id <= 83; id++ {
		files.put(fmt.Sprintf("v%d", id), standInClip)
	}

	first := sendIn(context.Background(), b, videoIn(privateChatOf(s), s, 80))
	await(t, entered, "the sender's first video's render")
	queued := sendIn(context.Background(), b, videoIn(third, other, 82))
	require.Eventually(t, func() bool { return heldVideoPlaces() == 2 }, 10*time.Second, time.Millisecond,
		"the other sender's video waits for the slot, its place taken")

	start := time.Now()
	await(t, sendIn(context.Background(), b, videoIn(group, s, 81)), "the sender's video in the group, busy at once")
	took := time.Since(start)
	row := rowOf(t, b, chatKey(group.ID), 81)
	assert.Equal(t, []MediaNote{{TelegramMessageID: 81, Note: placeBusy}}, row.MediaNotes, "busy")
	assert.Nil(t, row.ImageFileIDs)
	assert.Less(t, took, 5*time.Second, "at once: no wait for a slot (%v)", took)
	assert.Zero(t, files.gotten("v81"), "nothing fetched")
	assert.EqualValues(t, 1, tools.probes.Load(), "nothing probed but the first")
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 10*time.Second, time.Millisecond, "answered from its note")
	assert.Zero(t, files.gotten("v82"), "the other sender's video still waits for the slot")
	assert.Equal(t, 2, heldVideoPlaces(), "the busy video took no place")

	release()
	await(t, first, "the first video's update")
	await(t, queued, "the other sender's update")
	waitAllIdle(t, b)
	assert.Len(t, rowOf(t, b, chatKey(s.ID), 80).ImageLabels, 1, "the first is watched")
	assert.Len(t, rowOf(t, b, chatKey(third.ID), 82).ImageLabels, 1, "the other sender's is watched in its turn")
	assert.Nil(t, rowOf(t, b, chatKey(third.ID), 82).MediaNotes)

	await(t, sendIn(context.Background(), b, videoIn(group, s, 83)), "the sender's next video")
	waitAllIdle(t, b)
	assert.Len(t, rowOf(t, b, chatKey(group.ID), 83).ImageLabels, 1, "once the first ended, the sender's next video is watched")
	assert.Len(t, stub.requestBetas(), 4)
	assert.Contains(t, logged.String(), fmt.Sprintf("video message %d in chat %v not watched: its sender's other video is waiting or being watched",
		row.ID, chatKey(group.ID)))
	requireJobsFree(t, b)
}

// placeTaker is who takes a place in a line (the video line; the video
// sticker line) in a place test: first is their message id in one
// conversation (firstConv), next their next message id in another
// (nextConv), each of file file(id); slots are their jobs' slots, held the
// places held in their line, and busy their note when the bot was busy.
type placeTaker struct {
	name                string
	first, next         func(id int) *models.Update
	firstConv, nextConv convKey
	file                func(id int) string
	slots               func() chan struct{}
	held                func() int
	busy                string
}

// stickerIn is video sticker id of file "s<id>" that user sends in chat, in
// its forum topic thread (0 for none), its emoji 🙂.
func stickerIn(chat models.Chat, thread int, user *models.User, id int) *models.Update {
	m := &models.Message{ID: id, Chat: chat, From: user,
		Sticker: &models.Sticker{FileID: fmt.Sprintf("s%d", id), IsVideo: true, Emoji: "🙂", FileSize: len(standInClip)}}
	if thread != 0 {
		m.IsTopicMessage, m.MessageThreadID = true, thread
	}
	return &models.Update{Message: m}
}

// stickerBusy is a stand-in video sticker's note when it is busy.
const stickerBusy = "[Video sticker 0.1 MB: not watched — the bot was busy]"

// stickerWatched is a stand-in video sticker's label when it is watched.
const stickerWatched = "Video sticker (0:05, 6 frames; no lookups)"

// placeTakers are, in the video line, a person (their own place: their
// private chat, then a group) and sender chats (the shared place: an
// anonymous admin of one group, then a channel posting in another); and in
// the video sticker line (HC2-17) the same two with video stickers.
func placeTakers() []placeTaker {
	s := &models.User{ID: 9611, Username: "s"}
	group := models.Chat{ID: -1009611, Type: models.ChatTypeSupergroup}
	groupA := models.Chat{ID: -1009612, Type: models.ChatTypeSupergroup}
	groupB := models.Chat{ID: -1009613, Type: models.ChatTypeSupergroup}
	channel := &models.Chat{ID: -1009614, Type: models.ChatTypeChannel, Title: "c"}
	video := func(id int) string { return fmt.Sprintf("v%d", id) }
	sticker := func(id int) string { return fmt.Sprintf("s%d", id) }
	videoSlots := func() chan struct{} { return videoJobSlots }
	stickerSlots := func() chan struct{} { return stickerJobSlots }
	return []placeTaker{
		{"a person", func(id int) *models.Update { return videoIn(privateChatOf(s), s, id) },
			func(id int) *models.Update { return videoIn(group, s, id) }, chatKey(s.ID), chatKey(group.ID),
			video, videoSlots, heldVideoPlaces, placeBusy},
		{"sender chats", func(id int) *models.Update { return anonymousVideoIn(groupA, id) },
			func(id int) *models.Update { return channelVideoIn(groupB, 0, channel, id) }, chatKey(groupA.ID), chatKey(groupB.ID),
			video, videoSlots, heldVideoPlaces, placeBusy},
		{"a person's stickers", func(id int) *models.Update { return stickerIn(privateChatOf(s), 0, s, id) },
			func(id int) *models.Update { return stickerIn(group, 0, s, id) }, chatKey(s.ID), chatKey(group.ID),
			sticker, stickerSlots, heldStickerPlaces, stickerBusy},
		{"sender chats' stickers", func(id int) *models.Update { return asAnonymousAdmin(stickerIn(groupA, 0, anonymousAdmin, id)) },
			func(id int) *models.Update { return asChannel(stickerIn(groupB, 0, channelBot, id), channel) }, chatKey(groupA.ID), chatKey(groupB.ID),
			sticker, stickerSlots, heldStickerPlaces, stickerBusy},
	}
}

// Q: the place is freed however the job ends: once its render returned
// (workDone, before its sheet's upload), once its wait ran out ("busy"),
// once its update ended (while it waits, and while it renders), and on a
// panic. Each time the sender's next video, in another chat, is watched,
// and no place is left. S: so is the sender chats' shared place, for a
// sender chat's post, the next one another sender chat's. HC2-17: and so
// are a person's place and the sender chats' shared place in the video
// sticker line, for video stickers.
func TestVideoPlace_IsFreedHoweverTheJobEnds(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, who := range placeTakers() {
		t.Run(who.name, func(t *testing.T) { isFreedHoweverTheJobEnds(t, who) })
	}
}

func isFreedHoweverTheJobEnds(t *testing.T, who placeTaker) {
	next := func(t *testing.T, b *Bot, files *videoFiles) {
		t.Helper()
		files.put(who.file(91), standInClip)
		await(t, sendIn(context.Background(), b, who.next(91)), "the sender's next video")
		waitAllIdle(t, b)
		row := rowOf(t, b, who.nextConv, 91)
		assert.Len(t, row.ImageLabels, 1, "the sender's next video, in another chat, is watched")
		assert.Nil(t, row.MediaNotes)
	}
	t.Run("after its render, before its upload", func(t *testing.T) {
		b, stub, _, files := videoTurnBot(t)
		_ = captureInfo(t)
		standInVideoTools(t)
		files.put(who.file(90), standInClip)
		files.put(who.file(91), standInClip)
		started, release := stub.holdUploads(t)
		first := sendIn(context.Background(), b, who.first(90))
		await(t, started, "the first video's sheet's upload")
		assert.Zero(t, who.held(), "its place is freed with its slot, once its render returned")
		second := sendIn(context.Background(), b, who.next(91))
		await(t, started, "the next video's sheet's upload: it was watched, not busy")
		release()
		await(t, first, "the first video's update")
		await(t, second, "the next video's update")
		waitAllIdle(t, b)
		assert.Len(t, rowOf(t, b, who.firstConv, 90).ImageLabels, 1)
		assert.Len(t, rowOf(t, b, who.nextConv, 91).ImageLabels, 1)
		requireJobsFree(t, b)
	})
	t.Run("after a busy deadline", func(t *testing.T) {
		b, _, _, files := videoTurnBot(t)
		_ = captureInfo(t)
		standInVideoTools(t)
		shortSlotWait(t, 300*time.Millisecond)
		releaseSlots := holdSlots(t, who.slots())
		files.put(who.file(90), standInClip)
		b.handleUpdate(context.Background(), nil, who.first(90))
		assert.Equal(t, []MediaNote{{TelegramMessageID: 90, Note: who.busy}}, rowOf(t, b, who.firstConv, 90).MediaNotes, "busy at its deadline")
		assert.Zero(t, who.held(), "its place freed as its wait ran out")
		releaseSlots()
		next(t, b, files)
		requireJobsFree(t, b)
	})
	t.Run("after its update ended while it waited", func(t *testing.T) {
		b, _, _, files := videoTurnBot(t)
		_ = captureInfo(t)
		standInVideoTools(t)
		releaseSlots := holdSlots(t, who.slots())
		files.put(who.file(90), standInClip)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		first := sendIn(ctx, b, who.first(90))
		require.Eventually(t, func() bool { return who.held() == 1 }, 10*time.Second, time.Millisecond, "it waits for a slot, its place taken")
		cancel()
		await(t, first, "the cancelled video's update")
		assert.Zero(t, who.held(), "its place freed as its update ended")
		releaseSlots()
		next(t, b, files)
		requireJobsFree(t, b)
	})
	t.Run("after its update ended while it rendered", func(t *testing.T) {
		b, _, _, files := videoTurnBot(t)
		_ = captureInfo(t)
		tools := standInVideoTools(t)
		hold, entered, release := blockOnce(t)
		tools.inRender = hold
		files.put(who.file(90), standInClip)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		first := sendIn(ctx, b, who.first(90))
		await(t, entered, "its render")
		cancel()
		require.Eventually(t, func() bool { return who.held() == 0 }, time.Second, time.Millisecond,
			"its place freed at once as its update ended, its render still held")
		next(t, b, files)
		release()
		await(t, first, "the cancelled video's update")
		waitAllIdle(t, b)
		requireJobsFree(t, b)
	})
	t.Run("after a panic", func(t *testing.T) {
		b, _, _, files := videoTurnBot(t)
		_ = captureInfo(t)
		logged := captureErrorsLocked(t)
		tools := standInVideoTools(t)
		var once atomic.Bool
		tools.inRender = func() {
			if once.CompareAndSwap(false, true) {
				panic("simulated: the render")
			}
		}
		files.put(who.file(90), standInClip)
		await(t, sendIn(context.Background(), b, who.first(90)), "the panicking video's update")
		waitAllIdle(t, b)
		assert.Contains(t, logged.String(), "PANIC recovered")
		assert.Zero(t, who.held(), "its place freed on the panic's way out")
		next(t, b, files)
		requireJobsFree(t, b)
	})
}

// Q: the place is the process's: the same sender's video to two bots of one
// process. While the first bot renders it, the second bot's is busy at
// once, nothing fetched; once the first ended, the sender's next video to
// the second bot is watched.
func TestVideoPlace_TwoBotsOfOneProcessShareIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b1, _, _, files1 := videoTurnBot(t)
	b2, stub2, _, files2 := videoTurnBot(t)
	_ = captureInfo(t)
	tools := standInVideoTools(t)
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	s := &models.User{ID: 9621, Username: "s"}
	files1.put("v90", standInClip)
	files2.put("v91", standInClip)
	files2.put("v92", standInClip)

	first := sendIn(context.Background(), b1, videoIn(privateChatOf(s), s, 90))
	await(t, entered, "the first bot's render")
	start := time.Now()
	await(t, sendIn(context.Background(), b2, videoIn(privateChatOf(s), s, 91)), "the second bot's video, busy at once")
	assert.Less(t, time.Since(start), 5*time.Second, "at once")
	assert.Equal(t, []MediaNote{{TelegramMessageID: 91, Note: placeBusy}}, rowOf(t, b2, chatKey(s.ID), 91).MediaNotes, "the second bot's is busy")
	assert.Zero(t, files2.gotten("v91"))
	require.Eventually(t, func() bool { return len(stub2.requestBetas()) == 1 }, 10*time.Second, time.Millisecond, "answered from its note")

	release()
	await(t, first, "the first bot's update")
	waitAllIdle(t, b1)
	assert.Len(t, rowOf(t, b1, chatKey(s.ID), 90).ImageLabels, 1)
	await(t, sendIn(context.Background(), b2, videoIn(privateChatOf(s), s, 92)), "the sender's next video to the second bot")
	waitAllIdle(t, b2)
	assert.Len(t, rowOf(t, b2, chatKey(s.ID), 92).ImageLabels, 1, "once the first ended, the next is watched")
	requireJobsFree(t, b1)
	requireJobsFree(t, b2)
}

// albumIn is item id of an album "g7" that user sends in chat, as m sets
// its media and caption.
func albumIn(chat models.Chat, user *models.User, id int, m models.Message) *models.Update {
	m.ID, m.MediaGroupID, m.Chat, m.From = id, "g7", chat, user
	return &models.Update{Message: &m}
}

// Q, an album: while the owner's video in their private chat renders, the
// first video item of their album, in a group, is busy by the rule at once:
// its not-watched picture, labelled busy, nothing fetched or probed; and
// the album's later video item is busy at once too (av.busy). The charges:
// the album's admission paid for its photo; the first video item took its
// message, as it asked for a place, as an item that waited out its
// deadline does; the later one, which never asked, nothing.
func TestVideoPlace_AnAlbumItemIsBusyByTheRule(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files, tools := albumBot(t, 30)
	logged := captureInfo(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 10, 10
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	group := models.Chat{ID: -1009631, Type: models.ChatTypeSupergroup}
	for _, id := range []int{29, 31, 32} {
		files.put(fmt.Sprintf("v%d", id), standInClip)
	}
	first := sendIn(context.Background(), b, videoIn(privateChatOf(owner), owner, 29))
	await(t, entered, "the owner's video's render, in their private chat")
	require.InDelta(t, 9, tokensLeft(b, owner.ID), 0.01, "the video's own message")

	start := time.Now()
	sendAlbum(t, b, stub, albumIn(group, owner, 30, photoMedia(30, "and these?")),
		albumIn(group, owner, 31, videoMedia(31, "", models.Video{Duration: 5})), albumIn(group, owner, 32, videoMedia(32, "", models.Video{Duration: 5})))
	waited := time.Since(start) - albumFlushWindow
	row := albumRowOf(t, b, chatKey(group.ID), 31)
	assert.Equal(t, []int{30, 31, 32}, row.TelegramMessageIDs)
	assert.Equal(t, []string{"", placeBusy, placeBusy}, row.ImageLabels, "the first busy by the rule, the next busy at once")
	assert.Len(t, row.ImageFileIDs, 3, "every item has its picture")
	assert.Nil(t, row.MediaNotes)
	assert.Zero(t, files.gotten("v31")+files.gotten("v32"), "nothing fetched")
	assert.EqualValues(t, 1, tools.probes.Load(), "nothing probed but the private chat's video")
	assert.True(t, uploadedWith(stub, placeholderJPEG()), "the busy items' pictures")
	assert.Less(t, waited, 5*time.Second, "at once: no wait for a slot (%v)", waited)
	assert.InDelta(t, 7, tokensLeft(b, owner.ID), 0.01, "the admission, and the item that asked for its place; not the one after it")

	release()
	await(t, first, "the private chat's video's update")
	waitAlbumsDone(t, b)
	assert.Len(t, rowOf(t, b, chatKey(ownerChat), 29).ImageLabels, 1, "the private chat's video is watched")
	assert.Contains(t, logged.String(), fmt.Sprintf("video item 31 of album row %d in chat %v not watched: its sender's other video is waiting or being watched",
		row.ID, chatKey(group.ID)))
	assert.Contains(t, logged.String(), fmt.Sprintf("video item 32 of album row %d in chat %v not watched: an earlier item of its album was not watched, as the bot was busy",
		row.ID, chatKey(group.ID)))
	requireJobsFree(t, b)
}

// Q: a sender's two videos in one chat are both watched, in order: the
// second waits for the conversation's job, as ever (Ruling 12), nothing of
// it fetched while the first renders, and finds the place free by then.
func TestVideoPlace_ASendersTwoVideosInOneChatAreBothWatchedInOrder(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	tools := standInVideoTools(t)
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	s := &models.User{ID: 9641, Username: "s"}
	group := models.Chat{ID: -1009641, Type: models.ChatTypeSupergroup}
	k := chatKey(group.ID)
	files.put("v93", standInClip)
	files.put("v94", standInClip)
	first := sendIn(context.Background(), b, videoIn(group, s, 93))
	await(t, entered, "the first video's render")
	second := sendIn(context.Background(), b, videoIn(group, s, 94))
	requireQueued(t, b, k, 1)
	time.Sleep(100 * time.Millisecond)
	assert.Zero(t, files.gotten("v94"), "the second waits for the conversation's job")
	release()
	await(t, first, "the first video's update")
	await(t, second, "the second video's update")
	waitAllIdle(t, b)
	r93, r94 := rowOf(t, b, k, 93), rowOf(t, b, k, 94)
	assert.Equal(t, []string{standInLabel(b, "v1")}, r93.ImageLabels, "both watched, in order")
	assert.Equal(t, []string{standInLabel(b, "v2")}, r94.ImageLabels)
	assert.Nil(t, r94.MediaNotes, "the second is not busy")
	requireJobsFree(t, b)
}

// Q: two people in one group each have a place of their own: the second's
// video queues behind the first's, for the group's conversation, and both
// are watched.
func TestVideoPlace_TwoPeopleInOneGroupEachHaveTheirOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	tools := standInVideoTools(t)
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	p, q := &models.User{ID: 9651, Username: "p"}, &models.User{ID: 9652, Username: "q"}
	group := models.Chat{ID: -1009651, Type: models.ChatTypeSupergroup}
	k := chatKey(group.ID)
	files.put("v95", standInClip)
	files.put("v96", standInClip)
	first := sendIn(context.Background(), b, videoIn(group, p, 95))
	await(t, entered, "the first person's render")
	second := sendIn(context.Background(), b, videoIn(group, q, 96))
	requireQueued(t, b, k, 1)
	release()
	await(t, first, "the first person's update")
	await(t, second, "the second person's update")
	waitAllIdle(t, b)
	for _, id := range []int{95, 96} {
		row := rowOf(t, b, k, id)
		assert.Len(t, row.ImageLabels, 1, "message %d watched", id)
		assert.Nil(t, row.MediaNotes)
	}
	requireJobsFree(t, b)
}

// Q: stickers keep their own pool and take no place in the video line
// (HC2-17: they stand in a line of their own): while the customer's video
// in their private chat with the bot renders, holding their place, their
// video sticker in the Business chat is fetched and watched.
func TestVideoPlace_AStickerBesideTheSendersRunningVideoIsWatched(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := stickerBot(t)
	tools := standInVideoTools(t)
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	files.put("v97", standInClip)
	files.put("s98", standInClip)
	first := sendIn(context.Background(), b, videoIn(privateChatOf(customer), customer, 97))
	await(t, entered, "the customer's video's render")
	require.Equal(t, 1, heldVideoPlaces(), "the customer's place is taken")
	start := time.Now()
	await(t, sendIn(context.Background(), b, stickerUpdate(98, len(standInClip))), "the sticker's update")
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Equal(t, 1, files.gotten("s98"), "the sticker is fetched")
	row := rowOf(t, b, shopChat, 98)
	assert.Equal(t, []string{"Video sticker (0:05, 6 frames; no lookups)"}, row.ImageLabels, "and watched")
	assert.Nil(t, row.MediaNotes)
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 10*time.Second, time.Millisecond, "and answered")
	release()
	await(t, first, "the video's update")
	waitAllIdle(t, b)
	assert.Len(t, rowOf(t, b, chatKey(customer.ID), 97).ImageLabels, 1)
	requireJobsFree(t, b)
}

// Q, the blind review's case (TestBlindT6R4Host_SlotQueueIsPerConversation
// NotPerSender, its expectation inverted), on a "2-CPU" sizing (one video
// job) with the slot wait's deadline 350 ms: while one sender's video in
// their private chat renders, their videos in three groups are busy at
// once, holding no place in the line; another chat's video (the victim's)
// then waits for the first alone, which renders 100 ms more, and is
// watched, not busy. Before the rule the sender's three queued ahead of
// it, and it was busy at its deadline.
func TestVideoPlace_OneSendersConversationsNeverQueueAheadOfAnother(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	hostSizedFor(t, 2)
	require.Equal(t, 1, cap(videoJobSlots), "2 CPUs: one video job")
	shortSlotWait(t, 350*time.Millisecond)
	b, _, _, files := videoTurnBot(t)
	logged := captureInfo(t)
	tools := standInVideoTools(t)
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	sender, victim := &models.User{ID: 9661, Username: "s"}, &models.User{ID: 9662, Username: "v"}
	chats := []models.Chat{privateChatOf(sender), {ID: -1009661, Type: models.ChatTypeSupergroup},
		{ID: -1009662, Type: models.ChatTypeSupergroup}, {ID: -1009663, Type: models.ChatTypeSupergroup}}
	for i := range chats {
		files.put(fmt.Sprintf("v%d", 100+i), standInClip)
	}
	files.put("v110", standInClip)

	first := sendIn(context.Background(), b, videoIn(chats[0], sender, 100))
	await(t, entered, "the sender's first video's render")
	for i := 1; i < len(chats); i++ {
		b.handleUpdate(context.Background(), nil, videoIn(chats[i], sender, 100+i))
	}
	waiting := sendIn(context.Background(), b, videoIn(privateChatOf(victim), victim, 110))
	require.Eventually(t, func() bool { return heldVideoPlaces() == 2 }, 10*time.Second, time.Millisecond, "the victim waits for the slot")
	time.Sleep(100 * time.Millisecond) // the first's render goes on a while
	release()
	await(t, first, "the sender's first update")
	await(t, waiting, "the victim's update")
	waitAllIdle(t, b)

	assert.Len(t, rowOf(t, b, chatKey(chats[0].ID), 100).ImageLabels, 1, "the sender's first is watched")
	for i := 1; i < len(chats); i++ {
		r := rowOf(t, b, chatKey(chats[i].ID), 100+i)
		assert.Equal(t, []MediaNote{{TelegramMessageID: 100 + i, Note: placeBusy}}, r.MediaNotes, "the sender's others are busy")
		assert.Contains(t, logged.String(), fmt.Sprintf("video message %d in chat %v not watched: its sender's other video is waiting or being watched",
			r.ID, chatKey(chats[i].ID)), "at once, by the rule, not at the slot wait's deadline")
	}
	row := rowOf(t, b, chatKey(victim.ID), 110)
	assert.Len(t, row.ImageLabels, 1, "the victim is watched")
	assert.Nil(t, row.MediaNotes, "not busy")
	requireJobsFree(t, b)
}

// anonymousVideoIn is video id of file "v<id>", 5 s long, that an anonymous
// admin of group posts: its sender chat is the group itself.
func anonymousVideoIn(group models.Chat, id int) *models.Update {
	return asAnonymousAdmin(videoIn(group, anonymousAdmin, id))
}

// channelVideoIn is video id of file "v<id>", 5 s long, posted as channel
// ch in chat, in its forum topic thread (0 for none).
func channelVideoIn(chat models.Chat, thread int, ch *models.Chat, id int) *models.Update {
	u := asChannel(videoIn(chat, channelBot, id), ch)
	if thread != 0 {
		u.Message.IsTopicMessage, u.Message.MessageThreadID = true, thread
	}
	return u
}

// convIn is the conversation update u's message is in.
func convIn(u *models.Update) convKey { return targetFor(u.Message, "").conv() }

// allClosed reports whether every channel of chs is closed.
func allClosed(chs []<-chan struct{}) bool {
	for _, ch := range chs {
		select {
		case <-ch:
		default:
			return false
		}
	}
	return true
}

// senderChatShape is one way one human posts as many sender chats: post is
// identity i's video id.
type senderChatShape struct {
	name string
	post func(i, id int) *models.Update
}

// oneHumansSenderChats are the blind review's P1 shapes
// (TestBlindT6R5_SenderChatsGiveOneHumanManyPlaces) of one human posting as
// K sender chats: an anonymous admin of K groups they made, each group a
// sender chat; K channels of theirs, each in a topic of its own of one
// forum.
func oneHumansSenderChats() []senderChatShape {
	forum := models.Chat{ID: -1009700, Type: models.ChatTypeSupergroup, IsForum: true}
	return []senderChatShape{
		{"an anonymous admin of K groups", func(i, id int) *models.Update {
			return anonymousVideoIn(models.Chat{ID: int64(-1009710 - i), Type: models.ChatTypeSupergroup}, id)
		}},
		{"K channels in K topics of one forum", func(i, id int) *models.Update {
			return channelVideoIn(forum, 10+i, &models.Chat{ID: int64(-1009720 - i), Type: models.ChatTypeChannel}, id)
		}},
	}
}

// S, the blind review's P1 shapes (oneHumansSenderChats, their expectation
// inverted), on a "2-CPU" sizing (one video job), the slot wait's deadline
// 1 s: one human posting as K sender chats holds one place in all. While
// the first identity's video renders, the others' wait for the shared place
// (HC2-14), nothing of them fetched, and are busy once their deadline ran
// out there; another person's video (the victim's), sent after that, then
// waits for the first alone, and is watched.
//
// What it shows is the one place, and what becomes of the human's other
// posts. It does not show that the victim is spared them (the scoped review
// of Task 6 r6, F-1): the victim is sent only once the others' updates
// ended, so it never stands in a line with them, and is watched whichever
// way the place is keyed. A victim sent while the others still wait is
// TestVideoPlace_APersonsVideoIsNextWhileOneHumansOtherSenderChatsWait's.
func TestVideoPlace_OneHumanAsManySenderChatsHoldsOnePlace(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const k = 3
	victim := &models.User{ID: 9709, Username: "victim"}
	for _, shape := range oneHumansSenderChats() {
		t.Run(shape.name, func(t *testing.T) {
			hostSizedFor(t, 2)
			require.Equal(t, 1, cap(videoJobSlots), "2 CPUs: one video job")
			shortSlotWait(t, time.Second)
			b, _, _, files := videoTurnBot(t)
			logged := captureInfo(t)
			tools := standInVideoTools(t)
			holdFirst, firstIn, releaseFirst := blockOnce(t)
			tools.inRender = holdFirst
			ups := make([]*models.Update, k)
			for i := range ups {
				ups[i] = shape.post(i, 300+i)
				files.put(fmt.Sprintf("v%d", 300+i), standInClip)
			}
			files.put("v399", standInClip)

			first := sendIn(context.Background(), b, ups[0])
			await(t, firstIn, "the first identity's render")
			var others []<-chan struct{}
			for i, u := range ups[1:] {
				others = append(others, sendIn(context.Background(), b, u))
				require.Eventually(t, func() bool { return sharedPlaceWaiters() == i+1 }, 10*time.Second, time.Millisecond,
					"identity %d's video waits for the shared place", i+1)
			}
			assert.Equal(t, 1, heldVideoPlaces(), "one place in all for the human's %d identities", k)
			assert.Eventually(t, func() bool { return allClosed(others) }, 5*time.Second, time.Millisecond,
				"the human's other identities' videos are busy once their deadline ran out at the place")
			assert.Equal(t, 1, heldVideoPlaces(), "still one place, the first identity's")
			victimDone := sendIn(context.Background(), b, videoIn(privateChatOf(victim), victim, 399))
			require.Eventually(t, func() bool { return placeHeldBy(victim.ID) }, 10*time.Second, time.Millisecond, "the victim waits for the slot")
			releaseFirst()
			await(t, victimDone, "the victim's update")
			await(t, first, "the first identity's update")
			waitAllIdle(t, b)

			row := rowOf(t, b, chatKey(victim.ID), 399)
			assert.Len(t, row.ImageLabels, 1, "the victim is watched")
			assert.Nil(t, row.MediaNotes, "not busy")
			assert.Len(t, rowOf(t, b, convIn(ups[0]), 300).ImageLabels, 1, "the first identity's is watched")
			for i, u := range ups[1:] {
				id := 301 + i
				r := rowOf(t, b, convIn(u), id)
				assert.Equal(t, []MediaNote{{TelegramMessageID: id, Note: placeBusy}}, r.MediaNotes, "identity %d's is busy", i+1)
				assert.Zero(t, files.gotten(fmt.Sprintf("v%d", id)), "nothing of it fetched")
				assert.Contains(t, logged.String(), fmt.Sprintf("video message %d in chat %v not watched: %s%v", r.ID, convIn(u), sharedPlaceWords, time.Second))
			}
			requireJobsFree(t, b)
		})
	}
}

// R1 (the scoped review of Task 6 r6, F-1, adopted; HC2-16), for the rule as
// HC2-14 left it: the same shapes, K identities of one human, on a "2-CPU"
// sizing (one video job), the slot wait's deadline 2 s, every render held
// until the test lets it go. The victim, a person, sends a video once the
// first identity's video holds the video job, while the human's other
// identities' videos still wait: for the shared place, one place held for
// all K, and not for the job. So the victim's video, with its own place, is
// alone in waiting for the job: it is the next one rendered once the first
// identity's ended, and is watched. With a place for each sender chat
// (round 5's keying) the K-1 others wait for the job ahead of the victim's,
// which is then busy at its deadline. What becomes of the others after the
// victim (each watched in its turn, or busy at its deadline) is not this
// test's: TestVideoPlace_SenderChatsPostsAreServedInTheOrderTheyCame has
// their order.
func TestVideoPlace_APersonsVideoIsNextWhileOneHumansOtherSenderChatsWait(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const k, victims = 4, 599
	victim := &models.User{ID: 9769, Username: "victim"}
	for _, shape := range oneHumansSenderChats() {
		t.Run(shape.name, func(t *testing.T) {
			hostSizedFor(t, 2)
			require.Equal(t, 1, cap(videoJobSlots), "2 CPUs: one video job")
			shortSlotWait(t, 2*time.Second)
			b, _, _, files := videoTurnBot(t)
			_ = captureInfo(t)
			tools := standInVideoTools(t)
			ids := []int{victims}
			for i := range k {
				ids = append(ids, 500+i)
			}
			for _, id := range ids {
				files.put(fmt.Sprintf("v%d", id), standInClip)
			}
			renders := holdRenders(t, tools, files, ids...)

			first := shape.post(0, 500)
			done := []<-chan struct{}{sendIn(context.Background(), b, first)}
			require.Equal(t, 500, await(t, renders.began, "the first identity's render"))
			for i := 1; i < k; i++ {
				done = append(done, sendIn(context.Background(), b, shape.post(i, 500+i)))
				// Counted so that its wait shows whichever way the place is
				// keyed: at the shared place, or with a place of its own.
				require.Eventually(t, func() bool { return heldVideoPlaces()+sharedPlaceWaiters() == 1+i }, 10*time.Second, time.Millisecond,
					"identity %d's video waits", i)
			}
			assert.Equal(t, k-1, sharedPlaceWaiters(), "the human's other identities wait for the shared place")
			assert.Equal(t, 1, heldVideoPlaces(), "one place in all for the human's %d identities", k)

			victimDone := sendIn(context.Background(), b, videoIn(privateChatOf(victim), victim, victims))
			require.Eventually(t, func() bool { return placeHeldBy(victim.ID) }, 10*time.Second, time.Millisecond, "the victim's video has its own place")
			time.Sleep(100 * time.Millisecond) // and waits for the job
			assert.Equal(t, k-1, sharedPlaceWaiters(), "the others still wait")
			renders.next(t)
			assert.Equal(t, victims, await(t, renders.began, "the next render"), "the victim's video is next: none of the human's others stood ahead of it")
			renders.next(t)
			await(t, victimDone, "the victim's update")
			watchedNotBusy(t, b, chatKey(victim.ID), victims)

			renders.rest()
			for _, d := range done {
				await(t, d, "an identity's update")
			}
			waitAllIdle(t, b)
			watchedNotBusy(t, b, convIn(first), 500)
			requireJobsFree(t, b)
		})
	}
}

// S: a person's video and a sender chat's post each hold a place, neither
// counted as the other, on a "2-CPU" sizing (one video job): while the
// customer's video in the Business chat renders, holding their own place, a
// user's video in their private chat and an anonymous admin's video in a
// group both wait for the slot, each with its place (the user's own; the
// sender chats' shared one), and all three are watched in turn. No user,
// the Business customer among them, is counted as a sender chat.
func TestVideoPlace_APersonAndASenderChatsPostEachHoldAPlace(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	hostSizedFor(t, 2)
	require.Equal(t, 1, cap(videoJobSlots), "2 CPUs: one video job")
	b, _, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	tools := standInVideoTools(t)
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	user := &models.User{ID: 9731, Username: "u"}
	group := models.Chat{ID: -1009731, Type: models.ChatTypeSupergroup}
	for _, id := range []int{120, 121, 122} {
		files.put(fmt.Sprintf("v%d", id), standInClip)
	}
	customers := &models.Update{BusinessMessage: &models.Message{ID: 120, Chat: privateChatOf(customer), From: customer,
		BusinessConnectionID: "bc1", Video: &models.Video{FileID: "v120", Duration: 5}}}

	first := sendIn(context.Background(), b, customers)
	await(t, entered, "the customer's video's render")
	users := sendIn(context.Background(), b, videoIn(privateChatOf(user), user, 121))
	require.Eventually(t, func() bool { return placeHeldBy(user.ID) }, 10*time.Second, time.Millisecond, "the user's video waits, with its own place")
	anonymous := sendIn(context.Background(), b, anonymousVideoIn(group, 122))
	require.Eventually(t, func() bool { return heldSenderChatPlaces() == 1 }, 10*time.Second, time.Millisecond,
		"the anonymous admin's video waits, with the sender chats' shared place")
	assert.True(t, placeHeldBy(customer.ID), "the customer holds their own place")
	assert.Equal(t, 3, heldVideoPlaces(), "the customer's, the user's, and the shared one")
	release()
	await(t, first, "the customer's update")
	await(t, users, "the user's update")
	await(t, anonymous, "the anonymous admin's update")
	waitAllIdle(t, b)
	for _, r := range []Message{rowOf(t, b, shopChat, 120), rowOf(t, b, chatKey(user.ID), 121), rowOf(t, b, chatKey(group.ID), 122)} {
		assert.Len(t, r.ImageLabels, 1, "message %d is watched", r.TelegramMessageID)
		assert.Nil(t, r.MediaNotes, "message %d is not busy", r.TelegramMessageID)
	}
	requireJobsFree(t, b)
}

// R2 (the scoped review of Task 6 r6, F-2, adopted; HC2-16): every kind of
// post carries whether a sender chat posted it (watchable.SenderChat, which
// watched sets from the message's sender_chat alone, whatever its kind),
// and its job takes the place that says. On the sender chats' shared place:
// a channel's GIF, round video and video file; a channel's and an anonymous
// admin's video in a forum topic; a linked channel's automatic forward,
// single and as an album; an anonymous admin's album. On a place of its
// sender's own: a user's video in a topic of their private chat, a Business
// customer's, a user's in a group and in a channel's direct-messages topic,
// and a user's album. Each is posted alone, its first render held: it holds
// one place, the one named, and is then watched.
func TestVideoPlace_EveryKindOfPostTakesThePlaceOfWhoPostedIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const id = 600 // the post's message; an album's two items are id and id+1
	user := &models.User{ID: 9781, Username: "u"}
	group := models.Chat{ID: -1009781, Type: models.ChatTypeSupergroup}
	forum := models.Chat{ID: -1009782, Type: models.ChatTypeSupergroup, IsForum: true}
	direct := models.Chat{ID: channelDMChatID, Type: models.ChatTypeSupergroup, IsDirectMessages: true}
	channel := &models.Chat{ID: -1009783, Type: models.ChatTypeChannel, Title: "c"}
	file := fmt.Sprintf("v%d", id)
	video := &models.Video{FileID: file, Duration: 5}
	one := func(chat models.Chat, from *models.User, m models.Message) []*models.Update {
		m.ID, m.Chat, m.From = id, chat, from
		return []*models.Update{{Message: &m}}
	}
	album := func(chat models.Chat, from *models.User) []*models.Update {
		var items []*models.Update
		for i := range 2 {
			items = append(items, albumIn(chat, from, id+i, videoMedia(id+i, "", models.Video{Duration: 5})))
		}
		return items
	}
	each := func(post []*models.Update, as func(*models.Message)) []*models.Update {
		for _, u := range post {
			as(u.Message)
		}
		return post
	}
	asChannelPost := func(m *models.Message) { m.From, m.SenderChat = channelBot, channel }
	asAnonymous := func(m *models.Message) {
		m.From, m.SenderChat = anonymousAdmin, &models.Chat{ID: m.Chat.ID, Type: m.Chat.Type}
	}
	asForward := func(m *models.Message) { asChannelPost(m); m.IsAutomaticForward = true }
	inTopic := func(thread int) func(*models.Message) {
		return func(m *models.Message) { m.IsTopicMessage, m.MessageThreadID = true, thread }
	}
	for _, c := range []struct {
		name   string
		kind   string
		post   []*models.Update
		shared bool
		person int64 // whose own place it takes, when not the shared one
	}{
		{"a channel's GIF", "animation", each(one(group, channelBot, models.Message{Animation: &models.Animation{FileID: file, Duration: 5},
			Document: &models.Document{FileID: file, MimeType: "video/mp4"}}), asChannelPost), true, 0},
		{"a channel's round video", "video_note", each(one(group, channelBot, models.Message{VideoNote: &models.VideoNote{FileID: file, Length: 240, Duration: 5}}), asChannelPost), true, 0},
		{"a channel's video file", "document", each(one(group, channelBot, models.Message{Document: &models.Document{FileID: file, MimeType: "video/mp4"}}), asChannelPost), true, 0},
		{"a channel's video in a forum topic", "video", each(each(one(forum, channelBot, models.Message{Video: video}), asChannelPost), inTopic(12)), true, 0},
		{"an anonymous admin's video in a forum topic", "video", each(each(one(forum, anonymousAdmin, models.Message{Video: video}), asAnonymous), inTopic(13)), true, 0},
		{"an automatic forward", "video", each(one(group, channelBot, models.Message{Video: video}), asForward), true, 0},
		{"an automatic forward as an album", "video", each(album(group, channelBot), asForward), true, 0},
		{"an anonymous admin's album", "video", each(album(group, anonymousAdmin), asAnonymous), true, 0},
		{"a user's video in a topic of their private chat", "video", each(one(privateChatOf(user), user, models.Message{Video: video}), inTopic(21)), false, user.ID},
		{"a Business customer's video", "video", []*models.Update{{BusinessMessage: &models.Message{ID: id, Chat: privateChatOf(customer), From: customer,
			BusinessConnectionID: "bc1", Video: video}}}, false, customer.ID},
		{"a user's video in a group", "video", one(group, user, models.Message{Video: video}), false, user.ID},
		{"a user's video in a channel's direct-messages topic", "video",
			one(direct, user, models.Message{DirectMessagesTopic: &models.DirectMessagesTopic{TopicID: 71, User: user}, Video: video}), false, user.ID},
		{"a user's album", "video", album(group, user), false, user.ID},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, _, _, files, tools := albumBot(t)
			hold, entered, release := blockOnce(t)
			tools.inRender = hold
			msg, connection := c.post[0].Message, ""
			if msg == nil {
				msg = c.post[0].BusinessMessage
				connection = msg.BusinessConnectionID
			}
			w, ok := b.watched(msg)
			require.True(t, ok, "the bot watches it")
			assert.Equal(t, c.kind, w.Kind)
			assert.Equal(t, c.shared, w.SenderChat, "whether a sender chat posted it")

			var done []<-chan struct{}
			for i, u := range c.post {
				files.put(fmt.Sprintf("v%d", id+i), standInClip)
				done = append(done, sendIn(context.Background(), b, u))
			}
			await(t, entered, "its render")
			if c.shared {
				assert.Equal(t, 1, heldSenderChatPlaces(), "it holds the sender chats' shared place")
			} else {
				assert.True(t, placeHeldBy(c.person), "it holds its sender's own place")
				assert.Zero(t, heldSenderChatPlaces(), "not the sender chats' shared one")
			}
			assert.Equal(t, 1, heldVideoPlaces(), "one place in all")
			release()
			for _, d := range done {
				await(t, d, "its update")
			}
			waitAlbumsDone(t, b)
			conv := targetFor(msg, connection).conv()
			if len(c.post) == 1 {
				watchedNotBusy(t, b, conv, id)
			} else {
				row := albumRowOf(t, b, conv, id)
				assert.Len(t, row.ImageLabels, len(c.post), "every item has its label")
				assert.NotContains(t, row.ImageLabels, placeBusy, "and none is busy")
			}
			requireJobsFree(t, b)
		})
	}
}

// S, as HC2-14 left it: two sender chats' posts, on a "2-CPU" sizing (one
// video job), the slot wait's deadline 400 ms: while an anonymous admin's
// video in one group renders, holding the sender chats' shared place, a
// channel's video in another group waits for the place, and is busy once
// its deadline ran out there, not before: nothing fetched or probed,
// answered from its note, its own cause logged, out of the queue, and
// charged its message as any video that waited out its deadline is (ruling
// 3: no token back). Once the first ended, the channel's next video is
// watched.
func TestVideoPlace_ASenderChatsPostIsBusyOnceItsWaitForTheSharedPlaceRanOut(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const wait = 400 * time.Millisecond
	hostSizedFor(t, 2)
	require.Equal(t, 1, cap(videoJobSlots), "2 CPUs: one video job")
	shortSlotWait(t, wait)
	b, stub, _, files := videoTurnBot(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 10, 10
	logged := captureInfo(t)
	tools := standInVideoTools(t)
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	groupA := models.Chat{ID: -1009741, Type: models.ChatTypeSupergroup}
	groupB := models.Chat{ID: -1009742, Type: models.ChatTypeSupergroup}
	channel := &models.Chat{ID: -1009743, Type: models.ChatTypeChannel, Title: "c"}
	for _, id := range []int{130, 131, 132} {
		files.put(fmt.Sprintf("v%d", id), standInClip)
	}

	first := sendIn(context.Background(), b, anonymousVideoIn(groupA, 130))
	await(t, entered, "the anonymous admin's video's render")
	start := time.Now()
	second := sendIn(context.Background(), b, channelVideoIn(groupB, 0, channel, 131))
	require.Eventually(t, func() bool { return sharedPlaceWaiters() == 1 }, 10*time.Second, time.Millisecond, "the channel's video waits for the shared place")
	assert.InDelta(t, 9, tokensLeft(b, channel.ID), 0.01, "its message was taken before it waited")
	await(t, second, "the channel's video's update: busy at its deadline")
	took := time.Since(start)
	row := rowOf(t, b, chatKey(groupB.ID), 131)
	assert.Equal(t, []MediaNote{{TelegramMessageID: 131, Note: placeBusy}}, row.MediaNotes, "busy")
	assert.Nil(t, row.ImageFileIDs)
	assert.GreaterOrEqual(t, took, wait, "not before its deadline (%v)", took)
	assert.Less(t, took, 5*time.Second, "at its deadline (%v)", took)
	assert.Zero(t, files.gotten("v131"), "nothing fetched")
	assert.EqualValues(t, 1, tools.probes.Load(), "nothing probed but the first")
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 10*time.Second, time.Millisecond, "answered from its note")
	assert.Equal(t, 1, heldVideoPlaces(), "the busy video took no place")
	assert.Zero(t, sharedPlaceWaiters(), "and left the queue")
	assert.InDelta(t, 9, tokensLeft(b, channel.ID), 0.01, "it is charged its message: no token back")
	assert.Contains(t, logged.String(), fmt.Sprintf("video message %d in chat %v not watched: %s%v", row.ID, chatKey(groupB.ID), sharedPlaceWords, wait))

	release()
	await(t, first, "the first video's update")
	waitAllIdle(t, b)
	assert.Len(t, rowOf(t, b, chatKey(groupA.ID), 130).ImageLabels, 1, "the first is watched")
	await(t, sendIn(context.Background(), b, channelVideoIn(groupB, 0, channel, 132)), "the channel's next video")
	waitAllIdle(t, b)
	assert.Len(t, rowOf(t, b, chatKey(groupB.ID), 132).ImageLabels, 1, "once the first ended, the next sender chat's video is watched")
	requireJobsFree(t, b)
}

// S, an album, as HC2-14 left it, the slot wait's deadline 4 s (long enough
// that the time tells one deadline from two: batch C1 round 2, R2-4): while
// an anonymous admin's video in one group renders, holding the sender chats'
// shared place, a channel's album in another group (a photo and two
// videos): its first video item waits for the shared place and is busy once
// its deadline ran out there, its not-watched picture labelled busy, nothing
// fetched or probed; and its later item is busy at once (av.busy), so the
// album waits out one deadline, not one for each item: it is done well
// within two of them. The charges, as a person's: the album's admission paid
// for its photo; the first video item took its message, as it asked for a
// place; the later one nothing.
func TestVideoPlace_ASenderChatsAlbumItemIsBusyOnceItsWaitForTheSharedPlaceRanOut(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const wait = 4 * time.Second
	shortSlotWait(t, wait)
	b, stub, _, files, tools := albumBot(t, 140)
	logged := captureInfo(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 10, 10
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	groupA := models.Chat{ID: -1009744, Type: models.ChatTypeSupergroup}
	groupB := models.Chat{ID: -1009745, Type: models.ChatTypeSupergroup}
	channel := &models.Chat{ID: -1009746, Type: models.ChatTypeChannel, Title: "c"}
	for _, id := range []int{139, 141, 142} {
		files.put(fmt.Sprintf("v%d", id), standInClip)
	}
	item := func(id int, m models.Message) *models.Update {
		u := albumIn(groupB, channelBot, id, m)
		u.Message.SenderChat = channel
		return u
	}
	first := sendIn(context.Background(), b, anonymousVideoIn(groupA, 139))
	await(t, entered, "the anonymous admin's video's render")

	start := time.Now()
	sendAlbum(t, b, stub, item(140, photoMedia(140, "and these?")),
		item(141, videoMedia(141, "", models.Video{Duration: 5})), item(142, videoMedia(142, "", models.Video{Duration: 5})))
	waited := time.Since(start) - albumFlushWindow
	row := albumRowOf(t, b, chatKey(groupB.ID), 141)
	assert.Equal(t, []int{140, 141, 142}, row.TelegramMessageIDs)
	assert.Equal(t, []string{"", placeBusy, placeBusy}, row.ImageLabels, "the first busy at its deadline at the shared place, the next busy at once")
	assert.Len(t, row.ImageFileIDs, 3, "every item has its picture")
	assert.Nil(t, row.MediaNotes)
	assert.Zero(t, files.gotten("v141")+files.gotten("v142"), "nothing fetched")
	assert.EqualValues(t, 1, tools.probes.Load(), "nothing probed but the anonymous admin's video")
	assert.True(t, uploadedWith(stub, placeholderJPEG()), "the busy items' pictures")
	assert.GreaterOrEqual(t, waited, wait, "the first item waited out its deadline (%v)", waited)
	assert.Less(t, waited, wait+wait*3/4, "one deadline for the album, not one for each item, which would take %v (%v)", 2*wait, waited)
	assert.InDelta(t, 8, tokensLeft(b, channel.ID), 0.01, "the admission, and the item that asked for its place; not the one after it")
	assert.Zero(t, sharedPlaceWaiters(), "no item waits any more")

	release()
	await(t, first, "the anonymous admin's update")
	waitAlbumsDone(t, b)
	assert.Len(t, rowOf(t, b, chatKey(groupA.ID), 139).ImageLabels, 1, "the anonymous admin's video is watched")
	assert.Contains(t, logged.String(), fmt.Sprintf("video item 141 of album row %d in chat %v not watched: %s%v", row.ID, chatKey(groupB.ID), sharedPlaceWords, wait))
	assert.Contains(t, logged.String(), fmt.Sprintf("video item 142 of album row %d in chat %v not watched: an earlier item of its album was not watched, as the bot was busy",
		row.ID, chatKey(groupB.ID)))
	requireJobsFree(t, b)
}

// S: a linked channel's post Telegram forwards into its discussion group by
// itself (is_automatic_forward) is a sender chat's post too: while an
// anonymous admin's video in another group renders, holding the sender
// chats' shared place, the forward's video waits for the place (HC2-14),
// nothing of it fetched, and is watched once the first ended.
func TestVideoPlace_AnAutomaticForwardWaitsForTheSharedPlace(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	hostSizedFor(t, 4)
	require.Equal(t, 2, cap(videoJobSlots), "4 CPUs: two video jobs, so only the place keeps the forward waiting")
	b, _, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	tools := standInVideoTools(t)
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	groupA := models.Chat{ID: -1009751, Type: models.ChatTypeSupergroup}
	discussion := models.Chat{ID: -1009752, Type: models.ChatTypeSupergroup}
	linked := &models.Chat{ID: -1009753, Type: models.ChatTypeChannel, Title: "linked"}
	files.put("v150", standInClip)
	files.put("v151", standInClip)
	first := sendIn(context.Background(), b, anonymousVideoIn(groupA, 150))
	await(t, entered, "the anonymous admin's video's render")

	forward := channelVideoIn(discussion, 0, linked, 151)
	forward.Message.IsAutomaticForward = true
	forwarded := sendIn(context.Background(), b, forward)
	require.Eventually(t, func() bool { return sharedPlaceWaiters() == 1 }, 10*time.Second, time.Millisecond, "the automatic forward's video waits for the shared place")
	time.Sleep(100 * time.Millisecond)
	assert.Zero(t, files.gotten("v151"), "nothing fetched while it waits, though a job slot is free")
	release()
	await(t, first, "the anonymous admin's update")
	await(t, forwarded, "the automatic forward's update")
	waitAllIdle(t, b)
	row := rowOf(t, b, chatKey(discussion.ID), 151)
	assert.Len(t, row.ImageLabels, 1, "watched once the first ended")
	assert.Nil(t, row.MediaNotes)
	requireJobsFree(t, b)
}

// S: video stickers take no place in the video line, a sender chat's no
// more than a person's (HC2-17: a sender chat's sticker takes the sticker
// line's shared place): while an anonymous admin's video renders, holding
// the video line's shared place, a video sticker posted as a channel in
// another group is fetched and watched.
func TestVideoPlace_AChannelsStickerBesideTheSharedPlaceIsWatched(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, files := stickerBot(t)
	tools := standInVideoTools(t)
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	groupA := models.Chat{ID: -1009761, Type: models.ChatTypeSupergroup}
	groupB := models.Chat{ID: -1009762, Type: models.ChatTypeSupergroup}
	channel := &models.Chat{ID: -1009763, Type: models.ChatTypeChannel, Title: "c"}
	files.put("v160", standInClip)
	files.put("s161", standInClip)
	first := sendIn(context.Background(), b, anonymousVideoIn(groupA, 160))
	await(t, entered, "the anonymous admin's video's render")
	require.Equal(t, 1, heldSenderChatPlaces(), "the sender chats' shared place is taken")

	sticker := &models.Update{Message: &models.Message{ID: 161, Chat: groupB, From: channelBot, SenderChat: channel,
		Sticker: &models.Sticker{FileID: "s161", IsVideo: true, Emoji: "🙂", FileSize: len(standInClip)}}}
	start := time.Now()
	await(t, sendIn(context.Background(), b, sticker), "the channel's sticker's update")
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Equal(t, 1, files.gotten("s161"), "the sticker is fetched")
	row := rowOf(t, b, chatKey(groupB.ID), 161)
	assert.Equal(t, []string{"Video sticker (0:05, 6 frames; no lookups)"}, row.ImageLabels, "and watched")
	assert.Nil(t, row.MediaNotes)
	release()
	await(t, first, "the anonymous admin's update")
	waitAllIdle(t, b)
	assert.Len(t, rowOf(t, b, chatKey(groupA.ID), 160).ImageLabels, 1)
	requireJobsFree(t, b)
}

// T (the scoped review's SQ5, adopted; scoped Task 6 r5 F-a): a job's
// later ends (workDone and end, called again, as a job's are) never free
// its person's later job's place, nor another person's; a person's free
// never frees another person's place. S: nor do a sender chat's job's later
// ends free the shared place another sender chat's job took after it: a
// third sender chat's post still waits for it in vain. The slot wait's
// deadline is 300 ms, so that wait, and a mutant that lets a take through,
// last a bounded while (rule 2).
func TestVideoPlace_AFreeNeverTouchesAnotherJobsPlace(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	hostSizedFor(t, 4)                     // two video jobs
	shortSlotWait(t, 300*time.Millisecond) // a mutant that lets the take through waits a bounded while (rule 2)
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	ctx := context.Background()
	p, q := videoPerson{id: 9691}, videoPerson{id: 9692}
	j1, err := b.takeVideoJob(ctx, chatKey(-1009691), 1, p)
	require.NoError(t, err)
	j1.workDone() // its render returned: its place is freed
	assert.False(t, placeHeldBy(p.id))
	j2, err := b.takeVideoJob(ctx, chatKey(-1009692), 2, p)
	require.NoError(t, err, "the person's next video elsewhere takes the place")
	jq, err := b.takeVideoJob(ctx, chatKey(-1009693), 3, q)
	require.NoError(t, err)
	j1.workDone()
	j1.end()
	j1.end()
	assert.True(t, placeHeldBy(p.id), "the first job's later ends never free the person's later job's place")
	assert.True(t, placeHeldBy(q.id), "nor another person's")
	_, err = b.takeVideoSlot(ctx, chatKey(-1009694), 4, false, p)
	assert.ErrorIs(t, err, errVideoPlaceTaken, "the person's place is still taken")
	j2.end()
	assert.True(t, placeHeldBy(q.id), "a person's free never frees another person's place")
	assert.False(t, placeHeldBy(p.id))
	jq.end()

	c1, err := b.takeVideoJob(ctx, chatKey(-1009695), 5, videoPerson{id: -1009695, senderChat: true})
	require.NoError(t, err)
	c1.workDone() // its render returned: the shared place is freed
	assert.Zero(t, heldSenderChatPlaces())
	c2, err := b.takeVideoJob(ctx, chatKey(-1009696), 6, videoPerson{id: -1009696, senderChat: true})
	require.NoError(t, err, "another sender chat's video takes the shared place")
	c1.workDone()
	c1.end()
	c1.end()
	assert.Equal(t, 1, heldSenderChatPlaces(), "the first job's later ends never free the shared place another job took")
	c3, err := b.takeVideoSlot(ctx, chatKey(-1009697), 7, false, videoPerson{id: -1009697, senderChat: true})
	assert.ErrorIs(t, err, errVideoBusy, "the shared place is still taken: the wait for it ran out")
	c3.end() // no job, unless a mutant let the take through
	c2.end()
	assert.Zero(t, heldSenderChatPlaces())
	requireJobsFree(t, b)
}

// T (the scoped review's SQ4, adopted; scoped Task 6 r5 F-b): the twin of
// TestVideoJob_ABusyVideoHoldsItsConversationUntilItsNoteIsRecorded for a
// video busy by the rule: it holds its conversation's job until its note's
// record write ended, so the conversation's next video, sent while that
// write is held, waits for it, and the two are recorded in the order they
// took the job.
func TestVideoPlace_ABusyVideoByTheRuleHoldsItsConversationUntilItsNoteIsRecorded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, files, tools := albumBot(t)
	render, rendering, releaseRender := blockOnce(t)
	tools.inRender = render
	s, other := &models.User{ID: 9681, Username: "s"}, &models.User{ID: 9682, Username: "o"}
	group := models.Chat{ID: -1009681, Type: models.ChatTypeSupergroup}
	k := chatKey(group.ID)
	for _, id := range []int{70, 71, 72} {
		files.put(fmt.Sprintf("v%d", id), standInClip)
	}
	hook, entered, releaseNote := blockOnce(t)
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:hold_rule_note", func(db *gorm.DB) {
		if m, ok := db.Statement.Dest.(*Message); ok && slices.Contains(db.Statement.Selects, "MediaNotes") && len(m.MediaNotes) == 1 {
			hook()
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:hold_rule_note") })

	firstDone := sendIn(context.Background(), b, videoIn(privateChatOf(s), s, 70))
	await(t, rendering, "the sender's video in their private chat renders, its place held")
	busyDone := sendIn(context.Background(), b, videoIn(group, s, 71))
	await(t, entered, "the group video's busy note's record write (busy by the rule)")
	nextDone := sendIn(context.Background(), b, videoIn(group, other, 72))
	requireQueued(t, b, k, 1)
	time.Sleep(200 * time.Millisecond)
	assert.Zero(t, files.gotten("v72"), "the conversation's next video waits for the busy one's record write")
	releaseNote()
	releaseRender()
	await(t, busyDone, "the busy video's update")
	await(t, nextDone, "the next video's update")
	await(t, firstDone, "the first video's update")
	waitAllIdle(t, b)
	assert.Equal(t, []MediaNote{{TelegramMessageID: 71, Note: placeBusy}}, rowOf(t, b, k, 71).MediaNotes)
	assert.Len(t, rowOf(t, b, k, 72).ImageLabels, 1, "the next is watched, once the busy one's note was recorded")
	requireJobsFree(t, b)
}
