package main

// HC2-21: a live photo is answered as a still. The Bot API sets a message's
// photo too when it carries a live photo ("for backward compatibility"), so
// the bot, which reads Message.LivePhoto nowhere, takes it as the photo it
// also is: alone, and as an album's item beside a photo or a video. Its
// still is uploaded and answered; its motion, a short video of a file of its
// own, is never fetched, and takes no video job, place or slot. Watching the
// motion too stays the owner's choice (OWN-6).

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// livePhotoMedia is a live photo with caption: its still, of file "p<id>",
// set as the message's photo too, as Telegram sets it, and its motion, a
// 3-second video of file "lv<id>".
func livePhotoMedia(id int, caption string) models.Message {
	m := photoMedia(id, caption)
	m.LivePhoto = &models.LivePhoto{Photo: m.Photo, FileID: fmt.Sprintf("lv%d", id), FileUniqueID: fmt.Sprintf("ulv%d", id),
		Width: 1, Height: 1, Duration: 3, MimeType: "video/mp4", FileSize: len(standInClip)}
	return m
}

// A live photo sent on its own, in the owner's private chat and in a
// Business chat, is answered as a photo: its still uploaded and read by the
// model with its caption, no label and no note. Its motion's file is never
// asked for; while its still uploads, no video job, place or slot is held,
// and nothing is probed or rendered.
func TestLivePhoto_ALivePhotoIsAnsweredFromItsStill(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, shop := range []bool{false, true} {
		t.Run(fmt.Sprintf("a Business chat %v", shop), func(t *testing.T) {
			b, stub, _, files, tools := albumBot(t, 40)
			files.put("lv40", standInClip)
			started, release := stub.holdUploads(t)
			u := albumOf(shop, 40, livePhotoMedia(40, "what moves here?"))
			k := chatKey(ownerChat)
			if shop {
				u.BusinessMessage.MediaGroupID, k = "", shopChat
			} else {
				u.Message.MediaGroupID = ""
			}

			done := sendIn(context.Background(), b, u)
			await(t, started, "its still's upload")
			requireJobsFree(t, b)
			release()
			await(t, done, "its update")
			require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond, "it is answered")
			waitAllIdle(t, b)

			row := rowOf(t, b, k, 40)
			require.Len(t, row.ImageFileIDs, 1, "its still, as a photo's upload")
			assert.Equal(t, "what moves here?", row.Text)
			assert.Nil(t, row.ImageLabels, "no label")
			assert.Nil(t, row.MediaNotes, "no note")
			assert.True(t, requestHas(t, stub, 0, row.ImageFileIDs[0]), "the model reads its still")
			assert.True(t, requestHas(t, stub, 0, "what moves here?"))
			assert.Equal(t, 1, files.gotten("p40"))
			assert.Zero(t, files.gotten("lv40"), "its motion is never asked for")
			assert.Zero(t, tools.probes.Load(), "nothing is probed")
			assert.Zero(t, tools.renders.Load(), "nothing is rendered")
			assert.Empty(t, liveVideos(t, b, k), "no video is kept")
			requireJobsFree(t, b)
		})
	}
}

// A live photo in an album beside a photo: the album is answered as one of
// two photos, the live photo's caption kept on its item; no label, its
// motion never asked for, and no video job, place or slot held while the
// album's photos upload.
func TestLivePhoto_ALivePhotoInAnAlbumBesideAPhotoIsAPhoto(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files, tools := albumBot(t, 30, 31)
	files.put("lv31", standInClip)
	started, release := stub.holdUploads(t)

	b.handleUpdate(context.Background(), nil, albumOf(true, 30, photoMedia(30, "")))
	b.handleUpdate(context.Background(), nil, albumOf(true, 31, livePhotoMedia(31, "the LIVE one")))
	await(t, started, "the album's uploads")
	requireJobsFree(t, b)
	release()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond, "the album is answered")
	waitAlbumsDone(t, b)

	row := albumRowOf(t, b, shopChat, 31)
	assert.Equal(t, []int{30, 31}, row.TelegramMessageIDs)
	assert.Len(t, row.ImageFileIDs, 2, "two photos' uploads")
	assert.Nil(t, row.ImageLabels, "an album of photos alone has no labels")
	assert.Equal(t, "the LIVE one", row.Text)
	assert.Equal(t, 31, row.TelegramMessageID)
	assert.Zero(t, files.gotten("lv31"), "its motion is never asked for")
	assert.Zero(t, tools.probes.Load())
	assert.Empty(t, liveVideos(t, b, shopChat))
	assert.True(t, requestHas(t, stub, 0, "the LIVE one"))
	requireJobsFree(t, b)
}

// A live photo in an album beside a video: the live photo is the album's
// photo, its picture its still with no label; the video is watched, its
// sheet labelled, the album's one video; the live photo's motion is never
// asked for, and the one probe and the one render are the video's.
func TestLivePhoto_ALivePhotoInAnAlbumBesideAVideoIsItsPhoto(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files, tools := albumBot(t, 30)
	files.put("lv30", standInClip)
	files.put("v31", standInClip)

	sendAlbum(t, b, stub,
		albumOf(true, 30, livePhotoMedia(30, "the LIVE one and a clip")),
		albumOf(true, 31, videoMedia(31, "", models.Video{Duration: 5})))

	row := albumRowOf(t, b, shopChat, 30)
	assert.Equal(t, []int{30, 31}, row.TelegramMessageIDs)
	require.Len(t, row.ImageFileIDs, 2)
	assert.Equal(t, []string{"", standInLabel(b, "v1")}, row.ImageLabels, "the still has no label; the video's sheet has its own")
	assert.Equal(t, "the LIVE one and a clip", row.Text)
	assert.Zero(t, files.gotten("lv30"), "its motion is never asked for")
	assert.Equal(t, 1, files.gotten("v31"))
	assert.EqualValues(t, 1, tools.probes.Load(), "the video's probe alone")
	assert.EqualValues(t, 1, tools.renders.Load(), "the video's render alone")
	videos := liveVideos(t, b, shopChat)
	require.Len(t, videos, 1, "the album's one video")
	assert.Equal(t, 31, videos[0].TelegramMessageID)
	requireJobsFree(t, b)
}
