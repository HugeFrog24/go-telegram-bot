//go:build linux

package main

// H-C2 batch B2b round 2, R2-5 (scoped hc2b2b finding 3), on Linux, with a
// stand-in ffprobe run through the real sandbox helper: a keyframe scan
// that outlives its timeout is ended by it, and the video's whole length
// is recorded as its keyframe gap.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A video comes in through the bot's own intake. Its probe and its render
// are stand-ins that run no tool; its keyframe scan is production's, and
// the ffprobe it runs is a stand-in that would run 37 s. The job's context
// has no deadline, so the scan's own timeout, shortened here to 3 s (time
// enough for the helper to start the stand-in under -race), is
// all that bounds it: the scan ends then, with the deadline's error, its
// tool killed; the record holds the video's whole length as its gap, which
// is logged; and the video is watched all the same. With no timeout of its
// own the scan would wait the stand-in out.
func TestHandleMediaMessage_AScanThatOutlivesItsTimeoutIsEnded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const timeout = 3 * time.Second
	b, _, _, files := videoTurnBot(t)
	logged := captureInfoLocked(t)
	standInVideoTools(t)
	fakeTool(t, "ffprobe", "exec sleep 37")
	keyframeScan(t, productionKeyframeGap)
	shortKeyframeTimeout(t, timeout)
	files.put("v40", standInClip)
	k := chatKey(ownerChat)
	began := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, privateVideo(40, "what happens in it?", models.Video{Duration: 5}))
	}()

	pid, _, ok := strings.Cut(standInSleepFile(t, "stat"), " ") // the scan's tool runs
	require.True(t, ok)
	await(t, done, "the update's handling")
	waitAllIdle(t, b)
	took := time.Since(began)

	assert.GreaterOrEqual(t, took, timeout, "the scan ran until its timeout")
	assert.Less(t, took, 15*time.Second, "and no longer: the stand-in would run 37 s")
	videos := liveVideos(t, b, k)
	require.Len(t, videos, 1, "watched and kept")
	require.NotNil(t, videos[0].KeyframeGap)
	assert.Equal(t, 5.0, *videos[0].KeyframeGap, "the video's whole length")
	assert.Len(t, rowOf(t, b, k, 40).ImageLabels, 1, "watched all the same")
	assert.Contains(t, logged.String(), "its keyframes could not be scanned (ffprobe: context deadline exceeded): its whole length, 5.0 s, counts as its keyframe gap")
	require.Eventually(t, func() bool { return processGone(pid) }, 5*time.Second, 10*time.Millisecond, "the stand-in was killed, not left to run")
	requireJobsFree(t, b)
}
