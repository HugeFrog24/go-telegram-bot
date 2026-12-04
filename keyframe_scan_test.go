package main

// H-C2 batch B2b round 2, R2-5 (scoped hc2b2b finding 3): two properties
// of a video's keyframe scan that no test held. The scan's own timeout is
// its only wall-clock bound, since a video job's context has none; and the
// scan counts its times from the probe's start time, so a video whose
// file's clock starts late has the gaps of its own frames.

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// shortKeyframeTimeout sets keyframeTimeout to d for the test.
func shortKeyframeTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	prev := keyframeTimeout
	keyframeTimeout = d
	t.Cleanup(func() { keyframeTimeout = prev })
}

// The scan's own timeout ends it, under a context that has no deadline of
// its own, as a video job's has none: the real ffprobe scans an ordinary
// clip within its 10 s, and with a timeout that has passed before the run
// starts the same scan fails with the deadline's error. A scan with no
// timeout of its own would succeed there too.
func TestKeyframeGap_ItsOwnTimeoutEndsTheScan(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	path := steadyClip(t)
	probe, err := probeMedia(context.Background(), path, "video")
	require.NoError(t, err)
	gap, err := productionKeyframeGap(context.Background(), path, probe)
	require.NoError(t, err, "within its 10 s")
	assert.InDelta(t, 2, gap, 0.15)

	shortKeyframeTimeout(t, time.Nanosecond)
	_, err = productionKeyframeGap(context.Background(), path, probe)

	assert.ErrorIs(t, err, context.DeadlineExceeded, "the scan's own timeout: its context has none")
}

// The scoped reviewer's probe (probes/hc2-B2b-scoped:
// TestScopedB2b_AVideoWhoseClockStartsLate), adopted. A clip of 24 s whose
// timestamps start at 30 s on its file's clock (-output_ts_offset), in
// Matroska and in MP4: the probe finds that start, and the scan counts
// from it, so a keyframe a second leaves a gap of 1 s and one keyframe the
// whole 24 s. Counted from 0, each would have a gap of 30 s, the stretch
// before its first keyframe, and the first would lose its lookups.
func TestKeyframeGap_OfAVideoWhoseClockStartsLate(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	clip := []string{"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=10:duration=24", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p"}
	steady := []string{"-g", "10", "-keyint_min", "10", "-sc_threshold", "0"}
	sparse := []string{"-x264-params", "keyint=100000:scenecut=0"}
	for _, c := range []struct {
		name  string
		keys  []string
		muxer string
		want  float64
	}{
		{"matroska, a keyframe a second", steady, "matroska", 1},
		{"matroska, one keyframe", sparse, "matroska", 24},
		{"mp4, a keyframe a second", steady, "mp4", 1},
		{"mp4, one keyframe", sparse, "mp4", 24},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := ffmpegFixture(t, slices.Concat(clip, c.keys, []string{"-output_ts_offset", "30", "-f", c.muxer})...)
			probe, err := probeMedia(context.Background(), path, "video")
			require.NoError(t, err)
			require.InDelta(t, 30, probe.StartTime, 0.11, "the file's clock starts late")
			require.InDelta(t, 24, probe.Duration, 0.11)

			gap, err := productionKeyframeGap(context.Background(), path, probe)

			require.NoError(t, err)
			assert.InDelta(t, c.want, gap, 0.11, "counted from the probe's start")
		})
	}
}
