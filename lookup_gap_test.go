package main

// H-C2 batch B2b, HC2-9, the keyframe-gap check (a screen for ordinary
// videos with few keyframes, not a bound on a crafted file's decode:
// maxLookupKeyframeGap): a video's intake scans its
// keyframes and its record keeps its longest keyframe gap (the stretch
// before the first keyframe and the one after the last among them); a
// failed scan records the video's whole length; a lookup into a video
// whose gap is over 20 s is refused before the slot, with the tools left
// on; a record from before the column (NULL) is let through.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// productionKeyframeGap is production's videoKeyframeGap: the real scan.
var productionKeyframeGap = videoKeyframeGap

// The test binary's keyframe scan finds a gap of 0 and runs no tool
// (init), so a test that stands in for a video job's probe and render, or
// that counts or holds the tools' runs, sees no ffprobe run it did not
// ask for. A test of the scan asks for one: keyframeScan.
func init() { videoKeyframeGap = noKeyframeScan }

func noKeyframeScan(context.Context, string, mediaProbe) (float64, error) { return 0, nil }

// keyframeScan makes scan the keyframe scan of every video job of the
// test: productionKeyframeGap for the real one.
func keyframeScan(t *testing.T, scan func(ctx context.Context, path string, probe mediaProbe) (float64, error)) {
	t.Helper()
	prev := videoKeyframeGap
	videoKeyframeGap = scan
	t.Cleanup(func() { videoKeyframeGap = prev })
}

// withKeyframeGap sets the keyframe gap v's record holds: gap seconds, or
// NULL, as a record stored before the column was, for nil.
func withKeyframeGap(t *testing.T, b *Bot, v Video, gap any) {
	t.Helper()
	require.NoError(t, b.db.Model(&Video{}).Where("id = ?", v.ID).Update("keyframe_gap", gap).Error)
}

// The gap's arithmetic, on a scan's output as ffprobe writes it
// ("<seconds>,<flags>" a packet): the stretch from the video's start to
// its first keyframe, each stretch between two keyframes, and the stretch
// from the last keyframe to the video's end; times counted from the
// video's first frame; no keyframe, no gap (ok false: the caller takes the
// video's length).
func TestLongestKeyframeGap(t *testing.T) {
	lines := func(l ...string) []byte {
		var out []byte
		for _, line := range l {
			out = append(out, line+"\n"...)
		}
		return out
	}
	for name, c := range map[string]struct {
		out             []byte
		start, duration float64
		want            float64
		none            bool
	}{
		"the head: the first keyframe 5 s in":     {out: lines("0.000000,___", "5.000000,K__", "6.000000,K__"), duration: 7, want: 5},
		"the middle: 7 s between two keyframes":   {out: lines("0.000000,K__", "2.000000,K__", "5.000000,___", "9.000000,K__", "10.000000,K__"), duration: 10.5, want: 7},
		"the tail: 29 s after the last keyframe":  {out: lines("0.000000,K__", "1.000000,K__", "2.000000,___"), duration: 30, want: 29},
		"one keyframe, at the start (blind R5's)": {out: lines("0.000000,K__", "0.100000,___", "39.900000,___"), duration: 40, want: 40},
		"no keyframe":                                 {out: lines("0.000000,___", "1.000000,___"), duration: 9, none: true},
		"no output":                                   {duration: 9, none: true},
		"nothing a scan writes":                       {out: []byte("{\"packets\": []}\n\nK\n,K__\nK__,1.000000\n"), duration: 9, none: true},
		"packets in decoding order":                   {out: lines("0.000000,K__", "8.000000,K__", "3.000000,K__", "5.000000,___"), duration: 9, want: 5},
		"a file's clock that starts at 10 s":          {out: lines("10.000000,K__", "12.000000,K__"), start: 10, duration: 5, want: 3},
		"a keyframe before the video's first frame":   {out: lines("-0.500000,K__", "2.000000,K__"), duration: 3, want: 2},
		"a keyframe with no time widens the gap":      {out: lines("0.000000,K__", "N/A,K__", "6.000000,K__"), duration: 7, want: 6},
		"a keyframe at no finite time":                {out: lines("0.000000,K__", "inf,K__", "nan,K__", "4.000000,K__"), duration: 5, want: 4},
		"Windows line ends, older flags, more fields": {out: []byte("0.000000,K_\r\n1.500000,KD_\r\n\r\n2.000000,__\r\n4.000000,K__,side data\r\n"), duration: 5, want: 2.5},
		"an unknown duration: no last stretch":        {out: lines("0.000000,K__", "3.000000,K__"), duration: 0, want: 3},
		"a duration short of the last keyframe":       {out: lines("0.000000,K__", "3.000000,K__"), duration: 2, want: 3},
		"to the millisecond: 20 s is 20 s":            {out: lines("0.000000,K__", "12.200000,K__", "32.200000,K__"), duration: 33, want: 20},
	} {
		gap, ok := longestKeyframeGap(c.out, c.start, c.duration)
		assert.Equal(t, !c.none, ok, name)
		assert.Equal(t, c.want, gap, name)
	}
	later, earlier := 32.2, 12.2
	assert.Greater(t, later-earlier, 20.0, "why it is rounded: the difference of two of ffprobe's times is off by the float's error")
}

// The scan's ffprobe run: the stream a render decodes alone (V:0, as
// renderArgs maps it), each packet's time and flags and nothing else, the
// probed demuxer pinned and the only one allowed, one thread, and no
// output option that decodes.
func TestKeyframeScanArgs(t *testing.T) {
	assert.Equal(t, []string{"-hide_banner", "-loglevel", "error", "-max_alloc", "134217728",
		"-protocol_whitelist", "file", "-format_whitelist", "mov", "-f", "mov", "-codec_whitelist", probeCodecs,
		"-max_pixels", "16777216", "-max_streams", "32", "-threads", "1", "-i", "file:/in/media",
		"-select_streams", "V:0", "-show_entries", "packet=pts_time,flags", "-of", "csv=p=0"},
		keyframeScanArgs("/in/media", "mov"))
	assert.Contains(t, renderArgs("/in/media", sheetPlan{demuxer: "mov"}, "", 1), "0:V:0", "the stream a render decodes")
	assert.Equal(t, 10*time.Second, keyframeTimeout)
	assert.Equal(t, 20.0, maxLookupKeyframeGap, "the controller's ruling: 20 s")
}

// A video's intake records what its scan found, and what a scan that
// failed leaves: the video's whole length, logged, the video watched all
// the same. The scan is given the job's own copy of the download and the
// probe's result, and is no lookup's run: every other run's nice level and
// output limit.
func TestHandleMediaMessage_AVideosKeyframeGapIsRecorded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, c := range map[string]struct {
		gap    float64
		err    error
		want   float64
		logged string
	}{
		"the scan's gap":             {gap: 7.5, want: 7.5},
		"no gap at all":              {gap: 0, want: 0},
		"a gap over the bound":       {gap: 21, want: 21},
		"the scan failed":            {err: fmt.Errorf("%w: ffprobe: exit status 1", errToolFailed), want: 5, logged: "its keyframes could not be scanned"},
		"the scan ran out of output": {err: fmt.Errorf("ffprobe: %w", errToolOutputTooLarge), want: 5, logged: "its keyframes could not be scanned"},
		"the scan ran out of time":   {err: fmt.Errorf("ffprobe: %w", context.DeadlineExceeded), want: 5, logged: "its keyframes could not be scanned"},
		"the scan found no keyframe": {err: errNoKeyframe, want: 5, logged: "its keyframes could not be scanned"},
	} {
		t.Run(name, func(t *testing.T) {
			b, stub, _, files := videoTurnBot(t)
			logged := captureInfoLocked(t)
			standInVideoTools(t)
			var scans []mediaProbe
			keyframeScan(t, func(ctx context.Context, path string, probe mediaProbe) (float64, error) {
				data, err := os.ReadFile(path)
				assert.NoError(t, err)
				assert.Equal(t, standInClip, data, "the job's own copy of the download")
				assert.Equal(t, toolNice, niceOf(ctx), "no lookup's run")
				assert.Equal(t, toolOutputLimit, outputLimit(ctx))
				scans = append(scans, probe)
				return c.gap, c.err
			})
			files.put("v40", standInClip)

			b.handleUpdate(context.Background(), nil, privateVideo(40, "what happens in it?", models.Video{Duration: 5}))
			waitAllIdle(t, b)

			assert.Equal(t, []mediaProbe{{Format: "mov,mp4,m4a,3gp,3g2,mj2", Codec: "h264", Duration: 5, Width: 320, Height: 240}}, scans, "one scan, of what the probe found")
			videos := liveVideos(t, b, chatKey(ownerChat))
			require.Len(t, videos, 1)
			require.NotNil(t, videos[0].KeyframeGap, "a new record always holds one")
			assert.Equal(t, c.want, *videos[0].KeyframeGap)
			assert.Len(t, rowOf(t, b, chatKey(ownerChat), 40).ImageLabels, 1, "watched")
			require.Len(t, stub.requestBetas(), 1)
			if c.logged == "" {
				assert.NotContains(t, logged.String(), "keyframes")
			} else {
				assert.Contains(t, logged.String(), c.logged)
				assert.Contains(t, logged.String(), "its whole length, 5.0 s, counts as its keyframe gap")
			}
			requireJobsFree(t, b)
		})
	}
}

// A video sticker is not scanned: nothing of it is kept, and it has no
// lookups.
func TestHandleMediaMessage_AStickerIsNotScanned(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, files := videoTurnBot(t)
	_ = captureInfoLocked(t)
	tools := standInVideoTools(t)
	keyframeScan(t, func(context.Context, string, mediaProbe) (float64, error) {
		t.Error("a sticker's keyframes were scanned")
		return 0, nil
	})
	files.put("s59", standInClip)

	b.handleUpdate(context.Background(), nil, stickerUpdate(59, len(standInClip)))
	waitAllIdle(t, b)

	assert.Equal(t, int32(1), tools.renders.Load(), "its sheet was rendered")
	var records int64
	require.NoError(t, b.db.Unscoped().Model(&Video{}).Count(&records).Error)
	assert.Zero(t, records)
}

// A database from before the column has no keyframe_gap; the migration
// adds it, nullable. A video stored before reads NULL, and its lookups go
// on as they did; one saved after stores its gap and reads it back; and a
// deleted video's tombstone keeps none.
func TestVideo_TheMigrationAddsItsKeyframeGapColumn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	_ = captureInfoLocked(t)
	b := lookupBot(t, nil)
	tools := standInLookupTools(t)
	k := chatKey(42)
	old, _ := standInVideo(t, b, k, 10)
	require.NoError(t, b.db.Exec("ALTER TABLE videos DROP COLUMN keyframe_gap").Error)
	require.False(t, hasColumn(t, b, "videos", "keyframe_gap"), "a database from before")

	require.NoError(t, b.db.AutoMigrate(schemaModels()...)) // this build's migration, at its start

	require.True(t, hasColumn(t, b, "videos", "keyframe_gap"), "the column is added")
	var raw []map[string]any
	require.NoError(t, b.db.Raw("SELECT keyframe_gap FROM videos WHERE id = ?", old.ID).Scan(&raw).Error)
	require.Len(t, raw, 1)
	assert.Nil(t, raw[0]["keyframe_gap"], "NULL on the old record")
	found, err := b.findVideo(k, old.Ref)
	require.NoError(t, err)
	assert.Nil(t, found.KeyframeGap)
	text, _, isErr := b.viewFrames(inTurnReadingAll(t.Context(), t, b), k, viewFramesInput{Video: old.Ref, Start: 1, End: 1, Count: 1}, b.newLookupBudget())
	assert.Equal(t, lookedAt, text, "an old record's lookups go on")
	assert.False(t, isErr)
	assert.Equal(t, int32(1), tools.renders.Load())

	probe := mp4Probe()
	probe.KeyframeGap = 12.25
	fresh, err := b.saveVideo(k, 11, "video", standInClip, probe)
	require.NoError(t, err)
	stored := videoRecord(t, b, fresh.ID)
	require.NotNil(t, stored.KeyframeGap)
	assert.Equal(t, 12.25, *stored.KeyframeGap, "a new record keeps its gap through a reload")

	require.NoError(t, b.deleteVideos([]Video{fresh}))
	tombstone := videoRecord(t, b, fresh.ID)
	require.True(t, tombstone.DeletedAt.Valid)
	assert.Nil(t, tombstone.KeyframeGap, "a tombstone keeps none")
}

// A record's numbers must be storable: a gap that is no finite number of
// seconds, or below 0, is refused with the rest (finiteVideo).
func TestSaveVideo_RefusesAKeyframeGapThatIsNoNumber(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	for _, gap := range []float64{-1, math.NaN(), math.Inf(1)} {
		probe := mp4Probe()
		probe.KeyframeGap = gap
		_, err := b.saveVideo(chatKey(42), 10, "video", videoBytes(10), probe)
		assert.ErrorContains(t, err, "its probed numbers are not finite", "%v", gap)
	}
}

// A lookup into a video whose longest keyframe gap is over 20 s is
// refused, with the fixed text, before the slot (which the test holds, so
// a lookup that asked for it would wait out its deadline), whatever frames
// it asks for: nothing is probed or rendered, and no share is read or
// charged. It used one of the call's lookups, as every call does, and is
// no refusal for good: the tools stay on. A gap of 20 s exactly, none, and
// a record from before the column are let through.
func TestViewFrames_AVideoWithAKeyframeGapOverTheBoundIsRefusedBeforeTheSlot(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, c := range map[string]struct {
		gap     any
		refused bool
	}{
		"20.001 s":                         {20.001, true},
		"a minute":                         {60.0, true},
		"20 s exactly":                     {20.0, false},
		"none":                             {0.0, false},
		"NULL: a record before the column": {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			freshLookupShares(t)
			logged := captureInfoLocked(t)
			shortLookupDeadline(t, 4*time.Second)
			b := lookupBot(t, nil)
			tools := standInLookupTools(t)
			k := chatKey(42)
			v, _ := standInVideo(t, b, k, 10)
			withKeyframeGap(t, b, v, c.gap)
			holdsSlot(tools, 3*time.Second)
			budget := b.newLookupBudget()
			inTurn := inTurnOf(t.Context(), t, b, alice.ID)
			if c.refused {
				lookupSlots <- struct{}{} // the slot is taken
				t.Cleanup(func() { <-lookupSlots })
			}
			var shareReads atomic.Int32 // renderLookup's first step reads the share's clock
			lookupShareClock = func() time.Duration {
				shareReads.Add(1)
				return shareClock.Monotonic()
			}
			t.Cleanup(func() { lookupShareClock = shareClock.Monotonic })
			start := time.Now()

			for _, in := range []viewFramesInput{{Video: "v1", Start: 1, End: 1, Count: 1}, {Video: "v1", Start: 0, End: 4, Count: 4}} {
				text, jpeg, isErr := b.viewFrames(inTurn, k, in, budget)
				if !c.refused {
					assert.True(t, len(jpeg) > 0 && !isErr, "looked at: %s", text)
					continue
				}
				assert.Equal(t, "video v1 cannot be looked at frame by frame; answer from its sheet", text)
				assert.True(t, isErr)
				assert.Nil(t, jpeg)
			}

			assert.Equal(t, 2, budget.used, "each call used one of the call's lookups")
			assert.False(t, budget.refused, "no refusal for good: the tools stay on")
			if c.refused {
				assert.Zero(t, shareReads.Load(), "refused before the render's first step: no share read, no slot asked for")
				assert.Less(t, time.Since(start), 2*time.Second, "and at once: a lookup that waited for the slot would wait its deadline out")
				assert.Zero(t, tools.probes.Load()+tools.renders.Load(), "nothing probed or rendered")
				assert.Equal(t, lookupShareSize, shareLeft(lookupPerson(alice.ID)), "and no share charged")
				assert.Zero(t, sharesHeld()+videoSharesHeld(), "the asker's or the videos'")
				assert.Equal(t, 2, strings.Count(logged.String(), ": keyframe gap ("), "each call's log line names the outcome")
			} else {
				assert.Equal(t, int32(2), tools.renders.Load())
			}
		})
	}
}

// The gap's refusal comes after the checks that a lookup may name the
// video at all, so it tells nothing of a video the turn may not look at: a
// video out of the turn's scope, or no longer live, reads as it did.
func TestViewFrames_TheKeyframeGapIsReadOnlyOfAVideoTheTurnMayLookAt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureInfoLocked(t)
	b := lookupBot(t, nil)
	standInLookupTools(t)
	k := chatKey(42)
	v, _ := standInVideo(t, b, k, 10)
	withKeyframeGap(t, b, v, 60.0)
	in := viewFramesInput{Video: "v1", Start: 1, End: 1, Count: 1}

	outOfScope := context.WithValue(t.Context(), turnKey{}, &chatTurn{lookupScope: lookupScopeOf(nil)})
	text, _, _ := b.viewFrames(outOfScope, k, in, b.newLookupBudget())
	assert.Equal(t, fmt.Sprintf(lookupNotRecent, "v1"), text)

	inTurn := inTurnReadingAll(t.Context(), t, b)
	b.buryMessages(k, []int{v.TelegramMessageID})
	text, _, _ = b.viewFrames(inTurn, k, in, b.newLookupBudget())
	assert.Equal(t, fmt.Sprintf(lookupGone, "v1"), text)
}

// sparseClip is blind R5's recipe: a 24 s clip (H.264, 320×240, 10 fps)
// whose only keyframe is its first frame, with a sound track, whose
// packets are all keyframes and must not count.
func sparseClip(t *testing.T) string {
	t.Helper()
	return ffmpegFixture(t, "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=10:duration=24", "-f", "lavfi", "-i", "sine=frequency=440:duration=24",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-x264-params", "keyint=100000:scenecut=0", "-c:a", "aac", "-f", "mp4")
}

// steadyClip is an ordinary 24 s clip (H.264, 320×240, 10 fps, B-frames):
// a keyframe every 2 s.
func steadyClip(t *testing.T) string {
	t.Helper()
	return ffmpegFixture(t, "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=10:duration=24",
		"-c:v", "libx264", "-preset", "veryfast", "-bf", "2", "-pix_fmt", "yuv420p", "-g", "20", "-keyint_min", "20", "-sc_threshold", "0", "-f", "mp4")
}

// The real scan (ffprobe, in the sandbox where there is one) of real
// files: the one keyframe of blind R5's recipe leaves the whole length as
// the gap, its sound track's packets not counted; a keyframe every 2 s
// leaves 2 s, B-frames and all; a short clip with one keyframe its own
// length; a WebM's and a GIF's as their keyframes lie (a GIF has one, its
// first frame). Every one decodes nothing, and its output is a few bytes a
// packet.
func TestKeyframeGap_OfRealVideos(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	for name, c := range map[string]struct {
		clip func(t *testing.T) string
		kind string
		want float64
	}{
		"one keyframe in 24 s, with sound (blind R5's recipe)": {sparseClip, "video", 24},
		"a keyframe every 2 s, with B-frames":                  {steadyClip, "video", 2},
		"a 5 s clip, one keyframe": {func(t *testing.T) string {
			return ffmpegFixture(t, "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=10:duration=5", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-f", "mp4")
		}, "video", 5},
		"a WebM, a keyframe every 2 s": {func(t *testing.T) string {
			return optionalFixture(t, "-f", "lavfi", "-i", "testsrc2=size=160x120:rate=10:duration=6", "-c:v", "libvpx-vp9", "-g", "20", "-keyint_min", "20", "-b:v", "100k", "-f", "webm")
		}, "video", 2},
		"a GIF: one keyframe, its first frame": {func(t *testing.T) string {
			return ffmpegFixture(t, "-f", "lavfi", "-i", "testsrc2=size=160x120:rate=5:duration=4", "-f", "gif")
		}, "animation", 4},
	} {
		t.Run(name, func(t *testing.T) {
			path := c.clip(t)
			probe, err := probeMedia(context.Background(), path, c.kind)
			require.NoError(t, err)

			gap, err := productionKeyframeGap(context.Background(), path, probe)

			require.NoError(t, err)
			assert.InDelta(t, c.want, gap, 0.15, "of a %.1f s video", probe.Duration)
		})
	}
}

// A scan of a file that is no video fails, as an error: the intake then
// takes the video's whole length.
func TestKeyframeGap_AFailedScanIsAnError(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	path := textFixture(t, "media", "this is not a video, only text")
	_, err := productionKeyframeGap(context.Background(), path, mp4Probe())
	require.Error(t, err)
	assert.True(t, errors.Is(err, errToolFailed) || errors.Is(err, errNoKeyframe), "%v", err)

	_, err = productionKeyframeGap(context.Background(), path, mediaProbe{Format: "avi"})
	assert.ErrorIs(t, err, errUnsupportedMedia, "a format no render would take: nothing runs")
}

// Real intake, real lookups (the brief's Docker test; it runs wherever
// ffmpeg is): blind R5's clip is watched, its record holds its whole
// length as its gap, its label says it has no lookups (R2-4), and a
// lookup into it is refused before the slot, which the test holds; an
// ordinary clip of the same length holds 2 s, its label says until when
// its lookups last, and a lookup 21 s in shows its frame.
func TestHandleMediaMessage_ARealVideosKeyframeGapBoundsItsLookups(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	for name, c := range map[string]struct {
		clip    func(t *testing.T) string
		gap     float64
		refused bool
	}{
		"one keyframe in 24 s (blind R5's recipe)": {sparseClip, 24, true},
		"a keyframe every 2 s":                     {steadyClip, 2, false},
	} {
		t.Run(name, func(t *testing.T) {
			freshLookupShares(t)
			keyframeScan(t, productionKeyframeGap)
			shortLookupDeadline(t, 15*time.Second)
			b, _, _, files := videoTurnBot(t)
			logged := captureInfoLocked(t)
			_ = captureErrors(t)
			clip, err := os.ReadFile(c.clip(t))
			require.NoError(t, err)
			files.put("v40", clip)
			k := chatKey(ownerChat)
			b.getOrCreateChatMemory(k)

			b.handleUpdate(context.Background(), nil, privateVideo(40, "what happens in it?", models.Video{Width: 320, Height: 240, Duration: 24}))
			waitAllIdle(t, b)

			videos := liveVideos(t, b, k)
			require.Len(t, videos, 1, "watched and kept")
			require.NotNil(t, videos[0].KeyframeGap)
			assert.InDelta(t, c.gap, *videos[0].KeyframeGap, 0.15)
			assert.NotContains(t, logged.String(), "could not be scanned")
			label := withLookups("Video v1 (0:24, 320×240, 12 frames every 2.0 s)", videos[0].ExpiresAt)
			if c.refused {
				label = "Video v1 (0:24, 320×240, 12 frames every 2.0 s; no lookups)"
			}
			assert.Equal(t, []string{label}, rowOf(t, b, k, 40).ImageLabels, "the label says what its lookups get")
			if c.refused {
				lookupSlots <- struct{}{} // the slot is taken
				t.Cleanup(func() { <-lookupSlots })
			}
			start := time.Now()
			text, jpeg, isErr := b.viewFrames(inTurnReadingAll(t.Context(), t, b), k, viewFramesInput{Video: "v1", Start: 21, End: 21, Count: 1}, b.newLookupBudget())
			if c.refused {
				assert.Equal(t, "video v1 cannot be looked at frame by frame; answer from its sheet", text)
				assert.True(t, isErr)
				assert.Less(t, time.Since(start), 5*time.Second, "refused at once: it never waited for the slot")
				return
			}
			assert.Equal(t, "frame at 0:21.0, lookups left: 5", text)
			assert.False(t, isErr)
			assert.NotEmpty(t, jpeg)
			requireJobsFree(t, b)
		})
	}
}
