package main

// Video Task 6 r2, S (scoped Task 6 F1, F2c): a video sticker's sheet is
// uploaded before its turn (handleVideoSticker), so a turn that does not
// get to answer it deletes that upload, in the four cases a photo's turn
// deletes its uploads (answerMedia): its update's context ends while it
// waits for the chat, it does not join (a /clear while it waits), its
// sender's /clear takes it out of memory as the turn reads it, and a clear
// deletes its row during the turn. And its video job hands its
// conversation on at its record write, not at its turn's end, as a single
// video's does (E4): the next video of the conversation is fetched while
// the sticker's answer is still being written.

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gatedVideoBot is a video-on bot whose model's answers are held until
// open, with stand-in tools and served files (the scoped Task 6 review's
// scopedT6GatedBot).
func gatedVideoBot(t *testing.T) (*Bot, *anthropicStub, func(), *videoFiles, telegramRecord) {
	t.Helper()
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	stub.numberFiles = true
	b, tg := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	cfg := VideoConfig{}.withDefaults()
	b.video = &cfg
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	liftFilesPace(b)
	useVideoTempRoot(t)
	standInVideoTools(t)
	files := serveVideoFiles(t, b.tgBot.(*MockTelegramClient))
	return b, stub, open, files, tg
}

// awaitMediaWaiter waits until a media turn waits for conversation k's chat
// (beginMediaTurn).
func awaitMediaWaiter(t *testing.T, b *Bot, k convKey) {
	t.Helper()
	require.Eventually(t, func() bool {
		b.turnsMu.Lock()
		defer b.turnsMu.Unlock()
		return len(b.mediaWaiters[k]) > 0
	}, 15*time.Second, 5*time.Millisecond, "a media turn waits for the chat")
}

// stickerSheetRecorded waits until sticker id's row holds its sheet's upload,
// and returns it.
func stickerSheetRecorded(t *testing.T, b *Bot, id int) string {
	t.Helper()
	require.Eventually(t, func() bool { return len(rowOf(t, b, shopChat, id).ImageFileIDs) == 1 }, 15*time.Second, 5*time.Millisecond,
		"the sticker's sheet is recorded on its row")
	return rowOf(t, b, shopChat, id).ImageFileIDs[0]
}

// Scoped Task 6 F1, SP1's sticker case among them: in each way a video
// sticker's turn ends without answering it, its sheet's upload is deleted,
// and the sticker is not answered: the model is asked of it at most once,
// as the clear comes, and nothing answers it.
func TestVideoSticker_ATurnThatNeverAnswersItDeletesItsSheet(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	clear := func(b *Bot) {
		b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 70, customer, "/clear"))
	}
	// heldBehindAPhoto sends photo 60, whose turn holds the chat (its answer
	// held), then sticker 61 on ctx, which is prepared and recorded and
	// waits for the chat; it returns the sheet's upload and the two
	// updates' ends.
	heldBehindAPhoto := func(t *testing.T, b *Bot, stub *anthropicStub, files *videoFiles, ctx context.Context) (string, chan struct{}, chan struct{}) {
		files.put("p60", []byte{0xFF, 0xD8, 0xFF, 0xD9, 60})
		files.put("s61", standInClip)
		first, second := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(first)
			b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: shopPhoto(60, "", "first")})
		}()
		require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond, "the photo's turn holds the chat")
		go func() {
			defer close(second)
			b.handleUpdate(ctx, nil, stickerUpdate(61, len(standInClip)))
		}()
		uploaded := stickerSheetRecorded(t, b, 61)
		awaitMediaWaiter(t, b, shopChat)
		return uploaded, first, second
	}
	for _, c := range []struct {
		name     string
		requests int // the model's requests: the photo's, or the sticker's own the clear stops
		answers  int // the answers sent: the photo's alone, when it is not cleared
		run      func(t *testing.T, b *Bot, stub *anthropicStub, open func(), files *videoFiles) string
	}{
		{"its update ends while it waits for the chat (SP1)", 1, 1, func(t *testing.T, b *Bot, stub *anthropicStub, open func(), files *videoFiles) string {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			uploaded, first, second := heldBehindAPhoto(t, b, stub, files, ctx)
			cancel()
			await(t, second, "the sticker's update")
			open()
			await(t, first, "the photo's update")
			return uploaded
		}},
		{"a clear while it waits: it never joins", 1, 0, func(t *testing.T, b *Bot, stub *anthropicStub, open func(), files *videoFiles) string {
			uploaded, first, second := heldBehindAPhoto(t, b, stub, files, context.Background())
			clear(b)
			open()
			await(t, second, "the sticker's update")
			await(t, first, "the photo's update")
			return uploaded
		}},
		{"its sender's clear as its turn reads memory", 0, 0, func(t *testing.T, b *Bot, stub *anthropicStub, open func(), files *videoFiles) string {
			files.put("s61", standInClip)
			sheet := make(chan string, 1) // its row's sheet, as the turn reads memory, before the clear takes the row
			atSnapshot(t, &b.beforeSnapshot, func(*chatTurn) bool { return true }, func() {
				var row Message
				if b.db.Where("telegram_message_id = ?", 61).Take(&row).Error == nil && len(row.ImageFileIDs) == 1 {
					sheet <- row.ImageFileIDs[0]
				}
				clear(b)
			})
			open()
			b.handleUpdate(context.Background(), nil, stickerUpdate(61, len(standInClip)))
			return await(t, sheet, "the sticker's sheet, recorded before its turn")
		}},
		{"a clear deletes its row during its turn", 1, 0, func(t *testing.T, b *Bot, stub *anthropicStub, open func(), files *videoFiles) string {
			files.put("s61", standInClip)
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(context.Background(), nil, stickerUpdate(61, len(standInClip)))
			}()
			uploaded := stickerSheetRecorded(t, b, 61)
			require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond, "the sticker's turn asks the model")
			clear(b)
			open()
			await(t, done, "the sticker's update")
			return uploaded
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, stub, open, files, tg := gatedVideoBot(t)
			uploaded := c.run(t, b, stub, open, files)
			waitAllIdle(t, b)

			assert.Contains(t, stub.deletedFiles(), "/v1/files/"+uploaded, "the sticker's sheet's upload is deleted")
			assert.Len(t, stub.requestBetas(), c.requests)
			answers := slices.DeleteFunc(sentTexts(tg.sent), func(s string) bool { return s != "Open the Farm tab." })
			assert.Len(t, answers, c.answers, "the sticker is not answered")
			requireJobsFree(t, b)
		})
	}
}

// Scoped Task 6 F2c (SCE1j_sticker): a video sticker's job hands its
// conversation on once its record write ended, not once its turn ends: a
// video of the same conversation sent while the sticker's answer is held
// is asked for at once.
func TestVideoSticker_TheNextVideoGoesOnWhileTheStickersTurnRuns(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, open, files, _ := gatedVideoBot(t)
	files.put("s41", standInClip)
	files.put("v40", standInClip)
	sticker := make(chan struct{})
	go func() {
		defer close(sticker)
		b.handleUpdate(context.Background(), nil, stickerUpdate(41, len(standInClip)))
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond, "the sticker's turn runs")
	video := make(chan struct{})
	go func() {
		defer close(video)
		b.handleUpdate(context.Background(), nil, shopVideo(40, "", models.Video{Duration: 5}))
	}()

	require.Eventually(t, func() bool { return files.gotten("v40") == 1 }, 10*time.Second, 5*time.Millisecond,
		"the next video is asked for while the sticker's answer is held")
	open()
	await(t, sticker, "the sticker's update")
	await(t, video, "the video's update")
	waitAllIdle(t, b)
	assert.Len(t, rowOf(t, b, shopChat, 40).ImageLabels, 1, "the video is watched")
	assert.Len(t, stub.requestBetas(), 2, "both are answered")
	requireJobsFree(t, b)
}

// Scoped Task 6 F1, the exception answerMedia keeps too: a video sticker
// the business owner's hand reply answered while it was prepared is refused
// at its join (joinAnswered) but keeps its sheet with its row, as a late
// photo keeps its uploads (D5): were that reply deleted, it would be
// answered after all.
func TestVideoSticker_AHandReplyThatAnsweredItKeepsItsSheet(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := stickerBot(t)
	standInVideoTools(t)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	files.put("s61", standInClip)
	release := files.holdFile(t, "s61")
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, stickerUpdate(61, len(standInClip)))
	}()
	await(t, files.entered, "the sticker's download")
	b.handleUpdate(context.Background(), nil, ownerText(62, "OWNER: nice one"))
	release()
	await(t, done, "the sticker's update")
	settle(t, b)

	row := rowOf(t, b, shopChat, 61)
	require.Len(t, row.ImageFileIDs, 1, "its sheet is recorded")
	assert.Equal(t, 62, row.StoodDownBy, "the hand reply answered it")
	assert.Empty(t, stub.requestBetas(), "the bot does not answer it")
	assert.Empty(t, stub.deletedFiles(), "it keeps its sheet with its row")
	requireJobsFree(t, b)
}

// Scoped Task 6 F1, as answerMedia leaves a photo's: a video sticker's turn
// stopped by its connection's disable, not by a clear, leaves the sticker
// and its sheet on its row, for the connection's history.
func TestVideoSticker_ADisableDuringItsTurnKeepsItsSheet(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, open, files, _ := gatedVideoBot(t)
	files.put("s61", standInClip)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, stickerUpdate(61, len(standInClip)))
	}()
	uploaded := stickerSheetRecorded(t, b, 61)
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond, "the sticker's turn asks the model")
	disableBC1(b)
	open()
	await(t, done, "the sticker's update")
	waitAllIdle(t, b)

	assert.NotContains(t, stub.deletedFiles(), "/v1/files/"+uploaded, "its sheet stays")
	assert.Equal(t, []string{uploaded}, rowOf(t, b, shopChat, 61).ImageFileIDs, "on its row")
	requireJobsFree(t, b)
}
