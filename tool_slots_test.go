package main

// Video Task 6 r3, K (blind Task 6 r2 #1, scoped Task 6 r2 F1): toolSlots
// holds a slot for every job that can run at once on the host
// (toolConcurrency, within maxToolConcurrency), so a job's probe or render
// never waits on another job's render for a tool slot, inside its own
// run's timeout. Round 4, V (the user's decision of 2026-11-26): a host of
// 3 CPUs or fewer runs one video job at a time (videoJobsFor), so there a
// second chat's video waits its turn; a video sticker keeps its own job.
// The tests run the sticker's and the second video's tools for real
// (ffprobe and ffmpeg, through runToolCmd), with the slots sized as on a
// host of a few CPUs.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// toolSlotsFor sizes toolSlots for the test as on a host of cpus CPUs
// (toolConcurrency).
func toolSlotsFor(t *testing.T, cpus int) {
	t.Helper()
	prev := toolSlots
	toolSlots = make(chan struct{}, toolConcurrency(cpus))
	t.Cleanup(func() { toolSlots = prev })
}

// hostSizedFor sizes the process's video job slots and its tool slots for
// the test as the process sizes them at its start on a host of cpus CPUs
// (videoJobsFor, toolConcurrency).
func hostSizedFor(t *testing.T, cpus int) {
	t.Helper()
	prevJobs := videoJobSlots
	videoJobSlots = make(chan struct{}, videoJobsFor(cpus))
	t.Cleanup(func() { videoJobSlots = prevJobs })
	toolSlotsFor(t, cpus)
}

// longToolRun runs a real ffmpeg through runToolCmd that renders nothing
// and lasts until release is called or ctx ends (20 s at most): a long
// render, holding its tool slot meanwhile as renderSheet's one run does,
// its process made as every tool's is (toolProcess: on Linux its own
// process group, which its end kills; a bounded wait for its output once
// it is killed). It runs in the OS's temp directory, which outlives the
// test: on Windows a package manager's ffmpeg is a shim whose child the
// kill leaves to run out its 20 s, and a test's own directory could not be
// removed under it. It returns once the run ended.
func longToolRun(ctx context.Context, release <-chan struct{}) error {
	bin, err := lookupTool("ffmpeg")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-release:
			cancel()
		case <-ctx.Done():
		}
	}()
	_, err = runToolCmd(ctx, "ffmpeg", func(ctx context.Context) (*exec.Cmd, error) {
		// Read in real time, 20 s of silence take 20 s.
		return toolProcess(ctx, os.TempDir(), toolEnv(toolMemoryLimit), bin, "-hide_banner", "-nostdin", "-re", "-f", "lavfi", "-i", "anullsrc=r=8000:cl=mono",
			"-t", "20", "-f", "null", "-"), nil
	})
	return err
}

// K: the floor and the cap. Every host gets a slot for each job that can
// run at once there, the frame lookup's among them (R7-4), and never more
// than the task cap is sized for.
func TestToolConcurrency_HasASlotForEveryJob(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assert.Equal(t, 1, maxLookupJobs, "one lookup at a time, process-wide")
	assert.Equal(t, maxLookupJobs, cap(lookupSlots), "the lookups' pool")
	assert.Equal(t, maxToolConcurrency, jobRunsAtMost, "2 video jobs, 1 sticker job and 1 lookup at most: the task cap's 4")
	for cpus := 1; cpus <= 64; cpus++ {
		jobs := videoJobsFor(cpus) + maxStickerJobs + maxLookupJobs
		got := toolConcurrency(cpus)
		assert.GreaterOrEqual(t, got, jobs, "%d CPUs: a slot for every job", cpus)
		assert.LessOrEqual(t, got, maxToolConcurrency, "%d CPUs: within the task cap", cpus)
		assert.LessOrEqual(t, jobs, jobRunsAtMost, "%d CPUs: within the jobs' most on any host", cpus)
	}
}

// V: a host of 3 CPUs or fewer runs one video job at a time, a larger one
// two; the CPUs are the fewer of NumCPU and GOMAXPROCS, which follows a
// cgroup's CPU limit where NumCPU does not, so a container held to 2 CPUs
// of a larger host runs one. The process's video job slots are sized so.
func TestVideoJobsFor_FollowsTheHostsCPUs(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for cpus := 1; cpus <= 64; cpus++ {
		want := 2
		if cpus <= 3 {
			want = 1
		}
		assert.Equal(t, want, videoJobsFor(cpus), "%d CPUs", cpus)
		assert.LessOrEqual(t, videoJobsFor(cpus), maxVideoJobsCap, "%d CPUs", cpus)
	}
	assert.Equal(t, min(runtime.NumCPU(), runtime.GOMAXPROCS(0)), hostCPUs())
	assert.Equal(t, videoJobsFor(hostCPUs()), maxVideoJobs)
	assert.Equal(t, maxVideoJobs, cap(videoJobSlots), "the process's slots are the host's count")
	assert.Equal(t, maxStickerJobs, cap(stickerJobSlots), "a video sticker keeps its own slot")

	if runtime.NumCPU() <= 2 {
		t.Skip("GOMAXPROCS below NumCPU needs more than 2 CPUs here")
	}
	prev := runtime.GOMAXPROCS(2) // as Go sets it under a cgroup limit of 2 CPUs
	got := hostCPUs()
	runtime.GOMAXPROCS(prev)
	assert.Equal(t, 2, got, "GOMAXPROCS below NumCPU: GOMAXPROCS's")
	assert.Equal(t, 1, videoJobsFor(got), "so one video job")
	assert.Equal(t, 3, toolConcurrency(got), "and a tool slot for it, one for the sticker and one for a lookup")
}

// Scoped Task 6 r2 SP1, inverted: on hosts of 1, 2 and 4 CPUs, other
// conversations' long renders hold a tool slot each (as many as the host's
// video jobs can, videoJobsFor: one on 1 and 2 CPUs, two on 4; each up to
// sheetTimeout); a video sticker's real probe and render still get one of
// their own at once: it is watched and answered, long before its probe's
// timeout, and the renders keep their slots.
func TestToolSlots_AStickerIsWatchedWhileRendersHoldTheVideosToolSlots(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	data, err := os.ReadFile(ffmpegFixture(t, alphaWebmArgs(512, 3)...))
	require.NoError(t, err)
	for _, cpus := range []int{1, 2, 4} {
		t.Run(fmt.Sprintf("%d CPUs", cpus), func(t *testing.T) {
			hostSizedFor(t, cpus)
			renders := cap(videoJobSlots)
			for range renders {
				toolSlots <- struct{}{} // another conversation's render
			}
			t.Cleanup(func() {
				for len(toolSlots) > 0 {
					<-toolSlots
				}
			})

			b, stub, _, files := stickerBot(t)
			files.put("s90", data)
			start := time.Now()
			b.handleUpdate(context.Background(), nil, stickerUpdate(90, len(data)))
			waitAllIdle(t, b)
			took := time.Since(start)

			row := rowOf(t, b, shopChat, 90)
			assert.Equal(t, []string{"Video sticker (0:03, 6 frames; no lookups)"}, row.ImageLabels, "watched")
			assert.Nil(t, row.MediaNotes)
			assert.Less(t, took, probeTimeout, "its runs never waited for the renders")
			assert.Len(t, stub.requestBetas(), 1, "answered")
			assert.Len(t, toolSlots, renders, "the renders still hold their slots")
			requireJobsFree(t, b)
		})
	}
}

// Blind Task 6 r2's TestT6R2_AStickerWaitsOnTheVideosToolSlots, inverted:
// on hosts of 1, 2 and 4 CPUs, two videos in two conversations hold the
// host's video job slots, each render holding a tool slot as its one
// ffmpeg run does: both render on 4 CPUs; on 1 and 2, which run one video
// job at a time (videoJobsFor), the second waits its turn. A video sticker
// in a third conversation, probed and rendered for real, is watched and
// answered meanwhile, long before its probe's timeout; then both videos
// are.
func TestToolSlots_AStickerIsWatchedWhileTwoVideosRender(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	data, err := os.ReadFile(ffmpegFixture(t, alphaWebmArgs(512, 3)...))
	require.NoError(t, err)
	for _, cpus := range []int{1, 2, 4} {
		t.Run(fmt.Sprintf("%d CPUs", cpus), func(t *testing.T) {
			hostSizedFor(t, cpus)
			b, stub, _, files := stickerBot(t)
			realProbe, realSheet := videoProbe, videoSheet
			tools := standInVideoTools(t)
			standProbe, standSheet := videoProbe, videoSheet
			videoProbe = func(ctx context.Context, path, kind string) (mediaProbe, error) {
				if kind == "sticker" {
					return realProbe(ctx, path, kind)
				}
				return standProbe(ctx, path, kind)
			}
			videoSheet = func(ctx context.Context, path string, p mediaProbe, spec sheetSpec) ([]byte, []float64, error) {
				if spec.MaxEdge == stickerSheetEdge {
					return realSheet(ctx, path, p, spec)
				}
				return standSheet(ctx, path, p, spec)
			}
			first, entered1, release1 := blockOnce(t)
			second, entered2, release2 := blockOnce(t)
			var renders atomic.Int32
			tools.inRender = func() {
				toolSlots <- struct{}{} // the render's one ffmpeg run holds a tool slot
				defer func() { <-toolSlots }()
				switch renders.Add(1) {
				case 1:
					first()
				case 2:
					second()
				}
			}
			files.put("v70", standInClip)
			files.put("v71", standInClip)
			var videos sync.WaitGroup
			videos.Add(2)
			go func() {
				defer videos.Done()
				b.handleUpdate(context.Background(), nil, privateVideo(70, "A", models.Video{Duration: 5}))
			}()
			await(t, entered1, "conversation A's render")
			go func() {
				defer videos.Done()
				b.handleUpdate(context.Background(), nil, shopVideo(71, "B", models.Video{Duration: 5}))
			}()
			held := cap(videoJobSlots)
			if held > 1 {
				await(t, entered2, "conversation B's render")
			} else {
				time.Sleep(200 * time.Millisecond)
				assert.Zero(t, files.gotten("v71"), "B waits its turn: one video job at a time")
			}
			require.Len(t, toolSlots, held, "the renders hold a tool slot each")

			other := &models.User{ID: 5555, Username: "other", FirstName: "Other"}
			files.put("s72", data)
			start := time.Now()
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 72,
					Chat: models.Chat{ID: other.ID, Type: models.ChatTypePrivate}, From: other, BusinessConnectionID: "bc1",
					Sticker: &models.Sticker{FileID: "s72", IsVideo: true, Emoji: "🙂", FileSize: len(data)}}})
			}()
			t6r3Await(t, done, "the sticker's update, while the renders hold their tool slots")
			took := time.Since(start)

			row := rowOf(t, b, convKey{businessConnectionID: "bc1", chatID: other.ID}, 72)
			assert.Equal(t, []string{"Video sticker (0:03, 6 frames; no lookups)"}, row.ImageLabels, "watched")
			assert.Nil(t, row.MediaNotes)
			assert.Less(t, took, probeTimeout, "its runs never waited for the renders")
			assert.Len(t, stub.requestBetas(), 1, "answered")
			assert.Len(t, toolSlots, held, "the renders still hold their slots")
			release2()
			release1()
			awaitGroup(t, &videos, "the videos' updates")
			waitAllIdle(t, b)
			assert.Len(t, stub.requestBetas(), 3, "the sticker and both videos answered")
			assert.Len(t, rowOf(t, b, shopChat, 71).ImageLabels, 1, "B watched, in its turn")
			requireJobsFree(t, b)
		})
	}
}

// longFirstRender has the test's first render be a real ffmpeg run
// through runToolCmd that renders nothing and lasts until letGo is called
// (longToolRun, 20 s at most), holding its tool slot meanwhile as
// renderSheet's one run does, and then fail; every later render is the
// real one. entered tells the first render began.
func longFirstRender(t *testing.T) (entered <-chan struct{}, letGo func()) {
	t.Helper()
	realSheet := videoSheet
	release := make(chan struct{})
	var releaseOnce sync.Once
	letGo = func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(letGo)
	in := make(chan struct{})
	var renders atomic.Int32
	t.Cleanup(func() { videoSheet = realSheet })
	videoSheet = func(ctx context.Context, path string, p mediaProbe, spec sheetSpec) ([]byte, []float64, error) {
		if renders.Add(1) == 1 {
			close(in)
			err := longToolRun(ctx, release) // A's render, which takes as long as it takes
			t.Logf("A's render ended: %v", err)
			return nil, nil, fmt.Errorf("%w: A's render was let go", errToolFailed)
		}
		return realSheet(ctx, path, p, spec)
	}
	return in, letGo
}

// K, V: conversation A's video renders, its one ffmpeg run (real, through
// runToolCmd) holding a tool slot for as long as it takes, and
// conversation B's video comes meanwhile. On 4 CPUs (two video jobs) B is
// probed and rendered for real at once, beside it, and watched, long
// before its probe's timeout, A's render still running. On the homelab's 2
// CPUs (one video job: videoJobsFor) B waits its turn, nothing of it
// fetched, and is watched once A's render ended.
func TestToolSlots_ASecondVideosProbeRunsDuringTheFirstsRender(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	clip := videoClip(t, 5)
	for _, cpus := range []int{4, 2} {
		t.Run(fmt.Sprintf("%d CPUs", cpus), func(t *testing.T) {
			hostSizedFor(t, cpus)
			b, stub, _, files := videoTurnBot(t)
			_ = captureInfo(t)
			_ = captureErrors(t)
			entered, letGo := longFirstRender(t)
			files.put("v70", clip)
			files.put("v71", clip)
			first := make(chan struct{})
			go func() {
				defer close(first)
				b.handleUpdate(context.Background(), nil, privateVideo(70, "A", models.Video{Duration: 5}))
			}()
			await(t, entered, "conversation A's render")
			require.Eventually(t, func() bool { return len(toolSlots) == 1 }, 10*time.Second, time.Millisecond, "A's render holds a tool slot")

			second := make(chan struct{})
			start := time.Now()
			go func() {
				defer close(second)
				b.handleUpdate(context.Background(), nil, shopVideo(71, "B", models.Video{Duration: 5}))
			}()
			if cap(videoJobSlots) > 1 {
				await(t, second, "B's update, beside A's render")
				assert.Less(t, time.Since(start), probeTimeout, "its probe and render never waited for A's render")
				assert.Len(t, toolSlots, 1, "A's render still runs")
				letGo()
			} else {
				time.Sleep(500 * time.Millisecond)
				assert.Zero(t, files.gotten("v71"), "B waits its turn: one video job at a time")
				assert.Len(t, toolSlots, 1, "A's render alone runs")
				letGo()
				await(t, second, "B's update, in its turn")
			}
			row := rowOf(t, b, shopChat, 71)
			assert.Equal(t, []string{withLookups("Video v1 (0:05, 320×240, 12 frames every 0.4 s)", liveVideos(t, b, shopChat)[0].ExpiresAt)},
				row.ImageLabels, "B is watched (its own conversation's v1)")
			assert.Nil(t, row.MediaNotes, "its probe did not fail")
			await(t, first, "A's update")
			waitAllIdle(t, b)
			assert.Len(t, stub.requestBetas(), 2)
			requireJobsFree(t, b)
		})
	}
}

// V, as on the homelab's 2 CPUs (one video job and the sticker's): while
// conversation A's video renders, its one ffmpeg run (real, through
// runToolCmd) holding a tool slot, a video sticker in another
// conversation is probed and rendered for real at once, beside it, and
// watched, long before its probe's timeout; A's render still runs.
func TestToolSlots_OnTwoCPUsAStickerIsWatchedBesideAVideosRender(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	hostSizedFor(t, 2)
	require.Equal(t, 1, cap(videoJobSlots), "2 CPUs: one video job")
	require.Equal(t, 3, cap(toolSlots), "and a tool slot for it, one for the sticker and one for a lookup")
	data, err := os.ReadFile(ffmpegFixture(t, alphaWebmArgs(512, 3)...))
	require.NoError(t, err)
	b, stub, _, files := stickerBot(t)
	entered, letGo := longFirstRender(t)
	files.put("v70", videoClip(t, 5))
	first := make(chan struct{})
	go func() {
		defer close(first)
		b.handleUpdate(context.Background(), nil, privateVideo(70, "A", models.Video{Duration: 5}))
	}()
	await(t, entered, "conversation A's render")
	require.Eventually(t, func() bool { return len(toolSlots) == 1 }, 10*time.Second, time.Millisecond, "A's render holds a tool slot")

	files.put("s72", data)
	start := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, stickerUpdate(72, len(data)))
	}()
	t6r3Await(t, done, "the sticker's update, beside A's render")
	took := time.Since(start)
	row := rowOf(t, b, shopChat, 72)
	assert.Equal(t, []string{"Video sticker (0:03, 6 frames; no lookups)"}, row.ImageLabels, "watched")
	assert.Nil(t, row.MediaNotes)
	assert.Less(t, took, probeTimeout, "its runs never waited for A's render")
	assert.Len(t, toolSlots, 1, "A's render still runs")
	assert.Len(t, stub.requestBetas(), 1, "the sticker answered")

	letGo()
	await(t, first, "A's update")
	waitAllIdle(t, b)
	assert.Len(t, stub.requestBetas(), 2)
	requireJobsFree(t, b)
}

// t6r3Await is await with patience for a sticker's probe, which, where it
// waits for a tool slot, waits out its probeTimeout.
func t6r3Await(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * probeTimeout):
		t.Fatalf("timed out waiting for %s", what)
	}
}
