package main

// Video Task 6 r3, S (blind Task 6 r2 #3, scoped Task 6 r2 F6): a video
// sticker's render has a timeout of its own, stickerSheetTimeout (15 s),
// where a video's keeps sheetTimeout (60 s), so a sticker holds the
// process's one sticker slot for that long at most. One whose render would
// run past it is noted "could not be processed", and its slot is free for
// the next.

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// S: a sticker's render is given 15 s, a video's 60 s (each from when it
// begins).
func TestVideoSticker_ItsRenderHasATimeoutOfItsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, files := stickerBot(t)
	standInVideoTools(t)
	standSheet := videoSheet
	var mu sync.Mutex
	left := map[int]time.Duration{} // by the render's frames: the time its context had left
	videoSheet = func(ctx context.Context, path string, p mediaProbe, spec sheetSpec) ([]byte, []float64, error) {
		d, ok := ctx.Deadline()
		mu.Lock()
		if ok {
			left[spec.Frames] = time.Until(d)
		} else {
			left[spec.Frames] = -1
		}
		mu.Unlock()
		return standSheet(ctx, path, p, spec)
	}
	files.put("s80", standInClip)
	files.put("v81", standInClip)
	b.handleUpdate(context.Background(), nil, stickerUpdate(80, len(standInClip)))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, shopVideo(81, "", models.Video{Duration: 5}))
	waitAllIdle(t, b)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, left, 2, "a sticker's render and a video's")
	assert.InDelta(t, float64(15*time.Second), float64(left[stickerSheetFrames]), float64(time.Second), "a sticker's: 15 s")
	assert.InDelta(t, float64(60*time.Second), float64(left[b.video.SheetFrames]), float64(time.Second), "a video's: 60 s")
	requireJobsFree(t, b)
}

// S: a sticker whose render would run past its timeout (shortened here) is
// stopped there: noted "could not be processed", answered from its note,
// and its slot is free at once, so the next sticker is watched.
func TestVideoSticker_ARenderPastItsTimeoutIsNotWatched(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := stickerBot(t)
	standInVideoTools(t)
	prev := stickerSheetTimeout
	stickerSheetTimeout = 300 * time.Millisecond
	t.Cleanup(func() { stickerSheetTimeout = prev })
	var renders atomic.Int32
	standSheet := videoSheet
	videoSheet = func(ctx context.Context, path string, p mediaProbe, spec sheetSpec) ([]byte, []float64, error) {
		if renders.Add(1) == 1 {
			select { // a render that would run on: its timeout ends it
			case <-ctx.Done():
				return nil, nil, fmt.Errorf("ffmpeg: %w", ctx.Err())
			case <-time.After(20 * time.Second):
				return nil, nil, fmt.Errorf("%w: the render was never stopped", errToolFailed)
			}
		}
		return standSheet(ctx, path, p, spec)
	}
	files.put("s82", standInClip)
	files.put("s83", standInClip)
	start := time.Now()
	b.handleUpdate(context.Background(), nil, stickerUpdate(82, len(standInClip)))
	waitAllIdle(t, b)
	took := time.Since(start)

	note := "[Video sticker 0:05, 0.1 MB: not watched — could not be processed]"
	row := rowOf(t, b, shopChat, 82)
	assert.Equal(t, []MediaNote{{TelegramMessageID: 82, Note: note}}, row.MediaNotes)
	assert.Nil(t, row.ImageFileIDs)
	assert.Less(t, took, 5*time.Second, "stopped at its timeout")
	require.Len(t, stub.requestBetas(), 1, "answered from its note")
	assert.Equal(t, []string{"text:" + note, "text:Sent a sticker: 🙂"}, lastBlocks(t, stub, 0))
	assert.Zero(t, len(stickerJobSlots), "its slot is free")

	b.handleUpdate(context.Background(), nil, stickerUpdate(83, len(standInClip)))
	waitAllIdle(t, b)
	assert.Equal(t, []string{"Video sticker (0:05, 6 frames; no lookups)"}, rowOf(t, b, shopChat, 83).ImageLabels, "the next sticker is watched")
	requireJobsFree(t, b)
}

// Scoped Task 6 r3 SS3, adopted (round 4, F2): a sticker's update ends
// while its real render runs (a real ffmpeg through runToolCmd, its
// timeout the default 15 s): the run ends with it, its tool slot free
// within the kill's bounded wait, not at the timeout; then the update
// ends, and no job holds anything. The render's context is its update's.
func TestVideoSticker_ItsUpdateEndingEndsItsRealRender(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	b, _, _, files := stickerBot(t)
	standInVideoTools(t)
	toolSlotsFor(t, 2)
	require.Equal(t, 15*time.Second, stickerSheetTimeout)
	entered := make(chan struct{})
	ended := make(chan time.Time, 1)
	videoSheet = func(ctx context.Context, path string, p mediaProbe, spec sheetSpec) ([]byte, []float64, error) {
		close(entered)
		err := longToolRun(ctx, nil) // a real ffmpeg, 20 s unless its context ends
		ended <- time.Now()
		return nil, nil, err
	}
	files.put("s97", standInClip)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(ctx, nil, stickerUpdate(97, len(standInClip)))
	}()
	await(t, entered, "the sticker's render")
	require.Eventually(t, func() bool { return len(toolSlots) == 1 }, 10*time.Second, time.Millisecond, "its run holds a tool slot")
	time.Sleep(300 * time.Millisecond)
	cancelled := time.Now()
	cancel()
	at := await(t, ended, "the run's end")
	freed := at.Sub(cancelled)
	t.Logf("the run ended %v after its update did (the sticker's timeout %v)", freed.Round(time.Millisecond), stickerSheetTimeout)
	assert.Less(t, freed, toolWaitDelay+2*time.Second, "the run ends with its update")
	assert.Eventually(t, func() bool { return len(toolSlots) == 0 }, 5*time.Second, time.Millisecond, "its tool slot is free")
	await(t, done, "the update's end")
	waitAllIdle(t, b)
	requireJobsFree(t, b)
}
