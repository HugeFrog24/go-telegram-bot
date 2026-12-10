package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// privateDocument is a document id the owner sends in their private chat
// with the bot, with caption, of the file "v<id>", its MIME type mime and
// its size as Telegram gives them.
func privateDocument(id int, caption, mime string, size int64) *models.Update {
	return &models.Update{Message: &models.Message{ID: id, Chat: models.Chat{ID: ownerChat, Type: models.ChatTypePrivate},
		From: owner, Caption: caption, Document: &models.Document{FileID: fmt.Sprintf("v%d", id), MimeType: mime, FileSize: size}}}
}

// probedAs makes the test's stand-in probe (standInVideoTools) find format.
func probedAs(format string) {
	probed := videoProbe
	videoProbe = func(ctx context.Context, path, kind string) (mediaProbe, error) {
		p, err := probed(ctx, path, kind)
		p.Format = format
		return p, err
	}
}

// HC2-29: a video file (a document) whose bytes are a GIF's (the gif
// demuxer the probe pinned) is a "GIF file" in its sheet's label, as the
// row, memory and the model have it, whatever MIME type its sender's
// client gave it; one whose bytes are a video's is a "Video file", even
// when its client called it a GIF; a GIF sent as one stays a "GIF". The
// store keeps each one's kind.
func TestHandleMediaMessage_ADocumentWhoseBytesAreAGIFsIsAGIFFile(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const mp4 = "mov,mp4,m4a,3gp,3g2,mj2"
	gifSentAsOne := &models.Update{Message: &models.Message{ID: 41, Chat: models.Chat{ID: ownerChat, Type: models.ChatTypePrivate}, From: owner,
		Caption: "what is it?", Animation: &models.Animation{FileID: "v41", Duration: 5, FileSize: 1000},
		Document: &models.Document{FileID: "v41", MimeType: "video/mp4", FileSize: 1000}}}
	for name, c := range map[string]struct {
		update      *models.Update
		format      string
		named, kind string
	}{
		"a GIF file":                           {privateDocument(41, "what is it?", "image/gif", 1000), "gif", "GIF file", "document"},
		"a GIF file its client called a video": {privateDocument(41, "what is it?", "video/mp4", 1000), "gif", "GIF file", "document"},
		"a video file":                         {privateDocument(41, "what is it?", "video/mp4", 1000), mp4, "Video file", "document"},
		"a video file its client called a GIF": {privateDocument(41, "what is it?", "image/gif", 1000), mp4, "Video file", "document"},
		"a GIF sent as one":                    {gifSentAsOne, "gif", "GIF", "animation"},
	} {
		t.Run(name, func(t *testing.T) {
			b, stub, _, files := videoTurnBot(t)
			_ = captureInfo(t)
			standInVideoTools(t)
			probedAs(c.format)
			files.put("v41", standInClip)
			b.getOrCreateChatMemory(chatKey(ownerChat))

			b.handleUpdate(context.Background(), nil, c.update)
			waitAllIdle(t, b)

			videos := liveVideos(t, b, chatKey(ownerChat))
			require.Len(t, videos, 1)
			label := withLookups(c.named+" v1 (0:05, 320×240, 12 frames every 0.4 s)", videos[0].ExpiresAt)
			row := rowOf(t, b, chatKey(ownerChat), 41)
			assert.Equal(t, []string{label}, row.ImageLabels)
			held, ok := heldIn(b, chatKey(ownerChat), row.ID)
			require.True(t, ok)
			assert.Equal(t, []string{label}, held.ImageLabels, "memory's copy")
			require.Len(t, stub.requestBetas(), 1)
			assert.Equal(t, []string{"text:" + label, "image:file_stub_1", "text:what is it?"}, lastBlocks(t, stub, 0), "the model's")
			assert.Equal(t, c.kind, videos[0].Kind, "the store keeps its kind")
		})
	}
}

// HC2-29: a video file (a document) not watched is noted a "GIF file" when
// its MIME type is image/gif (whatever its case and parameters), as a note
// has no probe to tell a GIF by, and a "Video file" otherwise.
func TestHandleMediaMessage_ADocumentNotWatchedIsNotedAGIFFileByItsType(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, c := range map[string]struct{ mime, named string }{
		"a GIF file":                  {"image/gif", "GIF file"},
		"a GIF file, its type's case": {" Image/GIF; name=x", "GIF file"},
		"a video file":                {"video/mp4", "Video file"},
	} {
		t.Run(name, func(t *testing.T) {
			b, _, _, files := videoTurnBot(t)
			_ = captureInfo(t)
			standInVideoTools(t)
			b.getOrCreateChatMemory(chatKey(ownerChat))

			b.handleUpdate(context.Background(), nil, privateDocument(42, "", c.mime, 25<<20))
			waitAllIdle(t, b)

			note := "[" + c.named + " 25 MB: not watched — over the 20 MB limit]"
			assert.Equal(t, []MediaNote{{TelegramMessageID: 42, Note: note}}, rowOf(t, b, chatKey(ownerChat), 42).MediaNotes)
			assert.Zero(t, files.gotten("v42"), "never asked for")
			assert.Empty(t, liveVideos(t, b, chatKey(ownerChat)))
		})
	}
}

// HC2-29, with the real tools: a GIF its sender's client sent as a file
// called a video (video/mp4) is labelled by its bytes, a "GIF file"; the
// store keeps it a "document".
func TestHandleMediaMessage_AGIFFilesLabelIsFromItsBytes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	gif, err := os.ReadFile(ffmpegFixture(t, gifArgs...))
	require.NoError(t, err)
	b, _, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	files.put("v43", gif)
	b.getOrCreateChatMemory(chatKey(ownerChat))

	b.handleUpdate(context.Background(), nil, privateDocument(43, "and this?", "video/mp4", int64(len(gif))))
	waitAllIdle(t, b)

	videos := liveVideos(t, b, chatKey(ownerChat))
	require.Len(t, videos, 1)
	labels := rowOf(t, b, chatKey(ownerChat), 43).ImageLabels
	require.Len(t, labels, 1)
	assert.True(t, strings.HasPrefix(labels[0], "GIF file v1 (0:02, 160×120, 12 frames every "), labels[0])
	assert.Equal(t, "document", videos[0].Kind)
}

// HC2-29, the N-b path: a Business deletion of a video's message handled
// while its job uploads its sheet, so before its record write, deletes the
// video once, and its later drops of the video, a tombstone already, log
// nothing: one "deleted for good" line in all.
func TestVideoJob_ADeletionBeforeItsRecordWriteLogsOneDeletion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	logged := captureInfoLocked(t)
	_ = captureErrors(t)
	standInVideoTools(t)
	files.put("v61", standInClip)
	b.getOrCreateChatMemory(shopChat)
	started, release := stub.holdUploads(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, shopVideo(61, "SECRET caption", models.Video{Duration: 5}))
	}()
	await(t, started, "its sheet's upload")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 61))
	release()
	await(t, done, "the update's end")
	waitAllIdle(t, b)

	assert.Empty(t, liveVideos(t, b, shopChat), "the video is deleted")
	assert.Zero(t, rowOf(t, b, shopChat, 61).ID, "and its row")
	assert.Equal(t, 1, strings.Count(logged.String(), "video(s) deleted for good"), logged.String())
}

// HC2-29: deleteVideos logs how many records it made tombstones: none, and
// no line, for videos deleted already; the one of two that was not.
func TestDeleteVideos_LogsTheRecordsItMadeTombstones(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	logged := captureInfo(t)
	first, err := b.saveVideo(shopChat, 21, "video", videoBytes(16), mp4Probe())
	require.NoError(t, err)
	second, err := b.saveVideo(shopChat, 22, "video", videoBytes(16), mp4Probe())
	require.NoError(t, err)

	one := "[" + b.config.ID + "] 1 video(s) deleted for good\n"
	logged.Reset()
	require.NoError(t, b.deleteVideos([]Video{first}))
	assert.Equal(t, one, logged.String())
	logged.Reset()
	require.NoError(t, b.deleteVideos([]Video{first}))
	assert.Empty(t, logged.String(), "a tombstone already: no line")
	require.NoError(t, b.deleteVideos([]Video{first, second}))
	assert.Equal(t, one, logged.String(), "the one that was not")
}
