package main

// H-C2 batch B2b, HC2-9, the byte cap: a frame lookup's runs may write
// 512 KiB at most, every other run 8 MiB as before; a lookup whose image
// comes out heavier is rendered once more, at a lower JPEG quality, in the
// same hold of the slot and within the same deadline; one still over the
// cap could not be looked at.

import (
	"bytes"
	"context"
	"fmt"
	"image/jpeg"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The ruling's numbers: a lookup's runs have the lower limit, its probe as
// its render; every other run the shared one.
func TestOutputLimit_ALookupsRunsMayWriteLess(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assert.Equal(t, 512<<10, lookupOutputLimit, "the controller's ruling: 512 KiB")
	assert.Equal(t, 8<<20, toolOutputLimit)
	assert.Equal(t, toolOutputLimit, outputLimit(context.Background()), "a video's probe, its render, its scan")
	assert.Equal(t, lookupOutputLimit, outputLimit(lookupRun(context.Background())), "a lookup's")
	within, cancel := context.WithTimeout(lookupRun(context.Background()), time.Minute)
	defer cancel()
	assert.Equal(t, lookupOutputLimit, outputLimit(within), "and under a context made from it, as renderSheet's is")
	assert.Equal(t, 3, sheetQuality)
	assert.Equal(t, 24, lookupRetryQuality, "the measurement's: TestRenderSheet_ANoiseFramesBytesByQuality")
}

// The limit is the run's: real ffmpeg writing raw frames of 512 KiB each.
// A lookup's run may write one; a byte more and it is killed, with
// errToolOutputTooLarge. The same two frames pass in any other run.
func TestRunTool_ALookupsRunIsKilledPastItsLimit(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	raw := func(frames string) []string {
		return []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-filter_threads", "1", "-f", "lavfi", "-i", "testsrc2=size=1024x512:rate=1",
			"-frames:v", frames, "-threads", "1", "-f", "rawvideo", "-pix_fmt", "gray", "pipe:1"}
	}
	lookup := lookupRun(context.Background())
	out, err := runTool(lookup, "ffmpeg", inputDir(t), "", raw("1"))
	require.NoError(t, err, "exactly 512 KiB passes")
	assert.Len(t, out, lookupOutputLimit)

	start := time.Now()
	out, err = runTool(lookup, "ffmpeg", inputDir(t), "", raw("2"))
	assert.ErrorIs(t, err, errToolOutputTooLarge)
	assert.Nil(t, out)
	assert.Less(t, time.Since(start), 10*time.Second, "the process is killed, not drained")

	out, err = runTool(context.Background(), "ffmpeg", inputDir(t), "", raw("2"))
	require.NoError(t, err, "any other run keeps the shared limit")
	assert.Len(t, out, 2*lookupOutputLimit)
}

// The JPEG's quality is the spec's: -q:v 3 for every image unless the spec
// names another, as a lookup's second render does; one out of mjpeg's
// range never reaches ffmpeg.
func TestRenderArgs_TheJPEGsQuality(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	probe := mediaProbe{Format: "mov,mp4,m4a,3gp,3g2,mj2", Codec: "h264", Duration: 5, Width: 320, Height: 240}
	quality := func(q int) string {
		plan, err := planSheet(probe, sheetSpec{Start: 1, End: 1, Frames: 1, MaxEdge: maxImageEdge, Quality: q})
		require.NoError(t, err)
		args := renderArgs("/in/media", plan, "", 1)
		for i, arg := range args {
			if arg == "-q:v" {
				return args[i+1]
			}
		}
		return ""
	}
	assert.Equal(t, "3", quality(0), "every image the bot renders")
	assert.Equal(t, "24", quality(lookupRetryQuality), "a lookup's second render")
	assert.Equal(t, "2", quality(2))
	assert.Equal(t, "31", quality(31))
	for _, q := range []int{-1, 1, 32, 100} {
		_, err := planSheet(probe, sheetSpec{Start: 1, End: 1, Frames: 1, MaxEdge: maxImageEdge, Quality: q})
		assert.ErrorIs(t, err, errInvalidSheet, "quality %d", q)
	}
}

// overTheCap makes each render of tools fail as a run past its output
// limit does while over reports its spec to be, having held the slot for
// 3 s by the shares' clock, and records each render's deadline and whether
// the lookup slot was held.
type capRenders struct {
	deadlines []time.Time
	slotHeld  []bool
}

func overTheCap(tools *lookupTools, over func(sheetSpec) bool) *capRenders {
	r := &capRenders{}
	tools.set(nil, nil, func(ctx context.Context, _ string, spec sheetSpec) error {
		deadline, _ := ctx.Deadline()
		r.deadlines = append(r.deadlines, deadline)
		r.slotHeld = append(r.slotHeld, len(lookupSlots) == 1)
		shareClock.Advance(3 * time.Second)
		if over(spec) {
			return fmt.Errorf("ffmpeg: %w", errToolOutputTooLarge)
		}
		return nil
	})
	return r
}

// A lookup whose image is over the cap at the first quality is rendered
// once more, at lookupRetryQuality and otherwise as before: in the same
// hold of the slot, within the same deadline, with no second probe; its
// asker's share is charged both renders, and its video's sender's videos'
// share with it (R2-1, R3-1); the model gets the second image, and the log
// says so.
func TestViewFrames_AnImageOverTheCapIsRenderedOnceMoreCoarser(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	logged := captureInfoLocked(t)
	b := lookupBot(t, nil)
	tools := standInLookupTools(t)
	k := chatKey(42)
	standInVideo(t, b, k, 10)
	renders := overTheCap(tools, func(spec sheetSpec) bool { return spec.Quality == 0 })

	text, budget := lookAs(t, b, k, alice.ID)

	assert.Equal(t, lookedAt, text)
	require.Equal(t, int32(2), tools.renders.Load(), "rendered twice")
	assert.Equal(t, int32(1), tools.probes.Load(), "probed once")
	first, second := tools.specs[0], tools.specs[1]
	assert.Zero(t, first.Quality, "the first at every image's quality")
	assert.Equal(t, lookupRetryQuality, second.Quality, "the second coarser")
	second.Quality = 0
	assert.Equal(t, first, second, "and otherwise the same render")
	assert.Equal(t, []bool{true, true}, renders.slotHeld, "both in the lookup's hold of the slot")
	require.False(t, renders.deadlines[0].IsZero())
	assert.Equal(t, renders.deadlines[0], renders.deadlines[1], "and within the same deadline")
	assert.Equal(t, 300.0-6, shareLeft(lookupPerson(alice.ID)), "both renders' time is charged to the asker's share")
	assert.Equal(t, 300.0-6, videoShareLeft(lookupPerson(customer.ID)), "and to the video's sender's videos' share")
	assert.Equal(t, 1, budget.used, "one lookup")
	assert.Contains(t, logged.String(), "its image was over 512 KiB; rendered once more at a lower quality")
	assert.Zero(t, len(lookupSlots))
}

// Over the cap again, the lookup could not be looked at, through
// errToolOutputTooLarge as before: no third render, and no refusal for
// good. A render that fails any other way is not run again.
func TestViewFrames_AnImageOverTheCapTwiceCouldNotBeLookedAt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	_ = captureInfoLocked(t)
	errs := captureErrors(t)
	b := lookupBot(t, nil)
	tools := standInLookupTools(t)
	k := chatKey(42)
	standInVideo(t, b, k, 10)
	overTheCap(tools, func(sheetSpec) bool { return true })

	text, budget := lookAs(t, b, k, alice.ID)

	assert.Equal(t, "video v1 could not be looked at just now", text)
	assert.Equal(t, int32(2), tools.renders.Load(), "one more render, no more")
	assert.False(t, budget.refused, "the tools stay on")
	assert.Contains(t, errs.String(), errToolOutputTooLarge.Error(), "the error is logged, for the operator")

	tools.set(nil, fmt.Errorf("%w: ffmpeg: exit status 1", errToolFailed), nil)
	text, _ = lookAs(t, b, k, alice.ID)
	assert.Equal(t, "video v1 could not be looked at just now", text)
	assert.Equal(t, int32(3), tools.renders.Load(), "a render that failed another way is not run again")
}

// jpegSize is the width and height of a JPEG.
func jpegSize(t *testing.T, data []byte) (int, int) {
	t.Helper()
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	require.NoError(t, err, "a decodable JPEG")
	return cfg.Width, cfg.Height
}

// lossless is a clip of two w×h frames that the geq expressions lum, cb
// and cr draw, kept whole (H.264, lossless).
func lossless(t *testing.T, w, h int, lum, cb, cr string) string {
	t.Helper()
	return ffmpegFixture(t, "-f", "lavfi", "-i",
		fmt.Sprintf("nullsrc=size=%dx%d:rate=1:duration=2,geq=lum='%s':cb='%s':cr='%s'", w, h, lum, cb, cr),
		"-c:v", "libx264", "-preset", "ultrafast", "-qp", "0", "-pix_fmt", "yuv420p", "-f", "mp4")
}

// noiseClip is a clip of noise: every sample of every plane a random
// value, as blind Task 7 r1 #3's frame was.
func noiseClip(t *testing.T, w, h int) string {
	t.Helper()
	return lossless(t, w, h, "random(1)*255", "random(2)*255", "random(3)*255")
}

// starkNoiseClip is a clip made to be heavier than noise: every sample of
// every plane the lowest value or the highest, at random.
func starkNoiseClip(t *testing.T, w, h int) string {
	t.Helper()
	return lossless(t, w, h, "round(random(1))*255", "round(random(2))*255", "round(random(3))*255")
}

// The measurement behind lookupRetryQuality (the brief's: blind Task 7 r1
// #3's noise frame, at the largest lookup size): what one frame of noise
// weighs as the bot renders it, at each JPEG quality, at 1568×784, the
// most pixels an image of the bot's has (maxImageEdge by maxImageTokens),
// and at 1280×720, which weighs at -q:v 3 about what blind's frame did.
// At every image's quality the largest is over a lookup's limit, and at
// lookupRetryQuality it is under it with a twentieth to spare at least: a
// noise frame's second render fits. The log has the table. (A frame of
// 1280×720 is under the limit at a finer second quality than 24, but the
// quality is one, for the largest.)
//
// Noise is not the heaviest picture there is: a frame of samples that are
// each the lowest value or the highest is over the limit at the second
// quality too, so its lookup could not be looked at
// (TestViewFrames_AFrameHeavierThanNoiseCouldNotBeLookedAt). The log has
// what it weighs at the coarsest quality as well.
func TestRenderSheet_ANoiseFramesBytesByQuality(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	for _, c := range []struct {
		name      string
		clip      func(t *testing.T, w, h int) string
		w, h      int
		qualities []int
		fits      bool // at lookupRetryQuality
	}{
		{"noise", noiseClip, 1568, 784, []int{2, 3, 5, 8, 12, 16, 20, 22, 23, 24, 28, 31}, true},
		{"noise", noiseClip, 1280, 720, []int{sheetQuality, lookupRetryQuality}, true},
		{"stark noise", starkNoiseClip, 1568, 784, []int{sheetQuality, lookupRetryQuality, maxSheetQuality}, false},
	} {
		path := c.clip(t, c.w, c.h)
		probe, err := probeMedia(context.Background(), path, "video")
		require.NoError(t, err)
		bytesAt := map[int]int{}
		prev := 0
		for _, q := range c.qualities {
			jpeg, _, err := renderSheet(context.Background(), path, probe, sheetSpec{Start: 0.5, End: 0.5, Frames: 1, MaxEdge: maxImageEdge, Threads: lookupThreads, Quality: q})
			require.NoError(t, err, "%s, quality %d", c.name, q)
			w, h := jpegSize(t, jpeg)
			require.Equal(t, [2]int{c.w, c.h}, [2]int{w, h}, "the frame at its own size")
			bytesAt[q] = len(jpeg)
			t.Logf("%s %dx%d at -q:v %2d: %7d bytes (%4d KiB)", c.name, w, h, q, len(jpeg), len(jpeg)>>10)
			if prev != 0 {
				assert.Less(t, len(jpeg), prev, "a coarser quality weighs less")
			}
			prev = len(jpeg)
		}
		plain, _, err := renderSheet(context.Background(), path, probe, sheetSpec{Start: 0.5, End: 0.5, Frames: 1, MaxEdge: maxImageEdge, Threads: lookupThreads})
		require.NoError(t, err)
		assert.Len(t, plain, bytesAt[sheetQuality], "no quality named: every image's")
		assert.Greater(t, bytesAt[sheetQuality], lookupOutputLimit, "%s is over a lookup's limit at the first quality", c.name)
		if c.fits {
			assert.Less(t, bytesAt[lookupRetryQuality], lookupOutputLimit*95/100, "and fits at the second")
		} else {
			assert.Greater(t, bytesAt[lookupRetryQuality], lookupOutputLimit, "and at the second too")
		}
	}
}

// lookupRender is one render of a real lookup: the quality asked, what
// came out, and how it ended.
type lookupRender struct {
	quality, bytes int
	err            error
}

// realLookup looks at 0:00.5 of the clip at path through the real tools
// (the caller has required them), as a lookup of a stored video does, and
// returns what the model gets and each render made.
func realLookup(t *testing.T, path string) (text string, jpeg []byte, isErr bool, renders []lookupRender) {
	t.Helper()
	freshLookupShares(t)
	b := lookupBot(t, nil)
	k := chatKey(42)
	clip, err := os.ReadFile(path) // #nosec G304 -- a fixture this test made
	require.NoError(t, err)
	probe, err := probeMedia(context.Background(), path, "video")
	require.NoError(t, err)
	lookupVideo(t, b, k, 10, clip, probe)
	realSheet := videoSheet
	t.Cleanup(func() { videoSheet = realSheet })
	videoSheet = func(ctx context.Context, path string, probe mediaProbe, spec sheetSpec) ([]byte, []float64, error) {
		jpeg, times, err := realSheet(ctx, path, probe, spec)
		renders = append(renders, lookupRender{spec.Quality, len(jpeg), err})
		return jpeg, times, err
	}
	text, jpeg, isErr = b.viewFrames(inTurnReadingAll(t.Context(), t, b), k, viewFramesInput{Video: "v1", Start: 0.5, End: 0.5, Count: 1}, b.newLookupBudget())
	return text, jpeg, isErr, renders
}

// Real ffmpeg, a real lookup (the brief's Docker test; it runs wherever
// ffmpeg is): a frame of noise at the largest size. Its first render is
// killed past 512 KiB; the second, at lookupRetryQuality, fits, as the
// measurement predicts, and is what the model gets.
func TestViewFrames_ANoiseFramesLookupFitsAtItsSecondRender(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	logged := captureInfoLocked(t)
	_ = captureErrors(t)

	text, jpeg, isErr, renders := realLookup(t, noiseClip(t, 1568, 784))

	require.Len(t, renders, 2, "rendered twice: %s", text)
	assert.Zero(t, renders[0].quality)
	assert.ErrorIs(t, renders[0].err, errToolOutputTooLarge, "the first render was killed past the limit")
	assert.Equal(t, lookupRetryQuality, renders[1].quality)
	require.NoError(t, renders[1].err)
	assert.Equal(t, "frame at 0:00.5, lookups left: 5", text)
	assert.False(t, isErr)
	assert.Len(t, jpeg, renders[1].bytes, "the model gets the second render's image")
	assert.LessOrEqual(t, len(jpeg), lookupOutputLimit)
	assert.Greater(t, len(jpeg), lookupOutputLimit/2, "a frame of noise all the same")
	w, h := jpegSize(t, jpeg)
	assert.Equal(t, [2]int{1568, 784}, [2]int{w, h}, "at its full size")
	assert.Contains(t, logged.String(), "rendered once more at a lower quality")
	t.Logf("a %dx%d frame of noise: over %d KiB at -q:v %d, %d KiB at -q:v %d", w, h, lookupOutputLimit>>10, sheetQuality, len(jpeg)>>10, lookupRetryQuality)
}

// Real ffmpeg, a real lookup of a frame made heavier than noise, at the
// largest size: both renders are killed past 512 KiB, the second at
// lookupRetryQuality, there is no third, and the model reads that the
// video could not be looked at: no image over the limit reaches it.
func TestViewFrames_AFrameHeavierThanNoiseCouldNotBeLookedAt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	_ = captureInfoLocked(t)
	errs := captureErrors(t)

	text, jpeg, isErr, renders := realLookup(t, starkNoiseClip(t, 1568, 784))

	require.Len(t, renders, 2, "rendered twice, and no more: %s", text)
	assert.Zero(t, renders[0].quality)
	assert.ErrorIs(t, renders[0].err, errToolOutputTooLarge)
	assert.Equal(t, lookupRetryQuality, renders[1].quality)
	assert.ErrorIs(t, renders[1].err, errToolOutputTooLarge, "over the limit at the second quality too")
	assert.Equal(t, "video v1 could not be looked at just now", text)
	assert.True(t, isErr)
	assert.Nil(t, jpeg, "no image")
	assert.Contains(t, errs.String(), errToolOutputTooLarge.Error())
}
