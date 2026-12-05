package main

// H-C2 batch C1 round 2, R2-1 (blind C1 #1; the controller's ruling): a
// sender chat's post waits for the shared place of its line only while no
// other job waits behind it for its conversation's video job. When one
// comes to wait behind it, or one waits there already as it finds the place
// taken, it gives way: busy at once, nothing of it fetched, out of the
// line's queue, charged its message. A place that is free it takes, whoever
// waits behind; a post that holds its place and waits for a job slot gives
// way to no one; and a person's video neither waits at the place nor gives
// way. Since HC2-14 a waiting post had held its conversation's job for its
// whole wait, so a few such posts in one group kept that group's later
// videos and video stickers, its members' own included, waiting 5 minutes a
// post. The test of the rule itself, in both lines and for an album behind,
// is TestVideoPlace_APostWaitingForTheSharedPlaceGivesWayToItsConversationsNextJob
// (video_line_test.go).

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// R2-1, the regression (the blind review of C1's probe P1, adopted): posts
// that wait for the shared place do not hold their chat's people up. On a
// "2-CPU" sizing (one video job), the slot wait's deadline 3 s, the
// template's rate limits: the shared place is held elsewhere for the whole
// test (a group's video whose render is held, which stands for a place kept
// busy by a few groups). In a victim group four posts come one after
// another, as two channels and as the group's anonymous admin; then a
// member, a person, sends a video sticker, which needs neither the video
// line nor a video job slot. Each post gives way to the job behind it, the
// last one to the sticker: every post is busy, nothing of any fetched, and
// the sticker is watched well within one deadline of when it was sent. At
// c8d42f1 each post held the conversation for its whole deadline, one after
// another, and the sticker was watched 4 deadlines after the first post
// began to wait (the review measured 4.01), against 7 ms before the wait
// existed.
func TestVideoPlace_PostsWaitingForTheSharedPlaceDoNotHoldUpTheirChatsNextSticker(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const wait = 3 * time.Second
	hostSizedFor(t, 2)
	require.Equal(t, 1, cap(videoJobSlots), "2 CPUs: one video job")
	shortSlotWait(t, wait)
	b, _, _, files := videoTurnBot(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 20, 100 // the template's
	logged := captureInfoLocked(t)
	errs := captureErrorsLocked(t)
	tools := standInVideoTools(t)
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	ctx := context.Background()
	own := models.Chat{ID: -1009951, Type: models.ChatTypeSupergroup}
	victim := models.Chat{ID: -1009952, Type: models.ChatTypeSupergroup}
	channelA := &models.Chat{ID: -1009953, Type: models.ChatTypeChannel, Title: "a"}
	channelB := &models.Chat{ID: -1009954, Type: models.ChatTypeChannel, Title: "b"}
	member := &models.User{ID: 9951, Username: "member"}
	k := chatKey(victim.ID)
	posts := []*models.Update{channelVideoIn(victim, 0, channelA, 271), channelVideoIn(victim, 0, channelB, 272),
		anonymousVideoIn(victim, 273), channelVideoIn(victim, 0, channelA, 274)}
	for _, name := range []string{"v270", "v271", "v272", "v273", "v274", "s279", "s280"} {
		files.put(name, standInClip)
	}

	holder := sendIn(ctx, b, anonymousVideoIn(own, 270))
	await(t, entered, "the holder's render")
	require.Equal(t, 1, heldSenderChatPlaces(), "the shared place is held elsewhere")

	// The control: the member's sticker with no post waiting in the group.
	sent := time.Now()
	await(t, sendIn(ctx, b, stickerIn(victim, 0, member, 279)), "the control sticker")
	control := time.Since(sent)
	require.Equal(t, []string{stickerWatched}, rowOf(t, b, k, 279).ImageLabels, "the control sticker is watched")

	// Each post is sent once the one before it has reached its conversation:
	// it waits there behind the earlier ones (c8d42f1), or those have given
	// way to it and are done.
	start := time.Now()
	var done []<-chan struct{}
	arrived := func() int {
		n := max(queuedVideoJobs(b, k), 0)
		for _, d := range done {
			select {
			case <-d:
				n++
			default:
			}
		}
		return n
	}
	for i, u := range posts {
		done = append(done, sendIn(ctx, b, u))
		if i == 0 {
			require.Eventually(t, func() bool { return sharedPlaceWaiters() == 1 }, 10*time.Second, time.Millisecond, "the first post waits for the shared place")
			continue
		}
		require.Eventually(t, func() bool { return arrived() == i }, 10*time.Second, time.Millisecond, "post %d is behind the earlier ones, or they gave way to it", i+1)
	}
	sent = time.Now()
	sticker := sendIn(ctx, b, stickerIn(victim, 0, member, 280))
	select {
	case <-sticker:
	case <-time.After(time.Duration(len(posts))*wait + 20*time.Second):
		t.Fatal("timed out waiting for the member's sticker")
	}
	took, sinceStart := time.Since(sent), time.Since(start)
	t.Logf("videoSlotWait %v, %d posts in the victim group, the shared place held elsewhere: the member's video sticker took %v (the control, with no post waiting: %v); "+
		"it was watched %v after the first post began to wait = %.2f deadlines",
		wait, len(posts), took.Round(time.Millisecond), control.Round(time.Millisecond), sinceStart.Round(time.Millisecond), float64(sinceStart)/float64(wait))
	assert.Less(t, took, wait/2, "the member's sticker is watched well within one deadline: no post's wait held it up")
	row := rowOf(t, b, k, 280)
	assert.Equal(t, []string{stickerWatched}, row.ImageLabels, "the sticker is watched")
	assert.Nil(t, row.MediaNotes)

	for i, d := range done {
		await(t, d, "a post's update")
		row := rowOf(t, b, k, 271+i)
		assert.Equal(t, []MediaNote{{TelegramMessageID: 271 + i, Note: placeBusy}}, row.MediaNotes, "post %d is busy", i+1)
		assert.Zero(t, files.gotten(fmt.Sprintf("v%d", 271+i)), "nothing of post %d was fetched", i+1)
		assert.Regexp(t, gaveWayLine(row, "video"), logged.String(), "post %d gave way to the job behind it", i+1)
	}
	assert.Zero(t, sharedPlaceWaiters(), "no post waits any more")
	assert.Equal(t, 1, heldSenderChatPlaces(), "the holder elsewhere still holds the place")

	release()
	await(t, holder, "the holder's update")
	waitAllIdle(t, b)
	watchedNotBusy(t, b, chatKey(own.ID), 270)
	requireJobsFree(t, b)
	assert.NotContains(t, errs.String(), " line: ", "no free was refused")
}

// R2-1: a post that reaches the place with a job already waiting behind it.
// The slot wait's deadline 4 s. Its conversation's job runs (the test holds
// it, as a job at work would) while a channel's post and then a member's
// video queue for it; then the job is handed on, so the post takes the
// conversation over with the member's video behind it already. With the
// shared place taken (held by the test, as another group's post would hold
// it), the post is busy at once, with no wait: nothing fetched, its log
// line saying it gave way, charged its message. With the place free it
// takes it, whoever waits behind, and is watched. The member's video is
// watched after it either way.
func TestVideoPlace_APostWithAJobBehindItAlreadyIsBusyAtOnceUnlessThePlaceIsFree(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const wait = 4 * time.Second
	for _, c := range []struct {
		name  string
		taken bool
	}{{"the place is taken", true}, {"the place is free", false}} {
		t.Run(c.name, func(t *testing.T) {
			freshVideoPlaces(t) // the test holds the place itself: a failure leaves it held in no later test
			hostSizedFor(t, 2)
			shortSlotWait(t, wait)
			b, _, _, files := videoTurnBot(t)
			b.config.MessagePerHour, b.config.MessagePerDay = 10, 10
			logged := captureInfoLocked(t)
			_ = standInVideoTools(t)
			ctx := context.Background()
			group := models.Chat{ID: -1009956, Type: models.ChatTypeSupergroup}
			channel := &models.Chat{ID: -1009957, Type: models.ChatTypeChannel, Title: "c"}
			m := &models.User{ID: 9956, Username: "m"}
			k := chatKey(group.ID)
			files.put("v281", standInClip)
			files.put("v282", standInClip)

			require.NoError(t, b.takeConversationJob(ctx, k), "the conversation's job runs")
			free := func() {}
			if c.taken {
				var err error
				free, err = takeSharedPlace(ctx, nil)
				require.NoError(t, err)
			}
			post := sendIn(ctx, b, channelVideoIn(group, 0, channel, 281))
			requireQueued(t, b, k, 1)
			video := sendIn(ctx, b, videoIn(group, m, 282))
			requireQueued(t, b, k, 2)
			start := time.Now()
			b.handOnConversationJob(k) // to the post, the member's video behind it already
			await(t, post, "the post's update")
			took := time.Since(start)
			await(t, video, "the member's video's update")
			waitAllIdle(t, b)

			row := rowOf(t, b, k, 281)
			if c.taken {
				assert.Less(t, took, wait/2, "at once, with no wait")
				assert.Equal(t, []MediaNote{{TelegramMessageID: 281, Note: placeBusy}}, row.MediaNotes, "the post is busy")
				assert.Zero(t, files.gotten("v281"), "nothing of it fetched")
				assert.Regexp(t, gaveWayLine(row, "video"), logged.String(), "its log line says that it gave way")
				assert.InDelta(t, 0, waitedBeforeGivingWay(logged.String(), row, "video").Seconds(), 1, "after no wait to speak of")
				assert.InDelta(t, 9, tokensLeft(b, channel.ID), 0.01, "it is charged its message")
				assert.Equal(t, 1, heldSenderChatPlaces(), "the place is still its holder's")
			} else {
				watchedNotBusy(t, b, k, 281)
			}
			watchedNotBusy(t, b, k, 282)
			free()
			requireJobsFree(t, b)
		})
	}
}

// R2-1, what does not change: a post that holds its place and waits for a
// job slot does not give way. On a "2-CPU" sizing (one video job), the slot
// wait's deadline its default: a person's video elsewhere is being watched
// (its render held), holding the one job. A channel's post in a group takes
// the shared place at once and waits for the job. A member's video sticker
// then comes behind it in its conversation: the post goes on waiting, its
// place held, the sticker behind it, as before C1; it never asked to be
// told of a job behind it. Once the person's video ends, the post is
// watched, and the sticker after it.
func TestVideoPlace_APostWaitingForAJobSlotDoesNotGiveWay(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	hostSizedFor(t, 2)
	require.Equal(t, 1, cap(videoJobSlots), "2 CPUs: one video job")
	b, _, _, files := videoTurnBot(t)
	_ = captureInfoLocked(t)
	tools := standInVideoTools(t)
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	ctx := context.Background()
	p, m := &models.User{ID: 9961, Username: "p"}, &models.User{ID: 9962, Username: "m"}
	group := models.Chat{ID: -1009961, Type: models.ChatTypeSupergroup}
	channel := &models.Chat{ID: -1009962, Type: models.ChatTypeChannel, Title: "c"}
	k := chatKey(group.ID)
	for _, name := range []string{"v285", "v286", "s287"} {
		files.put(name, standInClip)
	}

	person := sendIn(ctx, b, videoIn(privateChatOf(p), p, 285))
	await(t, entered, "the person's video's render: the one job is theirs")
	post := sendIn(ctx, b, channelVideoIn(group, 0, channel, 286))
	require.Eventually(t, func() bool { return heldSenderChatPlaces() == 1 }, 10*time.Second, time.Millisecond, "the post has the shared place, and waits for a job")
	sticker := sendIn(ctx, b, stickerIn(group, 0, m, 287))
	requireQueued(t, b, k, 1)
	time.Sleep(500 * time.Millisecond)
	select {
	case <-post:
		t.Fatal("the post gave way while it waited for a job slot")
	default:
	}
	assert.Equal(t, 1, heldSenderChatPlaces(), "the post keeps its place")
	assert.Equal(t, 1, queuedVideoJobs(b, k), "the sticker waits behind it")
	assert.False(t, toldOfWaiters(b, k), "it never asked to be told of a job behind it: it did not wait for the place")
	assert.Zero(t, files.gotten("v286")+files.gotten("s287"), "nothing of the two is fetched yet")

	release()
	for _, d := range []<-chan struct{}{person, post, sticker} {
		await(t, d, "an update")
	}
	waitAllIdle(t, b)
	watchedNotBusy(t, b, chatKey(p.ID), 285)
	watchedNotBusy(t, b, k, 286)
	stickerSheetNoNote(t, rowOf(t, b, k, 287))
	requireJobsFree(t, b)
}

// R2-1, what does not change: a person's video does not give way. A
// conversation's job runs (the test holds it) while a person's video and
// then another member's queue for it; then the job is handed on, so the
// person's video takes the conversation over with a job behind it already.
// It takes its own place and is watched, as ever, and the other after it.
func TestVideoPlace_APersonsVideoWithAJobBehindItIsWatched(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	hostSizedFor(t, 2)
	b, _, _, files := videoTurnBot(t)
	_ = captureInfoLocked(t)
	_ = standInVideoTools(t)
	ctx := context.Background()
	group := models.Chat{ID: -1009964, Type: models.ChatTypeSupergroup}
	p, m := &models.User{ID: 9964, Username: "p"}, &models.User{ID: 9965, Username: "m"}
	k := chatKey(group.ID)
	files.put("v288", standInClip)
	files.put("v289", standInClip)

	require.NoError(t, b.takeConversationJob(ctx, k), "the conversation's job runs")
	first := sendIn(ctx, b, videoIn(group, p, 288))
	requireQueued(t, b, k, 1)
	second := sendIn(ctx, b, videoIn(group, m, 289))
	requireQueued(t, b, k, 2)
	b.handOnConversationJob(k)
	await(t, first, "the person's video's update")
	await(t, second, "the other member's video's update")
	waitAllIdle(t, b)
	watchedNotBusy(t, b, k, 288)
	watchedNotBusy(t, b, k, 289)
	requireJobsFree(t, b)
}

// R2-1, an album: its waiting item gives way to a job that comes to wait
// behind the album. On a "4-CPU" sizing (two video jobs), the slot wait's
// deadline 4 s: while an anonymous admin's video in one group is watched
// (its render held), holding the shared place, a channel's album in another
// group (a photo and two videos) has its first video item wait for the
// place. A member's video then comes in the album's group, behind the
// album, which holds the conversation's job: the waiting item gives way at
// once, its not-watched picture labelled busy, nothing fetched; the album's
// later video item is busy at once too, and costs no message; the album is
// answered; and the member's video is watched. The charges: the album's
// admission paid for its photo; the item that waited took its message, and
// keeps it; the later one nothing.
func TestVideoPlace_AnAlbumsWaitingItemGivesWayToAJobBehindTheAlbum(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const wait = 4 * time.Second
	hostSizedFor(t, 4)
	require.Equal(t, 2, cap(videoJobSlots), "4 CPUs: two video jobs")
	shortSlotWait(t, wait)
	b, _, _, files, tools := albumBot(t, 290)
	logged := captureInfoLocked(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 10, 10
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	ctx := context.Background()
	groupA := models.Chat{ID: -1009966, Type: models.ChatTypeSupergroup}
	groupB := models.Chat{ID: -1009967, Type: models.ChatTypeSupergroup}
	channel := &models.Chat{ID: -1009968, Type: models.ChatTypeChannel, Title: "c"}
	m := &models.User{ID: 9966, Username: "m"}
	k := chatKey(groupB.ID)
	for _, id := range []int{284, 291, 292, 293} {
		files.put(fmt.Sprintf("v%d", id), standInClip)
	}
	item := func(id int, m models.Message) *models.Update {
		u := albumIn(groupB, channelBot, id, m)
		u.Message.SenderChat = channel
		return u
	}
	first := sendIn(ctx, b, anonymousVideoIn(groupA, 284))
	await(t, entered, "the anonymous admin's video's render")

	for _, u := range []*models.Update{item(290, photoMedia(290, "and these?")),
		item(291, videoMedia(291, "", models.Video{Duration: 5})), item(292, videoMedia(292, "", models.Video{Duration: 5}))} {
		b.handleUpdate(ctx, nil, u)
	}
	require.Eventually(t, func() bool { return sharedPlaceWaiters() == 1 }, 10*time.Second, time.Millisecond, "the album's first video item waits for the shared place")
	require.True(t, toldOfWaiters(b, k), "and has asked to be told of a job behind its album")
	assert.InDelta(t, 8, tokensLeft(b, channel.ID), 0.01, "the admission, and the item that asked for its place")

	sent := time.Now()
	video := sendIn(ctx, b, videoIn(groupB, m, 293))
	await(t, video, "the member's video's update")
	waitAlbumsDone(t, b)
	assert.Less(t, time.Since(sent), wait/2, "the item gave way at once: the album was answered and the video behind it watched well before the item's deadline")
	row := albumRowOf(t, b, k, 291)
	assert.Equal(t, []int{290, 291, 292}, row.TelegramMessageIDs)
	assert.Equal(t, []string{"", placeBusy, placeBusy}, row.ImageLabels, "the waiting item gave way, and the next is busy at once")
	assert.Len(t, row.ImageFileIDs, 3, "every item has its picture")
	assert.Zero(t, files.gotten("v291")+files.gotten("v292"), "nothing of the album's videos fetched")
	assert.InDelta(t, 8, tokensLeft(b, channel.ID), 0.01, "the item that gave way keeps its charge; the one after it cost nothing")
	assert.Zero(t, sharedPlaceWaiters(), "no item waits any more")
	assert.Equal(t, 1, heldSenderChatPlaces(), "the holder elsewhere still holds the place")
	watchedNotBusy(t, b, k, 293)
	assert.Regexp(t, gaveWayLog(fmt.Sprintf("video item 291 of album row %d in chat %v", row.ID, k), "video"), logged.String(), "the item's log line says that it gave way")
	assert.Contains(t, logged.String(), fmt.Sprintf("video item 292 of album row %d in chat %v not watched: an earlier item of its album was not watched, as the bot was busy", row.ID, k))

	release()
	await(t, first, "the anonymous admin's update")
	waitAlbumsDone(t, b)
	watchedNotBusy(t, b, chatKey(groupA.ID), 284)
	requireJobsFree(t, b)
}

// R2-1, no stale signal. The slot wait's deadline its default; the shared
// place is held (by the test, as another group's post would hold it). In a
// group a channel's post waits for the place; a second post comes behind
// it, and the first gives way. The second takes the conversation over from
// the one that gave way, with nobody behind it: it waits, having asked
// anew (what told the first tells it nothing), and is watched once the
// place is freed. Then, the conversation's queue empty and the place held
// again, the group's next post waits again too, and is watched in its turn.
func TestVideoPlace_APostWaitsAgainOnceNoJobWaitsBehindIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	hostSizedFor(t, 2)
	freshVideoPlaces(t) // the test holds the place itself: a failure leaves it held in no later test
	b, _, _, files := videoTurnBot(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 10, 10
	_ = captureInfoLocked(t)
	_ = standInVideoTools(t)
	ctx := context.Background()
	group := models.Chat{ID: -1009971, Type: models.ChatTypeSupergroup}
	channel := &models.Chat{ID: -1009972, Type: models.ChatTypeChannel, Title: "c"}
	k := chatKey(group.ID)
	for _, id := range []int{295, 296, 297} {
		files.put(fmt.Sprintf("v%d", id), standInClip)
	}
	stillWaits := func(post <-chan struct{}, what string) {
		t.Helper()
		require.Eventually(t, func() bool { return sharedPlaceWaiters() == 1 }, 10*time.Second, time.Millisecond, "%s waits for the shared place", what)
		time.Sleep(400 * time.Millisecond)
		select {
		case <-post:
			t.Fatalf("%s did not wait: nobody waits behind it", what)
		default:
		}
		assert.Equal(t, 1, sharedPlaceWaiters(), "%s still waits", what)
		assert.True(t, toldOfWaiters(b, k), "%s asked to be told of a job behind it", what)
	}

	free, err := takeSharedPlace(ctx, nil)
	require.NoError(t, err)
	first := sendIn(ctx, b, channelVideoIn(group, 0, channel, 295))
	require.Eventually(t, func() bool { return sharedPlaceWaiters() == 1 }, 10*time.Second, time.Millisecond, "the first post waits for the shared place")
	second := sendIn(ctx, b, anonymousVideoIn(group, 296))
	await(t, first, "the first post's update: it gave way to the second")
	assert.Equal(t, []MediaNote{{TelegramMessageID: 295, Note: placeBusy}}, rowOf(t, b, k, 295).MediaNotes, "the first post is busy")
	stillWaits(second, "the post that took the conversation over from the one that gave way")
	free()
	await(t, second, "the second post's update")
	waitAllIdle(t, b)
	watchedNotBusy(t, b, k, 296)
	require.Equal(t, -1, queuedVideoJobs(b, k), "the conversation's queue is empty: no job of it runs")

	free, err = takeSharedPlace(ctx, nil)
	require.NoError(t, err)
	third := sendIn(ctx, b, channelVideoIn(group, 0, channel, 297))
	stillWaits(third, "the conversation's next post")
	free()
	await(t, third, "the third post's update")
	waitAllIdle(t, b)
	watchedNotBusy(t, b, k, 297)
	requireJobsFree(t, b)
}

// jobAndWaiter makes conversation k's video job in b run with one job
// waiting behind it (the test holds both, as two videos of that
// conversation would), and returns what ends the two.
func jobAndWaiter(t *testing.T, b *Bot, k convKey) (end func()) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, b.takeConversationJob(ctx, k))
	waiter := waiterBehindIn(t, b, k, 1)
	return func() {
		b.handOnConversationJob(k)
		await(t, waiter, "the waiter's turn")
		b.handOnConversationJob(k)
	}
}

// waiterBehindIn queues one more job for conversation k's video job in b,
// which runs, and returns what is closed once the job is its own: n jobs
// wait for it then.
func waiterBehindIn(t *testing.T, b *Bot, k convKey, n int) <-chan struct{} {
	t.Helper()
	got := make(chan struct{})
	go func() {
		defer close(got)
		_ = b.takeConversationJob(context.Background(), k)
	}()
	requireQueued(t, b, k, n)
	return got
}

// R2-1: only a job that waits behind it in its own conversation, in its own
// bot, makes a waiting post give way. Two bots of the process are both in a
// group; the shared place is held (by the test). In the first bot another
// conversation's job runs with a job waiting behind it, and so does the
// group's own conversation's in the second bot: both there already as a
// channel's post in the group reaches the place in the first bot. It waits.
// Then one more job comes to wait in each of those two queues: it still
// waits. Once the place is freed it is watched.
func TestVideoPlace_OnlyAJobBehindItInItsOwnConversationMakesAPostGiveWay(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	hostSizedFor(t, 2)
	freshVideoPlaces(t) // the test holds the place itself: a failure leaves it held in no later test
	b1, _, _, files := videoTurnBot(t)
	b2, _, _, _ := videoTurnBot(t)
	_ = captureInfoLocked(t)
	_ = standInVideoTools(t)
	ctx := context.Background()
	group := models.Chat{ID: -1009974, Type: models.ChatTypeSupergroup}
	channel := &models.Chat{ID: -1009975, Type: models.ChatTypeChannel, Title: "c"}
	k, other := chatKey(group.ID), chatKey(-1009976)
	files.put("v298", standInClip)

	free, err := takeSharedPlace(ctx, nil)
	require.NoError(t, err)
	endOther := jobAndWaiter(t, b1, other) // another conversation of the post's bot
	endTwin := jobAndWaiter(t, b2, k)      // the same chat's conversation in the other bot
	post := sendIn(ctx, b1, channelVideoIn(group, 0, channel, 298))
	stillWaits := func(why string) {
		t.Helper()
		require.Eventually(t, func() bool { return sharedPlaceWaiters() == 1 }, 10*time.Second, time.Millisecond, "the post waits for the shared place")
		time.Sleep(300 * time.Millisecond)
		select {
		case <-post:
			t.Fatalf("the post gave way: %s", why)
		default:
		}
		assert.Equal(t, 1, sharedPlaceWaiters(), "the post still waits: %s", why)
	}
	stillWaits("jobs wait in another conversation of its bot's and in the other bot's conversation of its chat, behind none of its own")
	moreOther := waiterBehindIn(t, b1, other, 2)
	moreTwin := waiterBehindIn(t, b2, k, 2)
	stillWaits("one more job came to wait in each of those")

	free()
	await(t, post, "the post's update")
	waitAllIdle(t, b1)
	watchedNotBusy(t, b1, k, 298)
	endOther()
	await(t, moreOther, "the later waiter's turn in the other conversation")
	b1.handOnConversationJob(other)
	endTwin()
	await(t, moreTwin, "the later waiter's turn in the other bot")
	b2.handOnConversationJob(k)
	requireJobsFree(t, b1)
	requireJobsFree(t, b2)
}

// R2-1, the line alone: a post asks who waits behind it only once it found
// every shared place taken, and with the line's lock not held; and a place
// freed in that moment it takes, whoever waits behind. The place is held;
// a post's asking frees it (which takes the line's lock) and answers that a
// job waits behind it already: the post takes the place at once all the
// same. A post that finds the place free never asks.
func TestVideoPlace_APlaceFreedWhileAPostAsksWhoWaitsBehindItIsItsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshVideoPlaces(t)
	logged := captureErrorsLocked(t)
	ctx := context.Background()
	never := func() <-chan struct{} {
		t.Error("a post that found the place free asked who waits behind it")
		return nil
	}
	free, err := takeSharedPlaceAsking(ctx, nil, never)
	require.NoError(t, err, "the place is free: taken at once")

	asked := 0
	got := make(chan func(), 1)
	go func() {
		mine, err := takeSharedPlaceAsking(ctx, nil, func() <-chan struct{} {
			asked++
			free() // the holder ends just now: this takes the line's lock
			behind := make(chan struct{})
			close(behind) // and a job waits behind the post already
			return behind
		})
		if err != nil {
			mine = nil
		}
		got <- mine
	}()
	mine := await(t, got, "the post that asked as the place was freed")
	require.NotNil(t, mine, "it took the place that was freed meanwhile, whoever waits behind it")
	assert.Equal(t, 1, asked, "it asked once")
	assert.Equal(t, 1, heldSenderChatPlaces(), "held once")
	assert.Zero(t, sharedPlaceWaiters(), "and it does not stand in the queue")
	mine()
	assert.Zero(t, heldSenderChatPlaces(), "freed: no place is lost")
	assert.Empty(t, logged.String(), "no free was refused")
}

// Batch C2 round 2, R2-3 (the scoped review's finding 5, its probe P3):
// README's clause (a) under "One place in line per person", both halves.
// Only a video or video sticker that comes to wait for its conversation's
// video job makes a waiting post give way. On a "4-CPU" sizing, while a
// group's post elsewhere holds the shared place (its render held), a
// channel's post in group B waits for it; then a member of group B sends:
//   - a 60 MB video with no quality, or one longer than
//     max_duration_seconds: never asked for, it does not wait for the
//     conversation's job, and the post still waits, and is then watched;
//   - a 60 MB video with a 12 MB quality: asked for (HC2-22), it waits
//     behind the post, which gives way; it is watched from the quality;
//   - an album whose only video is too large: the album waits for the
//     conversation's job, and the post gives way.
func TestVideoPlace_OnlyAVideoThatComesToWaitForItsConversationsJobMakesAPostGiveWay(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	m := &models.User{ID: 9786, Username: "m"}
	groupA := models.Chat{ID: -1009786, Type: models.ChatTypeSupergroup}
	groupB := models.Chat{ID: -1009787, Type: models.ChatTypeSupergroup}
	channel := &models.Chat{ID: -1009788, Type: models.ChatTypeChannel, Title: "c"}
	for _, c := range []struct {
		name     string
		behind   func(b *Bot) []*models.Update
		album    bool
		givesWay bool
	}{
		{"too large, no quality", func(*Bot) []*models.Update {
			u := videoIn(groupB, m, 262)
			u.Message.Video.FileSize = 60 << 20
			return []*models.Update{u}
		}, false, false},
		{"too long", func(b *Bot) []*models.Update {
			u := videoIn(groupB, m, 262)
			u.Message.Video.Duration = b.video.MaxDurationSeconds + 1
			return []*models.Update{u}
		}, false, false},
		{"60 MB with a 12 MB quality", func(*Bot) []*models.Update {
			u := videoIn(groupB, m, 262)
			u.Message.Video.FileSize, u.Message.Video.Qualities = 60<<20, []models.VideoQuality{quality("q262", 12<<20)}
			return []*models.Update{u}
		}, false, true},
		{"an album whose only video is too large", func(*Bot) []*models.Update {
			return []*models.Update{
				albumIn(groupB, m, 262, videoMedia(262, "and this?", models.Video{Duration: 5, FileSize: 60 << 20})),
				albumIn(groupB, m, 263, photoMedia(263, "")),
			}
		}, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			hostSizedFor(t, 4)
			b, _, _, files, tools := albumBot(t, 263)
			b.config.MessagePerHour, b.config.MessagePerDay = 10, 10
			hold, entered, release := blockOnce(t)
			tools.inRender = hold
			for _, name := range []string{"v260", "v261", "v262", "q262"} {
				files.put(name, standInClip)
			}
			files.size["q262"] = 12 << 20
			ctx := context.Background()

			holder := sendIn(ctx, b, anonymousVideoIn(groupA, 260))
			await(t, entered, "the holder's render, elsewhere")
			post := sendIn(ctx, b, channelVideoIn(groupB, 0, channel, 261))
			require.Eventually(t, func() bool { return sharedPlaceWaiters() == 1 }, 10*time.Second, time.Millisecond, "the post waits for the shared place")
			require.True(t, toldOfWaiters(b, chatKey(groupB.ID)))

			var behind []<-chan struct{}
			for _, u := range c.behind(b) {
				behind = append(behind, sendIn(ctx, b, u))
				time.Sleep(20 * time.Millisecond)
			}
			postDone := false
			if c.givesWay {
				await(t, post, "the post's update: it gave way")
				postDone = true
			} else {
				for _, d := range behind {
					await(t, d, "the member's update")
				}
				time.Sleep(300 * time.Millisecond)
				select {
				case <-post:
					postDone = true
				default:
				}
			}
			assert.Equal(t, c.givesWay, postDone, "the post gives way")
			if !c.givesWay {
				assert.Equal(t, 1, sharedPlaceWaiters(), "it still waits")
			}

			release()
			await(t, holder, "the holder's update")
			if !postDone {
				await(t, post, "the post's update")
			}
			for _, d := range behind {
				await(t, d, "the member's update")
			}
			waitAllIdle(t, b)
			postRow := rowOf(t, b, chatKey(groupB.ID), 261)
			if c.givesWay {
				assert.Equal(t, []MediaNote{{TelegramMessageID: 261, Note: placeBusy}}, postRow.MediaNotes, "busy: it gave way")
			} else {
				oneSheetNoNote(t, postRow)
			}
			if c.name == "60 MB with a 12 MB quality" {
				assert.Equal(t, 1, files.gotten("q262"), "the member's video is watched from its quality")
				assert.Zero(t, files.gotten("v262"))
				oneSheetNoNote(t, rowOf(t, b, chatKey(groupB.ID), 262))
			}
			if c.album {
				assert.Len(t, albumRowOf(t, b, chatKey(groupB.ID), 262).ImageLabels, 2, "the album is recorded")
			}
			requireJobsFree(t, b)
		})
	}
}
