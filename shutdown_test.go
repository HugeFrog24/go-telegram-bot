package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Scoped H-B1 r2 F8 inverted: at shutdown a bot's status lines and its
// background jobs share one deadline: a status line still open and a job
// still in its step hold the exit no longer than the deadline, in all (not
// the one's grace and then the other's).
func TestShutdown_TheWaitsShareOneDeadline(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureErrors(t)
	_ = captureInfo(t)
	b.statusLines.add() // a status line that is never removed
	t.Cleanup(b.statusLines.done)
	b.maintaining.Add(1) // a job that never ends its step
	t.Cleanup(b.maintaining.Done)
	const grace = 300 * time.Millisecond

	start := time.Now()
	stopped := b.stop(start.Add(grace))
	took := time.Since(start)

	assert.False(t, stopped)
	assert.GreaterOrEqual(t, took, grace-20*time.Millisecond, "it waits until the deadline")
	assert.Less(t, took, grace+grace/2, "and no longer: the waits share it")
	assert.LessOrEqual(t, shutdownGrace, 5*time.Second, "within Docker's default stop timeout")
}

// With nothing open, the stop returns at once.
func TestShutdown_NothingOpenStopsAtOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	start := time.Now()
	assert.True(t, b.stop(start.Add(5*time.Second)))
	assert.Less(t, time.Since(start), time.Second)
}

// A status line removed before the deadline is waited for: the stop
// returns once it is.
func TestShutdown_AStatusLineIsWaitedFor(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	b.statusLines.add()
	go func() {
		time.Sleep(150 * time.Millisecond)
		b.statusLines.done()
	}()
	start := time.Now()
	assert.True(t, b.stop(start.Add(5*time.Second)))
	assert.GreaterOrEqual(t, time.Since(start), 140*time.Millisecond, "it waited for the line")
	assert.Less(t, time.Since(start), 2*time.Second)
}

// Scoped Task 5 r2 F1 (its probe SR1, adopted): a shutdown waits, within
// its deadline, until every video job's work with its download is done.
// A job held in its render, its update's context cancelled as SIGTERM
// does, then the bot's stop as main calls it: when stop returns, the
// download is gone and the slot free, with the removal as it is and with
// one 100 ms slower (a slow disk, or the job's lock held by a download's
// write), however the goroutines are scheduled.
func TestShutdown_WaitsForEveryVideoJobsDownloadToGo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, slow := range []time.Duration{0, 100 * time.Millisecond} {
		t.Run(fmt.Sprintf("removal plus %v", slow), func(t *testing.T) {
			runs := 10
			if slow > 0 {
				runs = 3
			}
			for i := range runs {
				t.Run(fmt.Sprint(i), func(t *testing.T) { stopDuringARender(t, slow) })
			}
		})
	}
}

// stopDuringARender is one run of TestShutdown_WaitsForEveryVideoJobsDownloadToGo.
func stopDuringARender(t *testing.T, slow time.Duration) {
	b, _, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	_ = captureErrorsLocked(t)
	tools := standInVideoTools(t)
	files.put("v61", standInClip)
	hook, entered, release := blockOnce(t)
	tools.inRender = hook
	if slow > 0 {
		prev := removeVideoJobDir
		t.Cleanup(func() { removeVideoJobDir = prev })
		removeVideoJobDir = func(parent *os.Root, name string) error {
			time.Sleep(slow)
			return prev(parent, name)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(ctx, nil, privateVideo(61, "", models.Video{Duration: 5}))
	}()
	await(t, entered, "the render")
	require.Len(t, videoTempFiles(), 1, "the download, in the render")

	cancel() // SIGTERM: signal.NotifyContext ends every update's context
	b.stop(time.Now().Add(shutdownGrace))

	assert.Empty(t, videoTempFiles(), "the download is gone when stop returns")
	assert.Empty(t, videoJobDirs(), "and its directory")
	assert.Zero(t, len(videoJobSlots), "the slot is free")
	release()
	await(t, done, "the update's end")
	waitAllIdle(t, b)
	requireJobsFree(t, b)
}

// A video job still at work with its download at the shutdown's deadline
// (its removal held) holds the exit no longer than the deadline, and is
// logged by count alone; its download is left to the stale-job sweep.
func TestShutdown_AVideoJobAtWorkPastTheDeadlineIsLoggedByCount(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	useVideoTempRoot(t)
	logged := captureErrorsLocked(t)
	_ = captureInfo(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	job, err := b.takeVideoJob(ctx, chatKey(ownerChat), 5, videoPerson{id: owner.ID})
	require.NoError(t, err)
	require.NoError(t, job.makeDir())
	path, err := job.writeDownload(bytes.Repeat([]byte("v"), 1<<10))
	require.NoError(t, err)
	removing, held := make(chan struct{}), make(chan struct{})
	prev := removeVideoJobDir
	t.Cleanup(func() { removeVideoJobDir = prev })
	removeVideoJobDir = func(parent *os.Root, name string) error {
		close(removing)
		<-held
		return prev(parent, name)
	}
	const grace = 300 * time.Millisecond

	cancel() // SIGTERM
	start := time.Now()
	b.stop(start.Add(grace))
	took := time.Since(start)

	await(t, removing, "the job's removal")
	assert.GreaterOrEqual(t, took, grace-20*time.Millisecond, "it waits until the deadline")
	assert.Less(t, took, grace+grace/2, "and no longer")
	assert.Contains(t, logged.String(), "[test_bot] shutdown: 1 video job(s) had not removed their downloads by the deadline")
	_, statErr := os.Stat(path)
	assert.NoError(t, statErr, "the download is still there at the deadline")
	close(held)
	require.Eventually(t, func() bool { return len(videoJobSlots) == 0 }, 10*time.Second, time.Millisecond, "the slot frees once the removal ends")
	assert.Empty(t, videoTempFiles())
	job.end()
	requireJobsFree(t, b)
}

// Scoped Task 8a F2 (its probe SC3, adopted): a shutdown with no video job
// left at work logs no video job line: the count's line is for the jobs
// still at work at the deadline alone, never a clean shutdown's "0".
func TestShutdown_ACleanShutdownLogsNoVideoJobLine(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	useVideoTempRoot(t)
	logged := captureErrorsLocked(t)
	_ = captureInfo(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	job, err := b.takeVideoJob(ctx, chatKey(ownerChat), 1, videoPerson{id: owner.ID})
	require.NoError(t, err)
	require.NoError(t, job.makeDir())
	job.end()
	cancel() // SIGTERM
	b.stop(time.Now().Add(shutdownGrace))
	assert.NotContains(t, logged.String(), "video job(s)")
	requireJobsFree(t, b)
}

// No video job begins once its update's context ended, though a slot and
// its conversation are free: takeVideoJob's select may take the slot then
// (both are ready), and lets it go at once, so none starts while a
// shutdown waits for the bot's jobs at work, or after it stopped waiting.
func TestVideoJob_NoJobBeginsOnceItsUpdateEnded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	useVideoTempRoot(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	took := 0
	for range 200 {
		job, err := b.takeVideoJob(ctx, chatKey(ownerChat), 5, videoPerson{id: owner.ID})
		if err == nil {
			took++
			job.end()
			continue
		}
		assert.ErrorIs(t, err, context.Canceled)
	}
	assert.Zero(t, took, "of 200 takes with their update ended, none began")
	assert.Zero(t, b.videoJobsAtWork.open(), "none is counted at work")
	requireJobsFree(t, b)
}
