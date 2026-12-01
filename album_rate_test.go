package main

// Video Task 6 r2, R (decision 1 of 2026-11-26; blind Task 6 #1): every
// video item of an album is one message to its sender's limits, as a
// single video is. The album's own admission, as its first item arrives,
// pays for its photos, or, with none, for its first video item; each other
// video item takes its message, in item order, just before it is prepared.
// One over the limit is not watched, nor its file asked for: it gets its
// not-watched picture, labelled "rate limit reached", and its sender is
// neither banned nor told. An item a deletion took before its turn costs
// nothing. A single video still costs one message.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rateLimitedLabel is the label of a seconds-long video item, of a size
// Telegram did not give, over its sender's rate limit.
func rateLimitedLabel(seconds int) string {
	return "[Video " + videoDuration(float64(seconds)) + ": not watched — rate limit reached]"
}

// R: an album of N videos takes N messages, and one of a photo and N
// videos 1 + N: under a limit that holds them all, every video is watched
// and the limit holds what is left; under a smaller one, the items past it,
// in item order, are pictured with the rate-limit label, never fetched, and
// the sender is told nothing.
func TestAlbum_EachVideoItemIsAMessageToTheRateLimit(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		photo                  bool
		videos, limit, watched int
		left                   int
	}{
		{false, 3, 4, 3, 1}, {false, 3, 3, 3, 0}, {false, 3, 2, 2, 0},
		{true, 2, 4, 2, 1}, {true, 2, 3, 2, 0}, {true, 2, 2, 1, 0},
	} {
		t.Run(fmt.Sprintf("photo %v, %d videos, a limit of %d", c.photo, c.videos, c.limit), func(t *testing.T) {
			b, stub, tg, files, tools := albumBot(t, 30)
			b.config.MessagePerHour, b.config.MessagePerDay = c.limit, c.limit
			var updates []*models.Update
			var want []string
			if c.photo {
				updates = append(updates, albumOf(false, 30, photoMedia(30, "")))
				want = append(want, "")
			}
			for i := range c.videos {
				id := 31 + i
				files.put(fmt.Sprintf("v%d", id), standInClip)
				updates = append(updates, albumOf(false, id, videoMedia(id, "", models.Video{Duration: 5})))
				if i < c.watched {
					want = append(want, standInLabel(b, fmt.Sprintf("v%d", i+1)))
				} else {
					want = append(want, rateLimitedLabel(5))
				}
			}
			sendAlbum(t, b, stub, updates...)

			row := albumRowOf(t, b, chatKey(ownerChat), 31)
			assert.Equal(t, want, row.ImageLabels, "in item order: those within the limit watched, the rest pictured")
			assert.Len(t, row.ImageFileIDs, len(want), "every item has its picture")
			for i := range c.videos {
				assert.Equal(t, min(1, max(0, c.watched-i)), files.gotten(fmt.Sprintf("v%d", 31+i)), "item %d fetched only when watched", 31+i)
			}
			assert.EqualValues(t, c.watched, tools.probes.Load())
			assert.Len(t, liveVideos(t, b, chatKey(ownerChat)), c.watched)
			assert.InDelta(t, float64(c.left), tokensLeft(b, owner.ID), 0.01, "the album took one message for each video, and one for its photos")
			assert.Equal(t, []string{"Open the Farm tab."}, sentTexts(tg.sent), "no rate-limit notice")
			requireJobsFree(t, b)
		})
	}
	// Scoped Task 6 r3 F1 (round 4): an item Telegram says is too large is
	// never asked for, but it goes on (its picture, its label), so as the
	// album's first video item it uses up what the admission paid for, and
	// the video after it takes a message of its own: [too large, video]
	// costs 2, the admission and one, as [video, too large] does.
	tooLarge := videoNote("video", 5, 30<<20, videoTooLarge)
	for _, c := range []struct {
		name  string
		large int // the item Telegram says is too large
		want  []string
	}{
		{"too large, then a video", 0, []string{tooLarge, "watched v1"}},
		{"a video, then one too large", 1, []string{"watched v1", tooLarge}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, stub, tg, files, tools := albumBot(t)
			b.config.MessagePerHour, b.config.MessagePerDay = 4, 4
			var updates []*models.Update
			for i := range 2 {
				id := 31 + i
				v := models.Video{Duration: 5}
				if i == c.large {
					v.FileSize = 30 << 20
				}
				files.put(fmt.Sprintf("v%d", id), standInClip)
				updates = append(updates, albumOf(false, id, videoMedia(id, "", v)))
			}
			sendAlbum(t, b, stub, updates...)

			row := albumRowOf(t, b, chatKey(ownerChat), 31)
			want := make([]string, 0, len(c.want))
			for _, label := range c.want {
				if label == "watched v1" {
					label = standInLabel(b, "v1") // its lookups' end is b's to say
				}
				want = append(want, label)
			}
			assert.Equal(t, want, row.ImageLabels)
			assert.Len(t, row.ImageFileIDs, 2, "every item has its picture")
			assert.Zero(t, files.gotten(fmt.Sprintf("v%d", 31+c.large)), "the too-large item is never fetched")
			assert.EqualValues(t, 1, tools.probes.Load())
			assert.InDelta(t, 2.0, tokensLeft(b, owner.ID), 0.01, "the admission and one message: 2 of 4 taken")
			assert.Equal(t, []string{"Open the Farm tab."}, sentTexts(tg.sent), "no rate-limit notice")
			requireJobsFree(t, b)
		})
	}
}

// R: a video item over the limit is pictured (its placeholder: it has no
// preview frame) and never fetched; its sender is not banned and not told,
// so an hour on, when the hour's message is back, the next video is
// watched (a ban, of temp_ban_duration, would hold it a day).
func TestAlbum_AVideoItemOverTheLimitIsNeitherBannedNorTold(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, tg, files, _ := albumBot(t, 30)
	b.config.MessagePerHour, b.config.MessagePerDay, b.config.TempBanDuration = 1, 10, "24h"
	files.put("v31", standInClip)
	files.put("v40", standInClip)

	sendAlbum(t, b, stub, albumOf(false, 30, photoMedia(30, "")), albumOf(false, 31, videoMedia(31, "", models.Video{Duration: 5})))

	row := albumRowOf(t, b, chatKey(ownerChat), 31)
	assert.Equal(t, []string{"", rateLimitedLabel(5)}, row.ImageLabels)
	assert.Len(t, row.ImageFileIDs, 2)
	assert.Zero(t, files.gotten("v31"), "never fetched")
	assert.True(t, uploadedWith(stub, placeholderJPEG()), "its not-watched picture")
	b.userLimitersMu.Lock()
	banUntil := b.userLimiters[owner.ID].banUntil
	b.userLimitersMu.Unlock()
	assert.True(t, banUntil.IsZero(), "no ban")
	assert.Equal(t, []string{"Open the Farm tab."}, sentTexts(tg.sent), "no notice")

	b.clock.(*MockClock).Jump(time.Hour + time.Second)
	b.handleUpdate(context.Background(), nil, privateVideo(40, "", models.Video{Duration: 5}))
	waitAllIdle(t, b)
	assert.Equal(t, 1, files.gotten("v40"), "the next hour's video is watched")
	requireJobsFree(t, b)
}

// Blind Task 6 P2, inverted: ten video items under a limit of one message
// an hour are one watch (the first, the album's own admission) and nine
// pictures: one probe, one render, one video kept, ten uploads; and the
// sender's single video after them is refused, its limit spent.
func TestAlbum_TenVideosUnderALimitOfOneAreOneWatchAndNinePictures(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files, tools := albumBot(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 1, 1
	var updates []*models.Update
	want := []string{standInLabel(b, "v1")}
	for i := range 10 {
		id := 40 + i
		files.put(fmt.Sprintf("v%d", id), standInClip)
		updates = append(updates, albumOf(true, id, videoMedia(id, "", models.Video{Duration: 5})))
		if i > 0 {
			want = append(want, rateLimitedLabel(5))
		}
	}
	sendAlbum(t, b, stub, updates...)

	assert.EqualValues(t, 1, tools.probes.Load())
	assert.EqualValues(t, 1, tools.renders.Load())
	assert.Len(t, liveVideos(t, b, shopChat), 1)
	assert.Equal(t, 10, stub.uploadCount(), "a picture for every item")
	assert.Equal(t, want, albumRowOf(t, b, shopChat, 40).ImageLabels)
	for i := 1; i < 10; i++ {
		assert.Zero(t, files.gotten(fmt.Sprintf("v%d", 40+i)), "item %d is never fetched", 40+i)
	}
	files.put("v60", standInClip)
	b.handleUpdate(context.Background(), nil, shopVideo(60, "one more", models.Video{Duration: 5}))
	waitAllIdle(t, b)
	assert.Zero(t, files.gotten("v60"), "a single video, a message of its own, is refused once the limit is spent")
	requireJobsFree(t, b)
}

// R, the exemption kept: an item a deletion took before its turn among the
// album's video items costs no message, as a message a deletion took
// before it arrived costs none: under a limit of two, an album of three
// videos whose second is deleted while the first renders has its third
// watched.
func TestAlbum_AVideoItemDeletedBeforeItsTurnCostsNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files, tools := albumBot(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 2, 2
	for _, id := range []int{31, 32, 33} {
		files.put(fmt.Sprintf("v%d", id), standInClip)
	}
	hook, entered, release := blockOnce(t)
	tools.inRender = hook
	for _, id := range []int{31, 32, 33} {
		b.handleUpdate(context.Background(), nil, albumOf(true, id, videoMedia(id, "", models.Video{Duration: 5})))
	}
	await(t, entered, "the first item's render")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 32))
	release()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond, "the album is answered")
	waitAlbumsDone(t, b)

	row := albumRowOf(t, b, shopChat, 31)
	assert.Equal(t, []int{31, 33}, row.TelegramMessageIDs)
	assert.Equal(t, []string{standInLabel(b, "v1"), standInLabel(b, "v2")}, row.ImageLabels, "the third is watched")
	assert.Zero(t, files.gotten("v32"))
	assert.Equal(t, 1, files.gotten("v33"))
	requireJobsFree(t, b)
}

// Round 3, P (scoped Task 6 r2 F5): what the album's own admission paid
// for, its first video item as it has no photo, goes to the first video
// item that goes on, so an album of [deleted, video] costs one message.
// Under a limit of two, an album of two videos whose first is deleted
// while the album waits for its conversation's video job has its second
// watched on the admission's message: one is left.
func TestAlbum_AFirstVideoItemDeletedBeforeItsTurnLeavesWhatItsAdmissionPaidToTheNext(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files, _ := albumBot(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 2, 2
	files.put("v31", standInClip)
	files.put("v32", standInClip)
	require.NoError(t, b.takeConversationJob(context.Background(), shopChat)) // an earlier video of the conversation's runs
	for _, id := range []int{31, 32} {
		b.handleUpdate(context.Background(), nil, albumOf(true, id, videoMedia(id, "", models.Video{Duration: 5})))
	}
	require.Eventually(t, func() bool {
		b.videoJobsMu.Lock()
		defer b.videoJobsMu.Unlock()
		q := b.videoJobs[shopChat]
		return q != nil && len(q.waiting) == 1
	}, 10*time.Second, 5*time.Millisecond, "the album waits for its conversation's video job")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 31))
	b.handOnConversationJob(shopChat)
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond, "the album is answered")
	waitAlbumsDone(t, b)

	row := albumRowOf(t, b, shopChat, 32)
	assert.Equal(t, []int{32}, row.TelegramMessageIDs)
	assert.Equal(t, []string{standInLabel(b, "v1")}, row.ImageLabels, "the second is watched")
	assert.Zero(t, files.gotten("v31"))
	assert.Equal(t, 1, files.gotten("v32"))
	assert.InDelta(t, 1.0, tokensLeft(b, customer.ID), 0.01, "the album cost its admission's one message")
	requireJobsFree(t, b)
}

// R: a single video's cost is as it was, one message: under a limit of two,
// it is watched, and one message is left.
func TestVideo_ASingleVideoIsStillOneMessage(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, files, _ := albumBot(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 2, 2
	files.put("v40", standInClip)
	b.handleUpdate(context.Background(), nil, privateVideo(40, "", models.Video{Duration: 5}))
	waitAllIdle(t, b)

	assert.Equal(t, []string{standInLabel(b, "v1")}, rowOf(t, b, chatKey(ownerChat), 40).ImageLabels, "watched")
	assert.InDelta(t, 1.0, tokensLeft(b, owner.ID), 0.01, "one message taken")
	requireJobsFree(t, b)
}

// channelAlbumItem is item id of album "gP" that channel ch posts in the
// group, a video of file "v<id>".
func channelAlbumItem(ch *models.Chat, id int) *models.Update {
	v := models.Video{Duration: 5, FileID: fmt.Sprintf("v%d", id)}
	return &models.Update{Message: &models.Message{ID: id, MediaGroupID: "gP",
		Chat: models.Chat{ID: groupChatID, Type: models.ChatTypeSupergroup}, From: channelBot, SenderChat: ch, Video: &v}}
}

// postersTokensLeft is how many messages the channel posters of chat
// chatID may still send this hour, together.
func postersTokensLeft(b *Bot, chatID int64) float64 {
	b.userLimitersMu.Lock()
	defer b.userLimitersMu.Unlock()
	return b.posterLimiterLocked(chatID).msgs.hourlyLimiter.TokensAt(b.clock.Now())
}

// Scoped Task 6 r2 SR1 (R, a channel poster's path; round 3, T): a video
// item a channel posts in an album takes its message from the channel's
// own limits and from the chat's posters' shared ones, both or neither, as
// an edit's take does, by the channel's own key, never the item's From
// (Channel_Bot). Channel B spends two of the group's three shared
// messages; channel A's album of two videos is admitted on A's own and the
// last shared one; its second item finds A's own free but the shared
// spent, so it takes neither and is pictured "rate limit reached", never
// fetched. A is not banned, and nobody is told.
func TestAlbum_AChannelsVideoItemTakesFromItsOwnAndThePostersSharedLimits(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, tg, files, _ := albumBot(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 3, 3
	for range 2 {
		require.True(t, b.editToken(limitKey{user: channelB.ID, posterChat: groupChatID}))
	}
	require.InDelta(t, 1.0, postersTokensLeft(b, groupChatID), 0.01)
	files.put("v61", standInClip)
	files.put("v62", standInClip)
	sendAlbum(t, b, stub, channelAlbumItem(channelA, 61), channelAlbumItem(channelA, 62))

	row := albumRowOf(t, b, chatKey(groupChatID), 61)
	assert.Equal(t, []string{standInLabel(b, "v1"), rateLimitedLabel(5)}, row.ImageLabels)
	assert.Equal(t, 1, files.gotten("v61"))
	assert.Zero(t, files.gotten("v62"), "the second item is never fetched")
	assert.InDelta(t, 2.0, tokensLeft(b, channelA.ID), 0.01, "A's own: the admission's alone, the refused item's given back")
	assert.InDelta(t, 0.0, postersTokensLeft(b, groupChatID), 0.01)
	b.userLimitersMu.Lock()
	ban := b.userLimiters[channelA.ID].banUntil
	b.userLimitersMu.Unlock()
	assert.True(t, ban.IsZero(), "no ban")
	assert.Equal(t, []string{"Open the Farm tab."}, sentTexts(tg.sent), "no notice")
	requireJobsFree(t, b)
}
