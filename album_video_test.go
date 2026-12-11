package main

// Video Task 6, A1-A4 and A6: albums with videos, with the bot's video
// feature on. An album buffers its photos and its videos, GIFs and video
// files, and is one message to the rate limit; it holds its conversation's
// video job until its record write ended, and its video items are prepared
// one at a time, in item order, each as a single video is, its own message
// the item throughout. Every video item gets a picture (decision 1): its
// sheet, labelled as a single video's is, when it is watched; else its
// preview frame (Telegram's thumbnail), or the bot's placeholder without
// one, labelled with what a single video's note would say. With video off,
// nothing changes. The probe and the render are stood in for
// (standInVideoTools).

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// albumOf is item id of an album "g6" of the owner's in their private chat,
// or, with shop, of the customer's in the Business chat, as m sets its
// media and caption.
func albumOf(shop bool, id int, m models.Message) *models.Update {
	m.ID, m.MediaGroupID = id, "g6"
	if shop {
		m.Chat, m.From, m.BusinessConnectionID = models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, customer, "bc1"
		return &models.Update{BusinessMessage: &m}
	}
	m.Chat, m.From = models.Chat{ID: ownerChat, Type: models.ChatTypePrivate}, owner
	return &models.Update{Message: &m}
}

// photoMedia is a photo of file "p<id>", with caption.
func photoMedia(id int, caption string) models.Message {
	return models.Message{Caption: caption, Photo: []models.PhotoSize{{FileID: fmt.Sprintf("p%d", id), Width: 1, Height: 1}}}
}

// videoMedia is video v of file "v<id>", with caption.
func videoMedia(id int, caption string, v models.Video) models.Message {
	v.FileID = fmt.Sprintf("v%d", id)
	return models.Message{Caption: caption, Video: &v}
}

// albumBot is videoTurnBot for albums: its rate limit lets the tests' many
// messages through, its probe and render are stood in for, and the photos
// p<id> of ids are served.
func albumBot(t *testing.T, ids ...int) (*Bot, *anthropicStub, telegramRecord, *videoFiles, *standInTools) {
	t.Helper()
	b, stub, tg, files := videoTurnBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	tools := standInVideoTools(t)
	for _, id := range ids {
		files.put(fmt.Sprintf("p%d", id), []byte{0xFF, 0xD8, 0xFF, 0xD9, byte(id)})
	}
	return b, stub, tg, files, tools
}

// sendAlbum sends updates, an album's items, and waits for its answer.
func sendAlbum(t *testing.T, b *Bot, stub *anthropicStub, updates ...*models.Update) {
	t.Helper()
	for _, u := range updates {
		b.handleUpdate(context.Background(), nil, u)
	}
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond, "the album is answered")
	waitAlbumsDone(t, b)
}

// waitAlbumsDone waits until b holds no album in flight (its flush, whatever
// became of it, returned) and no turn runs.
func waitAlbumsDone(t *testing.T, b *Bot) {
	t.Helper()
	require.Eventually(t, func() bool { return inFlight(b) == 0 }, 15*time.Second, 5*time.Millisecond, "every album's flush returned")
	waitAllIdle(t, b)
}

// albumRowOf is conversation k's row that lists item id, deleted or not.
func albumRowOf(t *testing.T, b *Bot, k convKey, id int) Message {
	t.Helper()
	var rows []Message
	scope, args := b.convScope(k)
	require.NoError(t, b.db.Unscoped().Where(scope, args...).
		Where("EXISTS (SELECT 1 FROM json_each("+rowItemsJSON+") WHERE json_each.value = ?)", id).Find(&rows).Error)
	require.Len(t, rows, 1, "one row lists item %d", id)
	return rows[0]
}

// standInLabel is the label of the stand-in tools' 5 s, 320×240 video ref,
// saved by b now: with its lookups' end (R7-9; withLookups, savedNowExpiry).
func standInLabel(b *Bot, ref string) string {
	return withLookups("Video "+ref+" (0:05, 320×240, 12 frames every 0.4 s)", savedNowExpiry(b))
}

// The plan's TestAlbum_PhotoAndVideoBecomeOneTurn: a photo and two videos
// in one album become one stored message: three pictures, in item order,
// labelled "", then each video's label, with its own ref; both videos
// saved and linked to the row; one request to the model, which reads each
// picture after its label, then the caption.
func TestAlbum_PhotoAndVideoBecomeOneTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, tg, files, _ := albumBot(t, 30)
	files.put("v31", standInClip)
	files.put("v32", standInClip)

	sendAlbum(t, b, stub,
		albumOf(false, 30, photoMedia(30, "what is going on here?")),
		albumOf(false, 31, videoMedia(31, "", models.Video{Duration: 5})),
		albumOf(false, 32, videoMedia(32, "", models.Video{Duration: 5})))

	k := chatKey(ownerChat)
	row := albumRowOf(t, b, k, 30)
	assert.Equal(t, []int{30, 31, 32}, row.TelegramMessageIDs)
	require.Len(t, row.ImageFileIDs, 3)
	assert.Equal(t, []string{"", standInLabel(b, "v1"), standInLabel(b, "v2")}, row.ImageLabels, "labels in item order")
	assert.Equal(t, 30, row.TelegramMessageID)
	assert.Equal(t, "what is going on here?", row.Text)
	assert.Nil(t, row.MediaNotes, "an album's row carries no notes")
	videos := liveVideos(t, b, k)
	require.Len(t, videos, 2)
	slices.SortFunc(videos, func(a, c Video) int { return a.TelegramMessageID - c.TelegramMessageID })
	for i, v := range videos {
		assert.Equal(t, 31+i, v.TelegramMessageID)
		assert.Equal(t, fmt.Sprintf("v%d", i+1), v.Ref, "each its own ref")
		assert.Equal(t, row.ID, v.MessageID, "linked to the album's row")
		found, err := b.findVideo(k, v.Ref)
		require.NoError(t, err, "a lookup finds it")
		assert.Equal(t, v.ID, found.ID)
	}
	require.Len(t, stub.requestBetas(), 1, "one request")
	assert.Equal(t, []string{"text:Image 1:", "image:" + row.ImageFileIDs[0], "text:" + standInLabel(b, "v1"), "image:" + row.ImageFileIDs[1],
		"text:" + standInLabel(b, "v2"), "image:" + row.ImageFileIDs[2], "text:what is going on here?"}, lastBlocks(t, stub, 0))
	held, ok := heldIn(b, k, row.ID)
	require.True(t, ok)
	assert.Equal(t, row.ImageLabels, held.ImageLabels, "memory's copy carries the labels (M8)")
	assert.Equal(t, []string{"Open the Farm tab."}, sentTexts(tg.sent), "the model's answer alone")
	assert.Empty(t, storedFiles(t, videoTempRoot), "every job's temp directory is gone")
	requireJobsFree(t, b)
}

// The plan's TestAlbum_VideoOffKeepsTodaysBehavior (§5.17): with video off,
// an album's video is not buffered, as before: the album's row holds its
// photo alone, the video is stored aside as a message of its own, its
// caption lost, never asked for, and the album is answered once.
func TestAlbum_VideoOffKeepsTodaysBehavior(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	b.video = nil
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	files.put("p30", []byte{0xFF, 0xD8, 0xFF, 0xD9})
	files.put("v31", standInClip)

	sendAlbum(t, b, stub,
		albumOf(false, 30, photoMedia(30, "the photo")),
		albumOf(false, 31, videoMedia(31, "LOST video caption", models.Video{Duration: 5})))

	k := chatKey(ownerChat)
	row := albumRowOf(t, b, k, 30)
	assert.Equal(t, []int{30}, row.TelegramMessageIDs, "the album holds its photo alone")
	assert.Len(t, row.ImageFileIDs, 1)
	assert.Nil(t, row.ImageLabels)
	video := rowOf(t, b, k, 31)
	assert.True(t, video.Aside, "the video is stored aside, as before")
	assert.Empty(t, video.Text, "its caption lost, as before")
	assert.Nil(t, video.TelegramMessageIDs)
	assert.Zero(t, files.gotten("v31"), "never asked for")
	assert.Empty(t, liveVideos(t, b, k))
	assert.False(t, requestHas(t, stub, 0, "LOST video caption"))
}

// Blind Task 3 r3 #1: an album whose caption is on a video, its first item
// or a later one, keeps that caption, with the video's item as its own
// message, one it lists; the video is linked to the row, and a lookup
// finds it.
func TestAlbum_ACaptionedVideoKeepsItsCaption(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, first := range []bool{true, false} {
		t.Run(fmt.Sprintf("the video first %v", first), func(t *testing.T) {
			b, stub, _, files, _ := albumBot(t, 30, 31)
			video, photo := 30, 31
			if !first {
				video, photo = 31, 30
			}
			files.put(fmt.Sprintf("v%d", video), standInClip)

			sendAlbum(t, b, stub,
				albumOf(true, video, videoMedia(video, "VIDEO caption", models.Video{Duration: 5})),
				albumOf(true, photo, photoMedia(photo, "")))

			row := albumRowOf(t, b, shopChat, photo)
			assert.Equal(t, []int{30, 31}, row.TelegramMessageIDs)
			assert.Len(t, row.ImageFileIDs, 2)
			assert.Equal(t, "VIDEO caption", row.Text, "the video's caption is kept")
			assert.Equal(t, video, row.TelegramMessageID, "with the video as the row's own message")
			assert.True(t, standsForItem(row, video))
			videos := liveVideos(t, b, shopChat)
			require.Len(t, videos, 1)
			assert.Equal(t, row.ID, videos[0].MessageID)
			_, err := b.findVideo(shopChat, videos[0].Ref)
			assert.NoError(t, err)
			assert.True(t, requestHas(t, stub, 0, "VIDEO caption"))
		})
	}
}

// previewJPEG is a small JPEG of one color, as Telegram's preview frame of
// a video.
func previewJPEG(t *testing.T, c color.Gray) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 32, 18))
	for i := range img.Pix {
		img.Pix[i] = c.Y
	}
	var out bytes.Buffer
	require.NoError(t, jpeg.Encode(&out, img, nil))
	return out.Bytes()
}

// uploadedWith reports whether some upload stub saw carried data.
func uploadedWith(stub *anthropicStub, data []byte) bool {
	return slices.ContainsFunc(stub.uploadedBodies(), func(body []byte) bool { return bytes.Contains(body, data) })
}

// Decision 1: a video item the bot does not watch gets a picture with the
// not-watched text as its label, never a note: Telegram's preview frame
// of it when it has one, else, with none, or one whose download fails or
// that is no JPEG, the bot's placeholder. One over the download limit is
// never asked for. The model reads the label before the picture.
func TestAlbum_AVideoNotWatchedGetsAPicture(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	preview := previewJPEG(t, color.Gray{Y: 0x20})
	for _, c := range []struct {
		name             string
		thumb            bool
		serve            []byte
		fail             bool
		pictureIsPreview bool
	}{
		{name: "its preview frame", thumb: true, serve: preview, pictureIsPreview: true},
		{name: "no preview frame", thumb: false},
		{name: "a preview frame whose download fails", thumb: true, fail: true},
		{name: "a preview frame that is no JPEG", thumb: true, serve: []byte("<svg>not a jpeg</svg>")},
		{name: "a preview frame over its download's bound", thumb: true, serve: append(slices.Clone(preview), make([]byte, previewDownloadBytes)...)},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, stub, _, files, _ := albumBot(t, 30)
			v := models.Video{Duration: 133, FileSize: 25 << 20}
			if c.thumb {
				v.Thumbnail = &models.PhotoSize{FileID: "t31", Width: 32, Height: 18}
				if c.serve != nil {
					files.put("t31", c.serve)
				}
				if c.fail {
					files.fail["t31"] = fmt.Errorf("telegram: Bad Request: file is temporarily unavailable")
				}
			}

			sendAlbum(t, b, stub, albumOf(false, 30, photoMedia(30, "")), albumOf(false, 31, videoMedia(31, "and this one?", v)))

			label := "[Video 2:13, 25 MB: not watched — over the 20 MB limit]"
			row := albumRowOf(t, b, chatKey(ownerChat), 31)
			assert.Equal(t, []int{30, 31}, row.TelegramMessageIDs, "the video is listed")
			require.Len(t, row.ImageFileIDs, 2, "with a picture of its own")
			assert.Equal(t, []string{"", label}, row.ImageLabels, "the not-watched text is its label")
			assert.Nil(t, row.MediaNotes, "never a note")
			assert.Equal(t, "and this one?", row.Text)
			assert.Zero(t, files.gotten("v31"), "the video is never asked for")
			assert.Empty(t, liveVideos(t, b, chatKey(ownerChat)))
			assert.Equal(t, c.pictureIsPreview, uploadedPicture(t, stub, 32, 18, 0x20), "its preview frame, re-encoded, uploaded as its picture")
			assert.Equal(t, !c.pictureIsPreview, uploadedWith(stub, placeholderJPEG()), "or the placeholder")
			assert.Equal(t, []string{"text:Image 1:", "image:" + row.ImageFileIDs[0], "text:" + label, "image:" + row.ImageFileIDs[1],
				"text:and this one?"}, lastBlocks(t, stub, 0))
			requireJobsFree(t, b)
		})
	}
}

// A4: a video item the bot fails to watch (its probe failing) keeps its
// place in the album with its picture, labelled as a single video's note
// would say; the album is answered, its other items with it: a video
// item's own failure is never the album's (A6).
func TestAlbum_AVideoItemsFailureIsItsPictureNotTheAlbums(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, tg, files, tools := albumBot(t, 30)
	tools.probeErr = fmt.Errorf("%w: ffprobe: exit status 1", errToolFailed)
	files.put("v31", standInClip)

	sendAlbum(t, b, stub, albumOf(false, 30, photoMedia(30, "")),
		albumOf(false, 31, videoMedia(31, "", models.Video{Duration: 6, Thumbnail: &models.PhotoSize{FileID: "t31"}})))

	row := albumRowOf(t, b, chatKey(ownerChat), 31)
	label := "[Video 0:06, " + videoSizeMB(int64(len(standInClip))) + " MB: not watched — could not be processed]"
	assert.Equal(t, []string{"", label}, row.ImageLabels)
	assert.Len(t, row.ImageFileIDs, 2)
	assert.Empty(t, liveVideos(t, b, chatKey(ownerChat)), "no video is kept")
	assert.Equal(t, []string{"Open the Farm tab."}, sentTexts(tg.sent), "nothing new is said")
	requireJobsFree(t, b)
}

// A6: a photo's failure keeps today's rule: the album fails with the
// notice it always had, the uploads it made are deleted again, and the
// video it saved is dropped too; nothing is asked of the model.
func TestAlbum_APhotosFailureFailsTheAlbumAndDropsItsVideos(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, tg, files, _ := albumBot(t, 30)
	files.put("v31", standInClip)
	release := files.holdFile(t, "p30")
	files.fail["p30"] = fmt.Errorf("telegram: Bad Request: file is temporarily unavailable")

	for _, u := range []*models.Update{albumOf(false, 30, photoMedia(30, "")), albumOf(false, 31, videoMedia(31, "", models.Video{Duration: 5}))} {
		b.handleUpdate(context.Background(), nil, u)
	}
	require.Eventually(t, func() bool { return stub.uploadCount() == 1 }, 15*time.Second, 5*time.Millisecond, "the video's sheet is uploaded")
	require.Len(t, liveVideos(t, b, chatKey(ownerChat)), 1, "its video is saved")
	release() // the photo's download fails now
	require.Eventually(t, func() bool {
		return slices.Contains(sentTexts(tg.sent), "Sorry, I couldn't process one of your images.")
	},
		15*time.Second, 5*time.Millisecond, "the album fails with today's notice")
	waitAlbumsDone(t, b)

	assert.Empty(t, stub.requestBetas(), "nothing is asked of the model")
	assert.Empty(t, liveVideos(t, b, chatKey(ownerChat)), "the video saved is dropped")
	assert.Empty(t, storedFiles(t, b.videoRoot))
	assert.Len(t, stub.deletedFiles(), stub.uploadCount(), "every upload made is deleted again")
	requireJobsFree(t, b)
}

// A2: an album's video items are prepared one at a time, in item order:
// while the first renders, the second is not asked for; the album holds
// its conversation's video job meanwhile, through its second item too
// (an item's job holds a slot alone), so a single video sent then waits
// for the album's record write before it is asked for.
func TestAlbum_VideoItemsRunOneAtATimeInItemOrder(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files, tools := albumBot(t)
	for _, id := range []int{31, 32, 40} {
		files.put(fmt.Sprintf("v%d", id), standInClip)
	}
	first, entered1, release1 := blockOnce(t)
	second, entered2, release2 := blockOnce(t)
	var renders atomic.Int32
	tools.inRender = func() {
		if renders.Add(1) == 1 {
			first()
		} else {
			second()
		}
	}
	b.handleUpdate(context.Background(), nil, albumOf(false, 31, videoMedia(31, "", models.Video{Duration: 5})))
	b.handleUpdate(context.Background(), nil, albumOf(false, 32, videoMedia(32, "", models.Video{Duration: 5})))
	await(t, entered1, "the first item's render")
	single := make(chan struct{})
	go func() {
		defer close(single)
		b.handleUpdate(context.Background(), nil, privateVideo(40, "a single one", models.Video{Duration: 5}))
	}()

	time.Sleep(300 * time.Millisecond)
	assert.Equal(t, 1, files.gotten("v31"))
	assert.Zero(t, files.gotten("v32"), "the second item waits for the first")
	assert.Zero(t, files.gotten("v40"), "and the single video for the album")
	release1()
	await(t, entered2, "the second item's render")
	assert.Never(t, func() bool { return files.gotten("v40") > 0 }, 300*time.Millisecond, 10*time.Millisecond,
		"the single video still waits: the album holds the conversation's job past its first item")
	release2()
	await(t, single, "the single video's update")
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 2 }, 15*time.Second, 5*time.Millisecond)
	waitAlbumsDone(t, b)

	row := albumRowOf(t, b, chatKey(ownerChat), 31)
	assert.Equal(t, []string{standInLabel(b, "v1"), standInLabel(b, "v2")}, row.ImageLabels, "in item order")
	assert.Equal(t, []string{standInLabel(b, "v3")}, rowOf(t, b, chatKey(ownerChat), 40).ImageLabels, "the single video after them")
	requireJobsFree(t, b)
}

// A4: an album item deleted while it is prepared leaves the album, as a
// deleted photo does: its video is not kept, it gets no picture and no
// label, and the rest of the album is answered.
func TestAlbum_AVideoItemDeletedWhileItIsPreparedLeaves(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files, _ := albumBot(t, 30)
	files.put("v31", standInClip)
	release := files.holdFile(t, "v31")
	b.handleUpdate(context.Background(), nil, albumOf(true, 30, photoMedia(30, "the album")))
	b.handleUpdate(context.Background(), nil, albumOf(true, 31, videoMedia(31, "", models.Video{Duration: 5})))
	await(t, files.entered, "the video's download")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 31))
	release()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond)
	waitAlbumsDone(t, b)

	row := albumRowOf(t, b, shopChat, 30)
	assert.Equal(t, []int{30}, row.TelegramMessageIDs, "the deleted item leaves")
	assert.Len(t, row.ImageFileIDs, 1)
	assert.Nil(t, row.ImageLabels, "and its label with it")
	assert.Empty(t, liveVideos(t, b, shopChat))
	assert.Equal(t, "the album", row.Text)
	requireJobsFree(t, b)
}

// The inventory's test: deleting one item of a mixed album takes that item
// alone, its picture (its upload deleted) and its label, and its video;
// the other items, their labels and the other video stay.
func TestAlbum_DeletingOneItemOfAMixedAlbumTakesItAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files, _ := albumBot(t, 30)
	files.put("v31", standInClip)
	files.put("v32", standInClip)
	sendAlbum(t, b, stub, albumOf(true, 30, photoMedia(30, "ALBUM")),
		albumOf(true, 31, videoMedia(31, "", models.Video{Duration: 5})), albumOf(true, 32, videoMedia(32, "", models.Video{Duration: 5})))
	before := albumRowOf(t, b, shopChat, 31)
	require.Len(t, before.ImageFileIDs, 3)
	videos := liveVideos(t, b, shopChat)
	require.Len(t, videos, 2)
	goneVideo, keptVideo := videos[0], videos[1]
	if goneVideo.TelegramMessageID != 31 {
		goneVideo, keptVideo = keptVideo, goneVideo
	}

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 31))

	after := albumRow(t, b, before.ID)
	assert.Equal(t, []int{30, 32}, after.TelegramMessageIDs)
	assert.Equal(t, []string{before.ImageFileIDs[0], before.ImageFileIDs[2]}, after.ImageFileIDs)
	assert.Equal(t, []string{"", before.ImageLabels[2]}, after.ImageLabels)
	assert.Equal(t, "ALBUM", after.Text)
	assert.Contains(t, stub.deletedFiles(), "/v1/files/"+before.ImageFileIDs[1], "its picture's upload is deleted")
	requireVideoGone(t, b, goneVideo)
	requireVideoKept(t, b, keptVideo)
	held, ok := heldIn(b, shopChat, before.ID)
	require.True(t, ok)
	assert.Equal(t, after.ImageLabels, held.ImageLabels, "memory's copy too")
	assert.False(t, strings.Contains(strings.Join(held.ImageLabels, ""), standInLabel(b, goneVideo.Ref)))
}

// A1: what an album buffers with video on: photos, and videos, GIFs and
// video files (a document of a video's or a GIF's type); never a sticker,
// a PDF, a voice note, nor anything with video off.
func TestAlbumVideo_WhatAnAlbumBuffers(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	cfg := VideoConfig{}.withDefaults()
	b.video = &cfg
	for name, c := range map[string]struct {
		msg models.Message
		ok  bool
	}{
		"a video":                {models.Message{Video: &models.Video{FileID: "v"}}, true},
		"a GIF":                  {models.Message{Animation: &models.Animation{FileID: "a"}, Document: &models.Document{FileID: "a", MimeType: "video/mp4"}}, true},
		"a video file":           {models.Message{Document: &models.Document{FileID: "d", MimeType: "video/webm"}}, true},
		"a GIF file":             {models.Message{Document: &models.Document{FileID: "g", MimeType: "image/gif"}}, true},
		"a PDF":                  {models.Message{Document: &models.Document{FileID: "p", MimeType: "application/pdf"}}, false},
		"a video sticker":        {models.Message{Sticker: &models.Sticker{FileID: "s", IsVideo: true}}, false},
		"a voice note":           {models.Message{Voice: &models.Voice{FileID: "o"}}, false},
		"a photo (its own path)": {models.Message{Photo: []models.PhotoSize{{FileID: "p"}}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			c.msg.MediaGroupID = "g"
			_, ok := b.albumVideo(&c.msg)
			assert.Equal(t, c.ok, ok)
			c.msg.MediaGroupID = ""
			_, ok = b.albumVideo(&c.msg)
			assert.False(t, ok, "outside an album: a single message's")
		})
	}
	b.video = nil
	_, ok := b.albumVideo(&models.Message{MediaGroupID: "g", Video: &models.Video{FileID: "v"}})
	assert.False(t, ok, "video off")
}

// A6 and F9: once a photo failed the album, no video item begins (the
// second is never asked for); the one already begun is not cut off, and
// what it made is undone with the rest (its upload deleted, its video
// dropped).
func TestAlbum_NoVideoItemBeginsOnceTheAlbumFailed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, tg, files, tools := albumBot(t, 30)
	files.put("v31", standInClip)
	files.put("v32", standInClip)
	releasePhoto := files.holdFile(t, "p30")
	files.fail["p30"] = fmt.Errorf("telegram: Bad Request: file is temporarily unavailable")
	hook, entered, release := blockOnce(t)
	tools.inRender = hook

	for _, u := range []*models.Update{albumOf(false, 30, photoMedia(30, "")), albumOf(false, 31, videoMedia(31, "", models.Video{Duration: 5})),
		albumOf(false, 32, videoMedia(32, "", models.Video{Duration: 5}))} {
		b.handleUpdate(context.Background(), nil, u)
	}
	await(t, entered, "the first video item's render")
	releasePhoto()                     // the photo's download fails now, as the first video item renders
	time.Sleep(200 * time.Millisecond) // the photo's goroutine returns its error, which calls off the rest
	release()
	require.Eventually(t, func() bool {
		return slices.Contains(sentTexts(tg.sent), "Sorry, I couldn't process one of your images.")
	},
		15*time.Second, 5*time.Millisecond)
	waitAlbumsDone(t, b)

	assert.Zero(t, files.gotten("v32"), "no item begins once the album failed")
	assert.Empty(t, liveVideos(t, b, chatKey(ownerChat)), "the first item's video is dropped")
	assert.Len(t, stub.deletedFiles(), stub.uploadCount(), "and its upload deleted")
	assert.Empty(t, stub.requestBetas())
	requireJobsFree(t, b)
}

// A3, a clear: a /clear while an album's video item downloads clears the
// album, which is dropped silently, as a cleared photo album is; one while
// its sheet uploads finds the album's row gone at its record write: the
// upload is deleted again and the video dropped (a /clear leaves a row's
// videos to expire, so the album drops its own).
func TestAlbum_AClearDuringAVideoItemDropsTheAlbum(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, during := range []string{"its download", "its sheet's upload"} {
		t.Run(during, func(t *testing.T) {
			b, stub, tg, files, _ := albumBot(t, 30)
			files.put("v31", standInClip)
			var held <-chan struct{}
			var release func()
			if during == "its download" {
				release = files.holdFile(t, "v31")
				in := make(chan struct{})
				go func() { <-files.entered; close(in) }()
				held = in
				b.handleUpdate(context.Background(), nil, albumOf(false, 30, photoMedia(30, "SECRET album")))
			} else {
				held, release = stub.holdUploads(t) // the album's one upload: its video's sheet
			}
			b.handleUpdate(context.Background(), nil, albumOf(false, 31, videoMedia(31, "", models.Video{Duration: 5})))
			await(t, held, during)
			b.handleUpdate(context.Background(), nil, privateCommand(owner, 40, "/clear"))
			release()
			waitAlbumsDone(t, b)

			assert.Empty(t, stub.requestBetas(), "the album is not answered")
			assert.Empty(t, liveVideos(t, b, chatKey(ownerChat)), "no video of it is kept")
			assert.Len(t, stub.deletedFiles(), stub.uploadCount(), "every upload of it is deleted again")
			assert.NotContains(t, sentTexts(tg.sent), "Sorry, I couldn't process one of your images.", "nothing is said of it")
			requireJobsFree(t, b)
		})
	}
}

// A2 (E4 for albums): the album holds its conversation's video job until
// its record write ended, not through its turn: a video sent while the
// album's answer is still being written is asked for at once.
func TestAlbum_TheNextVideoGoesOnWhileTheAlbumsTurnRuns(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	stub.numberFiles = true
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	cfg := VideoConfig{}.withDefaults()
	b.video = &cfg
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	liftFilesPace(b)
	useVideoTempRoot(t)
	standInVideoTools(t)
	files := serveVideoFiles(t, b.tgBot.(*MockTelegramClient))
	files.put("v31", standInClip)
	files.put("v40", standInClip)
	b.handleUpdate(context.Background(), nil, albumOf(false, 31, videoMedia(31, "", models.Video{Duration: 5})))
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond, "the album's turn runs")
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, privateVideo(40, "", models.Video{Duration: 5}))
	}()

	require.Eventually(t, func() bool { return files.gotten("v40") == 1 }, 10*time.Second, 5*time.Millisecond,
		"the next video is asked for while the album's answer is held")
	open()
	await(t, done, "the next video's update")
	waitAlbumsDone(t, b)
	requireJobsFree(t, b)
}

// A3, the not-watched picture's checks (the photo path's: before its
// download and before its upload, then its update's end): an item deleted
// while its preview frame downloads is not uploaded; one deleted before its
// turn among the album's video items comes is never fetched. Either leaves
// the album. Nor is the picture uploaded once its update ended during that
// download, or once its album's row is gone from the database then, which
// only the check before the upload reads (beforeUpload; scoped D2's F5).
func TestAlbum_ANotWatchedItemDeletedLeavesBeforeItsPicture(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	big := func(id int) models.Message {
		return videoMedia(id, "", models.Video{Duration: 133, FileSize: 25 << 20, Thumbnail: &models.PhotoSize{FileID: fmt.Sprintf("t%d", id)}})
	}
	t.Run("during its preview frame's download", func(t *testing.T) {
		b, stub, _, files, _ := albumBot(t, 30)
		files.put("t31", previewJPEG(t, color.Gray{Y: 0x30}))
		release := files.holdFile(t, "t31")
		b.handleUpdate(context.Background(), nil, albumOf(true, 30, photoMedia(30, "")))
		b.handleUpdate(context.Background(), nil, albumOf(true, 31, big(31)))
		await(t, files.entered, "the preview frame's download")
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 31))
		release()
		require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond)
		waitAlbumsDone(t, b)

		assert.Equal(t, 1, files.gotten("t31"))
		assert.Equal(t, 1, stub.uploadCount(), "the photo's alone: the preview frame is not uploaded")
		assert.Equal(t, []int{30}, albumRowOf(t, b, shopChat, 30).TelegramMessageIDs)
	})
	t.Run("before its turn", func(t *testing.T) {
		b, stub, _, files, tools := albumBot(t, 30)
		files.put("v31", standInClip)
		hook, entered, release := blockOnce(t)
		tools.inRender = hook
		b.handleUpdate(context.Background(), nil, albumOf(true, 30, photoMedia(30, "")))
		b.handleUpdate(context.Background(), nil, albumOf(true, 31, videoMedia(31, "", models.Video{Duration: 5})))
		b.handleUpdate(context.Background(), nil, albumOf(true, 32, big(32)))
		await(t, entered, "the first video item's render")
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 32))
		release()
		require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond)
		waitAlbumsDone(t, b)

		assert.Zero(t, files.gotten("t32"), "never fetched")
		assert.Equal(t, []int{30, 31}, albumRowOf(t, b, shopChat, 30).TelegramMessageIDs)
		requireJobsFree(t, b)
	})
	t.Run("its update ends during its preview frame's download", func(t *testing.T) {
		b, stub, _, files, _ := albumBot(t)
		files.put("t31", previewJPEG(t, color.Gray{Y: 0x30}))
		release := files.holdFile(t, "t31")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		b.handleUpdate(ctx, nil, albumOf(true, 31, big(31)))
		await(t, files.entered, "the preview frame's download")
		cancel() // its update's context ends: the bot is shutting down
		release()
		waitAlbumsDone(t, b)

		assert.Equal(t, 1, files.gotten("t31"))
		assert.Zero(t, stub.uploadCount(), "no picture is uploaded: its upload, which nothing else cancels, is not begun")
		assert.Empty(t, stub.requestBetas(), "nor does a turn run")
		requireJobsFree(t, b)
	})
	t.Run("its row is gone from the database during the download", func(t *testing.T) {
		b, stub, tg, files, _ := albumBot(t)
		files.put("t31", previewJPEG(t, color.Gray{Y: 0x30}))
		release := files.holdFile(t, "t31")
		b.handleUpdate(context.Background(), nil, albumOf(true, 31, big(31)))
		await(t, files.entered, "the preview frame's download")
		require.NoError(t, b.db.Delete(&Message{}, albumRowOf(t, b, shopChat, 31).ID).Error) // by no clear the bot's memory holds
		release()
		waitAlbumsDone(t, b)

		assert.Equal(t, 1, files.gotten("t31"))
		assert.Zero(t, stub.uploadCount(), "the preview frame is not uploaded: errPhotoCleared, the album's whole")
		assert.Empty(t, stub.requestBetas(), "no turn runs")
		assert.Empty(t, sentTexts(tg.sent), "and nothing is said, as for a clear")
		requireJobsFree(t, b)
	})
}

// Scoped Task 6 SP8 (F2b, SCF2): album [30 photo, 31 video]; 31 is deleted
// while it renders. Its check after the render (sheetOf) sees
// errItemDeleted, which reaches the album as that item's, not as
// errPhotoCleared, the whole album's: 31 alone leaves, its video dropped,
// and the album is answered with 30.
func TestAlbum_AVideoItemDeletedDuringItsRenderLeavesAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files, tools := albumBot(t, 30)
	files.put("v31", standInClip)
	hook, entered, release := blockOnce(t)
	tools.inRender = hook
	b.handleUpdate(context.Background(), nil, albumOf(true, 30, photoMedia(30, "ALBUM")))
	b.handleUpdate(context.Background(), nil, albumOf(true, 31, videoMedia(31, "", models.Video{Duration: 5})))
	await(t, entered, "item 31's render")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 31))
	release()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond, "the album is answered")
	waitAlbumsDone(t, b)

	row := albumRowOf(t, b, shopChat, 30)
	assert.Equal(t, []int{30}, row.TelegramMessageIDs, "31 alone leaves")
	assert.Len(t, row.ImageFileIDs, 1)
	assert.Nil(t, row.ImageLabels, "and its label with it")
	assert.Equal(t, "ALBUM", row.Text)
	assert.Empty(t, liveVideos(t, b, shopChat), "its video is dropped")
	requireJobsFree(t, b)
}
