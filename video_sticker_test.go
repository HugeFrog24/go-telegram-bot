package main

// Video Task 6, S: a video sticker, with the bot's video feature on, has
// its sheet prepared before its turn, as a video's is (handleVideoSticker,
// recordWatched): six frames, at most 512 px, its alpha kept on Linux
// (alphaDecoder), recorded on its row with its label, "Video sticker
// (<dur>, 6 frames; no lookups)" (the bot offers lookups of videos, Task
// 7, and a sticker has none), or a note on its message when the bot cannot
// watch it; no video of it is kept. Then it is answered as every sticker
// is (runStickerTurn): its emoji text, the emoji-only rule and its
// fallbacks. With video off, nothing changes (the golden,
// video_off_test.go).

import (
	"bytes"
	"context"
	"fmt"
	"image"
	_ "image/jpeg" // image.DecodeConfig reads the sheet's JPEG
	"os"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stickerUpdate is video sticker id of file "s<id>" the customer sends in
// the Business chat, size bytes long by Telegram's word, its emoji 🙂.
func stickerUpdate(id, size int) *models.Update {
	return &models.Update{BusinessMessage: &models.Message{ID: id, Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate},
		From: customer, BusinessConnectionID: "bc1",
		Sticker: &models.Sticker{FileID: fmt.Sprintf("s%d", id), IsVideo: true, Emoji: "🙂", FileSize: size}}}
}

// stickerBot is videoTurnBot with the emoji-only rule in its prompts, so a
// sticker's request shows it.
func stickerBot(t *testing.T) (*Bot, *anthropicStub, telegramRecord, *videoFiles) {
	t.Helper()
	b, stub, tg, files := videoTurnBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.config.SystemPrompts = map[string]string{"custom_instructions": "be helpful", "respond_with_emojis": "EMOJI_ONLY_RULE"}
	return b, stub, tg, files
}

// uploadedJPEGSize is the size of the JPEG upload i of stub carries.
func uploadedJPEGSize(t *testing.T, stub *anthropicStub, i int) (int, int) {
	t.Helper()
	bodies := stub.uploadedBodies()
	require.Greater(t, len(bodies), i)
	at := bytes.Index(bodies[i], []byte{0xFF, 0xD8, 0xFF})
	require.GreaterOrEqual(t, at, 0, "the upload carries a JPEG")
	cfg, _, err := image.DecodeConfig(bytes.NewReader(bodies[i][at:]))
	require.NoError(t, err)
	return cfg.Width, cfg.Height
}

// The plan's TestAttachStickerSheet, under its name here: a 3 s, 512 px
// video sticker with alpha (VP9 WebM, self-made) is watched before its
// turn: its row keeps its text, "Sent a sticker: 🙂", and gains one
// picture of at most 512 px, standing for its own message, with its label;
// no video record is kept, and the job's temp directory is gone. Its turn
// is the sticker's: the request reads the label, the picture and the
// text, with the emoji-only rule, and the answer goes out.
func TestVideoSticker_ItsSheetIsRecordedOnItsRow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	data, err := os.ReadFile(ffmpegFixture(t, alphaWebmArgs(512, 3)...))
	require.NoError(t, err)
	b, stub, tg, files := stickerBot(t)
	files.put("s56", data)

	b.handleUpdate(context.Background(), nil, stickerUpdate(56, len(data)))
	waitAllIdle(t, b)

	label := "Video sticker (0:03, 6 frames; no lookups)"
	row := rowOf(t, b, shopChat, 56)
	assert.Equal(t, "Sent a sticker: 🙂", row.Text, "its text stays")
	require.Len(t, row.ImageFileIDs, 1)
	assert.Equal(t, []int{56}, row.TelegramMessageIDs, "the row stands for its own message, aligned with its sheet")
	assert.Equal(t, []string{label}, row.ImageLabels)
	assert.Nil(t, row.MediaNotes)
	assert.Equal(t, "s56", row.StickerFileID)
	w, h := uploadedJPEGSize(t, stub, 0)
	assert.LessOrEqual(t, max(w, h), stickerSheetEdge, "at most 512 px")
	var records int64
	require.NoError(t, b.db.Unscoped().Model(&Video{}).Count(&records).Error)
	assert.Zero(t, records, "no video record is kept")
	assert.Empty(t, storedFiles(t, videoTempRoot), "the job's temp directory is gone")
	require.Len(t, stub.requestBetas(), 1)
	assert.Equal(t, []string{"text:" + label, "image:" + row.ImageFileIDs[0], "text:Sent a sticker: 🙂"}, lastBlocks(t, stub, 0))
	assert.True(t, requestHas(t, stub, 0, "EMOJI_ONLY_RULE"), "answered as a sticker, emoji only")
	assert.NotEmpty(t, tg.sent(), "the answer went out")
	requireJobsFree(t, b)
}

// The plan's TestAttachStickerSheet_FailureNote, under its name here:
// bytes that are no video sticker are "could not be decoded", a note on
// the sticker's own message, with no picture and no duration (a sticker
// tells none before its probe); the sticker is still answered through the
// sticker path, which reads the note, then its text.
func TestVideoSticker_AFailureIsANoteOnItsMessage(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, tg, files := stickerBot(t)
	files.put("s57", []byte("this is not a video sticker"))

	b.handleUpdate(context.Background(), nil, stickerUpdate(57, 27))
	waitAllIdle(t, b)

	note := "[Video sticker 0.1 MB: not watched — could not be decoded]"
	row := rowOf(t, b, shopChat, 57)
	assert.Equal(t, []MediaNote{{TelegramMessageID: 57, Note: note}}, row.MediaNotes)
	assert.True(t, noteCounts(row, 57), "the note counts on its row (J1 for notes)")
	assert.Nil(t, row.ImageFileIDs)
	assert.Equal(t, "Sent a sticker: 🙂", row.Text)
	assert.Zero(t, stub.uploadCount())
	require.Len(t, stub.requestBetas(), 1, "the sticker is answered")
	assert.Equal(t, []string{"text:" + note, "text:Sent a sticker: 🙂"}, lastBlocks(t, stub, 0))
	assert.True(t, requestHas(t, stub, 0, "EMOJI_ONLY_RULE"))
	assert.NotEmpty(t, tg.sent())
	requireJobsFree(t, b)
}

// S: a video sticker is probed as a sticker (its formats, its bounds, its
// alpha: probeMedia's kind "sticker"), and its sheet is six frames over its
// whole length, at most 512 px; its label is the sticker's, its duration
// the probe's. Telegram's size over a sticker's download limit (512 KB:
// Task 6 r2, P) is never asked for.
func TestVideoSticker_IsProbedAndRenderedAsASticker(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, files := stickerBot(t)
	standInVideoTools(t)
	var mu sync.Mutex
	var kinds []string
	var specs []sheetSpec
	probe, sheet := videoProbe, videoSheet
	videoProbe = func(ctx context.Context, path, kind string) (mediaProbe, error) {
		mu.Lock()
		kinds = append(kinds, kind)
		mu.Unlock()
		return probe(ctx, path, kind)
	}
	videoSheet = func(ctx context.Context, path string, p mediaProbe, spec sheetSpec) ([]byte, []float64, error) {
		mu.Lock()
		specs = append(specs, spec)
		mu.Unlock()
		return sheet(ctx, path, p, spec)
	}
	files.put("s58", standInClip)

	b.handleUpdate(context.Background(), nil, stickerUpdate(58, len(standInClip)))
	b.handleUpdate(context.Background(), nil, stickerUpdate(59, 25<<20))
	waitAllIdle(t, b)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"sticker"}, kinds)
	require.Len(t, specs, 1)
	assert.Equal(t, sheetSpec{Start: 0, End: 5, Frames: stickerSheetFrames, MaxEdge: stickerSheetEdge, FontFile: b.video.FontFile}, specs[0])
	assert.Equal(t, []string{"Video sticker (0:05, 6 frames; no lookups)"}, rowOf(t, b, shopChat, 58).ImageLabels)
	assert.Zero(t, files.gotten("s59"), "one over the limit is never asked for")
	assert.Equal(t, []MediaNote{{TelegramMessageID: 59, Note: "[Video sticker 25 MB: not watched — over the 0.5 MB limit]"}},
		rowOf(t, b, shopChat, 59).MediaNotes)
}

// S, the job model: a video sticker takes its conversation's video job
// and a slot, as a video does, so one sent while a video of its
// conversation is prepared waits for that video's record write.
func TestVideoSticker_WaitsForItsConversationsVideoJob(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := stickerBot(t)
	tools := standInVideoTools(t)
	hook, entered, release := blockOnce(t)
	tools.inRender = hook
	files.put("v40", standInClip)
	files.put("s41", standInClip)
	video := make(chan struct{})
	go func() {
		defer close(video)
		b.handleUpdate(context.Background(), nil, shopVideo(40, "", models.Video{Duration: 5}))
	}()
	await(t, entered, "the video's render")
	sticker := make(chan struct{})
	go func() {
		defer close(sticker)
		b.handleUpdate(context.Background(), nil, stickerUpdate(41, len(standInClip)))
	}()

	asked := func() bool { return files.gotten("s41") > 0 }
	assert.Never(t, asked, 300*time.Millisecond, 10*time.Millisecond, "the sticker waits for the video's job")
	release()
	await(t, video, "the video's update")
	await(t, sticker, "the sticker's update")
	waitAllIdle(t, b)

	assert.Equal(t, 1, files.gotten("s41"))
	assert.Len(t, rowOf(t, b, shopChat, 41).ImageLabels, 1)
	assert.Len(t, stub.requestBetas(), 2)
	requireJobsFree(t, b)
}

// S, the live checks (watchVideo's, minus the save and the link): a video
// sticker deleted while it downloads is not uploaded, gets no note, and is
// not answered; its job's temp directory, slot and conversation are freed.
func TestVideoSticker_DeletedWhileItIsPreparedIsNotAnswered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := stickerBot(t)
	standInVideoTools(t)
	files.put("s42", standInClip)
	release := files.holdFile(t, "s42")
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, stickerUpdate(42, len(standInClip)))
	}()
	await(t, files.entered, "the sticker's download")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 42))
	release()
	await(t, done, "the sticker's update")
	waitAllIdle(t, b)

	assert.Zero(t, stub.uploadCount(), "nothing is uploaded")
	assert.Zero(t, notedRows(t, b), "no note")
	assert.Empty(t, stub.requestBetas(), "nothing is answered")
	assert.Zero(t, rowOf(t, b, shopChat, 42).ID, "the deletion took its row")
	assert.Empty(t, storedFiles(t, videoTempRoot))
	requireJobsFree(t, b)
}

// E3: a video sticker's label names no lookups while the bot offers none,
// and once it does, says the sticker has none: it keeps no video. A bot
// offers them while its video feature is on (R7-9), so through a turn the
// label says "; no lookups" (TestVideoSticker_ItsSheetIsRecordedOnItsRow
// and the rest).
func TestStickerLabel_ByWhetherTheBotOffersLookups(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assert.Equal(t, "Video sticker (0:03, 6 frames)", stickerLabel(3, false))
	assert.Equal(t, "Video sticker (0:03, 6 frames; no lookups)", stickerLabel(3, true))
	assert.Equal(t, "Video sticker (0:00, 6 frames)", stickerLabel(0.2, false))
}

// S, video off: a video sticker is answered as before, through the
// sticker path alone: its file is never asked for, and its row gains no
// picture and no note.
func TestVideoSticker_VideoOffIsAnsweredAsBefore(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := stickerBot(t)
	b.video = nil
	files.put("s43", standInClip)

	b.handleUpdate(context.Background(), nil, stickerUpdate(43, len(standInClip)))
	waitAllIdle(t, b)

	assert.Zero(t, files.gotten("s43"))
	row := rowOf(t, b, shopChat, 43)
	assert.Nil(t, row.ImageFileIDs)
	assert.Nil(t, row.MediaNotes)
	require.Len(t, stub.requestBetas(), 1)
	assert.Equal(t, []string{"text:Sent a sticker: 🙂"}, lastBlocks(t, stub, 0))
}
