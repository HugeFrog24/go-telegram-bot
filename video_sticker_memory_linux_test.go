//go:build linux

package main

// Video Task 6 r4, C, on Linux, where every run has its RLIMIT_AS: a video
// sticker's probe and render run under the sticker's cap
// (stickerToolMemoryLimit, 512 MiB since batch C3's HC2-18b) with one
// malloc arena (stickerArenas), every other kind's under the video's with
// PATH alone; a run over it is "could not be processed", its slots free;
// real stickers are watched under it.

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// standInSleepLimits is the /proc limits of the stand-in tool this test
// started (standInSleepFile).
func standInSleepLimits(t *testing.T) string {
	t.Helper()
	return standInSleepFile(t, "limits")
}

// standInSleepFile waits for the stand-in tool this test started (a
// child of the test process whose script exec'd "sleep 37") and returns
// its /proc file name (limits, stat), read from outside: the sandbox gives
// the tool no /proc.
func standInSleepFile(t *testing.T, name string) string {
	t.Helper()
	var limits string
	require.Eventually(t, func() bool {
		ents, err := os.ReadDir("/proc")
		if err != nil {
			return false
		}
		for _, e := range ents {
			if _, err := strconv.Atoi(e.Name()); err != nil {
				continue
			}
			dir := filepath.Join("/proc", e.Name())
			cmdline, err := os.ReadFile(filepath.Join(dir, "cmdline")) // #nosec G304 -- a procfs path
			if err != nil {
				continue
			}
			args := strings.Split(strings.TrimRight(string(cmdline), "\x00"), "\x00")
			if len(args) != 2 || filepath.Base(args[0]) != "sleep" || args[1] != "37" {
				continue
			}
			stat, err := os.ReadFile(filepath.Join(dir, "stat")) // #nosec G304 -- a procfs path
			if err != nil {
				continue
			}
			_, rest, _ := strings.Cut(string(stat), ") ")
			if fields := strings.Fields(rest); len(fields) < 2 || fields[1] != strconv.Itoa(os.Getpid()) {
				continue
			}
			if l, err := os.ReadFile(filepath.Join(dir, name)); err == nil { // #nosec G304 -- a procfs path
				limits = string(l)
				return true
			}
		}
		return false
	}, 10*time.Second, 5*time.Millisecond, "the stand-in tool runs")
	return limits
}

// C: the cap is the run's spec's: a video sticker's probe and render run
// under stickerToolMemoryLimit, a video's and a video file's under
// toolMemoryLimit. Stand-in tools named ffprobe and ffmpeg (shell scripts
// that exec sleep) run through the real sandbox helper, so the limits are
// the ones a real run gets; the test reads each run's from outside and
// then ends it. A sticker's render has the sticker's cap with or without
// alpha: by its kind, never its alpha (Task 6 r5, F3: scoped Task 6 r4 F3).
func TestStickerRuns_HaveAnAddressSpaceCapOfTheirOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	fakeTool(t, "ffprobe", "exec sleep 37")
	fakeTool(t, "ffmpeg", "exec sleep 37")
	ebml := append([]byte{0x1A, 0x45, 0xDF, 0xA3}, make([]byte, 28)...) // Matroska's first bytes, as probeDemuxer reads them
	for _, tc := range []struct {
		name, kind string
		alpha      bool
		want       uint64
	}{
		{"sticker", "sticker", true, stickerToolMemoryLimit},
		{"sticker without alpha", "sticker", false, stickerToolMemoryLimit},
		{"video", "video", false, toolMemoryLimit},
		{"document", "document", false, toolMemoryLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "media")
			require.NoError(t, os.WriteFile(path, ebml, 0o600))
			want := strconv.FormatUint(tc.want, 10)
			run := func(what string, f func(ctx context.Context) error) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- f(ctx) }()
				limits := standInSleepLimits(t)
				cancel()
				assert.ErrorIs(t, await(t, done, what+"'s end"), context.Canceled, "%s ends with its context", what)
				assert.Equal(t, []string{want, want, "bytes"}, limitFields(t, limits, "Max address space"), "%s of a %s", what, tc.name)
			}
			run("the probe", func(ctx context.Context) error {
				_, err := probeMedia(ctx, path, tc.kind)
				return err
			})
			sticker := tc.kind == "sticker"
			p := mediaProbe{Format: "matroska,webm", Codec: "vp9", Duration: 3, Width: 512, Height: 512, HasAlpha: tc.alpha, Sticker: sticker}
			run("the render", func(ctx context.Context) error {
				_, _, err := renderSheet(ctx, path, p, sheetSpec{Start: 0, End: 3, Frames: stickerSheetFrames, MaxEdge: stickerSheetEdge})
				return err
			})
		})
	}
}

// HC2-18b: through the real sandbox helper, a video sticker's probe and
// render have MALLOC_ARENA_MAX=1 in their environment; a video's and a
// video file's have it unset. The stand-in tools say only that variable's
// value: the probe on its stderr (it then fails), the render as its sheet.
func TestStickerRuns_HaveOneMallocArena(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	fakeTool(t, "ffprobe", `echo "arena=${MALLOC_ARENA_MAX-unset}" >&2; exit 1`)
	fakeTool(t, "ffmpeg", `echo "arena=${MALLOC_ARENA_MAX-unset}"`)
	ebml := append([]byte{0x1A, 0x45, 0xDF, 0xA3}, make([]byte, 28)...) // Matroska's first bytes, as probeDemuxer reads them
	for _, tc := range []struct{ kind, want string }{
		{"sticker", "arena=1"},
		{"video", "arena=unset"},
		{"document", "arena=unset"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "media")
			require.NoError(t, os.WriteFile(path, ebml, 0o600))
			_, err := probeMedia(context.Background(), path, tc.kind)
			require.ErrorIs(t, err, errToolFailed)
			assert.Equal(t, tc.want, strings.TrimSpace(toolStderr(err)), "the probe's")
			p := mediaProbe{Format: "matroska,webm", Codec: "vp9", Duration: 3, Width: 512, Height: 512, Sticker: tc.kind == "sticker"}
			out, _, err := renderSheet(context.Background(), path, p, sheetSpec{Start: 0, End: 3, Frames: stickerSheetFrames, MaxEdge: stickerSheetEdge})
			require.NoError(t, err, "%q", toolStderr(err))
			assert.Equal(t, tc.want, strings.TrimSpace(string(out)), "the render's")
		})
	}
}

// standInStickerProbe is what a stand-in ffprobe prints for a sticker: a
// 512 px VP9 stream with alpha, 3 s long, in WebM.
const standInStickerProbe = `{"streams":[{"codec_type":"video","codec_name":"vp9","width":512,"height":512,"duration":"3.000000",` +
	`"disposition":{"attached_pic":0},"tags":{"alpha_mode":"1"}}],"format":{"format_name":"matroska,webm","duration":"3.000000"}}`

// C: a run over the sticker's cap fails, and the sticker "could not be
// processed". Stand-in tools run through the real sandbox helper, so each
// run gets the spec a real one gets: an ffprobe that reports a 512 px
// alpha sticker, and an ffmpeg that is dd asking for one buffer of the
// sticker's cap and 128 MiB more, then writing the input out as its sheet:
// over the sticker's cap, well within a video's. The sticker is noted,
// answered from its note, and its slots are free; the same render under a
// video's cap succeeds, so it is the cap that stops it. (A crafted file's
// own failure depends on libvpx and the libc: round 4's measures,
// probes/task6-r4/evidence.md.)
func TestVideoSticker_ARunOverItsCapIsNotWatched(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	require.True(t, toolMemoryCapped)
	fakeTool(t, "ffprobe", "printf '%s' '"+standInStickerProbe+"'")
	fakeTool(t, "ffmpeg", `in=""
prev=""
for a in "$@"; do
	[ "$prev" = "-i" ] && in="${a#file:}"
	prev="$a"
done
exec dd if="$in" bs=`+strconv.FormatUint(stickerToolMemoryLimit>>20+128, 10)+`M count=1`)
	data := append([]byte{0x1A, 0x45, 0xDF, 0xA3}, make([]byte, 60)...) // Matroska's first bytes, as probeDemuxer reads them

	path := filepath.Join(t.TempDir(), "media")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	p, err := probeMedia(context.Background(), path, "sticker")
	require.NoError(t, err, "%q", toolStderr(err))
	require.True(t, p.Sticker)
	spec := sheetSpec{Start: 0, End: p.Duration, Frames: stickerSheetFrames, MaxEdge: stickerSheetEdge}
	asVideo := p
	asVideo.Sticker = false
	out, _, err := renderSheet(context.Background(), path, asVideo, spec)
	require.NoError(t, err, "under a video's cap it renders: %q", toolStderr(err))
	assert.Equal(t, data, out)
	_, _, err = renderSheet(context.Background(), path, p, spec)
	require.ErrorIs(t, err, errToolFailed, "under the sticker's it fails")
	assert.Contains(t, toolStderr(err), "memory", "dd could not have its buffer")

	b, stub, _, files := stickerBot(t)
	files.put("s60", data)
	b.handleUpdate(context.Background(), nil, stickerUpdate(60, len(data)))
	waitAllIdle(t, b)
	row := rowOf(t, b, shopChat, 60)
	assert.Equal(t, []MediaNote{{TelegramMessageID: 60, Note: videoNote("sticker", 3, int64(len(data)), videoFailed)}}, row.MediaNotes,
		"a note on its message")
	assert.True(t, noteCounts(row, 60))
	assert.Nil(t, row.ImageFileIDs)
	assert.Len(t, stub.requestBetas(), 1, "answered from its note")
	assert.Zero(t, len(toolSlots), "its tool slot is free")
	assert.Zero(t, len(stickerJobSlots), "its sticker slot is free")
	requireJobsFree(t, b)
}

// C: real stickers are watched under the sticker's cap: Telegram's own
// shape (512 px, 3 s, 30 fps) and the costliest the bot's bounds let
// through by its frames, 10 s of noise at 512 px within 512 KB.
func TestVideoSticker_RealStickersAreWatchedUnderTheirCap(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	require.True(t, toolMemoryCapped)
	telegram, err := os.ReadFile(ffmpegFixture(t, alphaWebmArgs(512, 3)...))
	require.NoError(t, err)
	noise, err := os.ReadFile(ffmpegFixture(t, "-f", "lavfi", "-i", "testsrc2=size=512x512:rate=30:duration=10,format=rgba,colorchannelmixer=aa=0.5",
		"-c:v", "libvpx-vp9", "-pix_fmt", "yuva420p", "-deadline", "realtime", "-cpu-used", "8", "-b:v", "340k", "-f", "webm"))
	require.NoError(t, err)
	require.LessOrEqual(t, len(noise), maxStickerDownloadBytes, "within the bot's bounds")
	b, stub, _, files := stickerBot(t)
	for _, s := range []struct {
		id    int
		data  []byte
		label string
	}{{62, telegram, "Video sticker (0:03, 6 frames; no lookups)"}, {63, noise, "Video sticker (0:10, 6 frames; no lookups)"}} {
		files.put("s"+strconv.Itoa(s.id), s.data)
		b.handleUpdate(context.Background(), nil, stickerUpdate(s.id, len(s.data)))
		waitAllIdle(t, b)
		row := rowOf(t, b, shopChat, s.id)
		assert.Equal(t, []string{s.label}, row.ImageLabels, "watched under the sticker's cap")
		assert.Nil(t, row.MediaNotes)
	}
	assert.Len(t, stub.requestBetas(), 2)
	requireJobsFree(t, b)
}
