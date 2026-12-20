package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gateStubBound bounds how long a stand-in gate run waits for its
// context's end: one that is never stopped returns after it, so a gate
// whose stop does not reach its runs fails the test, never hangs it.
const gateStubBound = 10 * time.Second

// standInGateTools puts stand-ins for ffmpeg and ffprobe on PATH, alone
// there, so the gate finds both tools (videoRunnable) on any host, the
// paths kept before dropped for the test (unpinTools). Nothing runs them:
// the test stands in for the gate's runs too.
func standInGateTools(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		name := tool
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 0\n"), 0o700)) // #nosec G306 -- an executable stand-in
	}
	t.Setenv("PATH", dir)
	unpinTools(t)
	return dir
}

// untilStopped is a stand-in gate run's wait: until ctx ends, then ctx's
// error as a run's, or, past gateStubBound, an error of its own.
func untilStopped(ctx context.Context, what string) error {
	select {
	case <-ctx.Done():
		return fmt.Errorf("%s: %w", what, ctx.Err())
	case <-time.After(gateStubBound):
		return errors.New(what + ": the stand-in was never stopped")
	}
}

// noLandlock is a stand-in for the gate's Landlock probe on a host
// without it: the block's video.allow_unsandboxed then takes the grant.
func noLandlock() (int, error) { return 0, errors.New("simulated: no Landlock") }

// assertAStopEndsTheGate makes the gate's bot as main does
// (processBots.newBot), its video block video, on a context it cancels
// once started is closed (the stand-in run is under way), and checks that
// the creation ends within two seconds of the stop, with errStartStopped,
// the bot not made nor marked as one whose start failed, the grant count
// back where it was (held: the grants the gate holds while that run is
// under way), and no line of a verdict: no "video watching" line, on or
// off, nor any line the stop would have caused (failures).
func assertAStopEndsTheGate(t *testing.T, logged *lockedBuffer, video *VideoConfig, held int32, started <-chan struct{}, failures ...string) {
	t.Helper()
	if videoTempRoot == "" {
		useVideoTempRoot(t)
	}
	cfg := videoGateConfig(video)
	shared := newProcessBots([]BotConfig{cfg}, configsNotRun{})
	db := setupTestDB(t)
	before := unsandboxedGrants.Load()
	t.Cleanup(func() { unsandboxedGrants.Store(before) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	made := make(chan *Bot, 1)
	go func() {
		b, err := shared.newBot(ctx, db, cfg, &MockClock{currentTime: time.Now()}, &MockTelegramClient{})
		made <- b
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(gateStubBound):
		t.Fatal("the gate's run did not start")
	}
	assert.Equal(t, before+held, unsandboxedGrants.Load(), "the grants the gate holds while its run is under way")
	stopped := time.Now()
	cancel()
	err := awaitStart(t, done, 2*gateStubBound)
	assert.Less(t, time.Since(stopped), 2*time.Second, "the stop ends the gate's run at once")
	assert.Nil(t, <-made, "no bot")
	require.ErrorIs(t, err, errStartStopped)
	assert.Equal(t, "the process stopped before the bot's Telegram init succeeded (the video gate)", err.Error())
	assert.Equal(t, before, unsandboxedGrants.Load(), "the grant count back where it was: the stop gives back any grant")
	assert.False(t, shared.orphans.failedToStart(cfg.ID), "a bot whose start the stop ended is not marked")
	for _, failure := range failures {
		assert.NotContains(t, logged.String(), failure)
	}
	assert.NotContains(t, logged.String(), "video watching")
}

// G-1 (the blind I1 round 2 review): the gate's self-test runs under
// NewBot's context, the process's run (main's signal context), so a stop
// during it ends the run at once, and the bot's creation with it: the bot
// does not start, no line says the self-test failed, and the gate's grant
// goes. At b9010a6 it ran on context.Background(): the stop waited for the
// self-test, which logged a failure, and the bot was made, video off. The
// check run's second self-test, run after a task cap that binds no user
// (errTaskCapUnbound) under video.allow_unsandboxed, is ended the same way.
// So is a check run that reports such a task cap once the stop is in, with
// video.allow_unsandboxed unset or set: no line that there is no sandbox,
// no grant, and no second self-test. At 321e0a9, unset, the gate logged
// that there was no sandbox and the bot was made, video off; set, it took
// the grant and ran the second self-test.
func TestVideoGate_AStopEndsTheSelfTest(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("the self-test", func(t *testing.T) {
		logged := captureInfoLocked(t)
		standInGateTools(t)
		runs := stubVersions(t, tokens("8.1.3", "8.1.3"))
		started := make(chan struct{})
		stubGate(t, noLandlock, func(ctx context.Context, _ string, _ bool) (sandboxReport, error) {
			close(started)
			return sandboxReport{}, untilStopped(ctx, "sandbox check")
		})
		assertAStopEndsTheGate(t, logged, &VideoConfig{AllowUnsandboxed: true}, 1, started, "the ffmpeg self-test failed")
		assert.Zero(t, runs.Load(), "no version is read after the stop")
	})

	t.Run("the second self-test, after a task cap that binds no user", func(t *testing.T) {
		logged := captureInfoLocked(t)
		standInGateTools(t)
		runs := stubVersions(t, tokens("8.1.3", "8.1.3"))
		started := make(chan struct{})
		var selfTests int
		stubGate(t, func() (int, error) { return minSandboxABI, nil }, func(ctx context.Context, _ string, landlock bool) (sandboxReport, error) {
			selfTests++
			if landlock {
				return sandboxReport{}, fmt.Errorf("sandbox check: %w", errTaskCapUnbound)
			}
			close(started)
			return sandboxReport{}, untilStopped(ctx, "sandbox check")
		})
		assertAStopEndsTheGate(t, logged, &VideoConfig{AllowUnsandboxed: true}, 1, started, "the ffmpeg self-test failed")
		assert.Equal(t, 2, selfTests, "the full self-test, then the check run's without the whole sandbox")
		assert.Zero(t, runs.Load(), "no version is read after the stop")
	})

	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprintf("a task cap that binds no user, reported as the stop lands, allow_unsandboxed %v", allow), func(t *testing.T) {
			logged := captureInfoLocked(t)
			standInGateTools(t)
			runs := stubVersions(t, tokens("8.1.3", "8.1.3"))
			started := make(chan struct{})
			var selfTests int
			stubGate(t, func() (int, error) { return minSandboxABI, nil }, func(ctx context.Context, _ string, landlock bool) (sandboxReport, error) {
				selfTests++
				if !landlock {
					return sandboxReport{}, untilStopped(ctx, "sandbox check")
				}
				close(started)
				if err := untilStopped(ctx, "sandbox check"); !errors.Is(err, context.Canceled) {
					return sandboxReport{}, err
				}
				return sandboxReport{}, fmt.Errorf("sandbox check: %w", errTaskCapUnbound) // the run's own verdict, the stop in by then
			})
			assertAStopEndsTheGate(t, logged, &VideoConfig{AllowUnsandboxed: allow}, 0, started,
				"no sandbox for ffmpeg", "the ffmpeg self-test failed")
			assert.Equal(t, 1, selfTests, "no run after the stop: the check run alone")
			assert.Zero(t, runs.Load(), "no version is read after the stop")
		})
	}
}

// G-1: the gate's version reads run under NewBot's context too: a stop
// during one, ffmpeg's or ffprobe's, ends it at once, and the creation with
// it, with no line of that read, none for the tool after it, and no warning
// of the key; and a read that gives its version once the stop is in is
// logged no more than a read the stop ended. At b9010a6 the reads ran on
// context.Background(): the stop waited for the read, which logged that it
// could not read the version.
func TestVideoGate_AStopEndsAVersionRead(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	blocked := func(ctx context.Context, tool string) (string, error) {
		return "", untilStopped(ctx, tool+": waiting for a slot")
	}
	readAfter := func(ctx context.Context, tool string) (string, error) {
		_ = untilStopped(ctx, tool) // its version once the stop is in (or past the bound, unstopped)
		return versionOutput(tool, "8.1.3"), nil
	}
	const ffmpegLine = `[video_gate_bot] video: "ffmpeg version 8.1.3`
	for _, tc := range []struct {
		name    string
		stopped string                                                 // the tool whose read the stop lands in
		run     func(ctx context.Context, tool string) (string, error) // that read; every other gives 8.1.3
		accept  acceptedVersions
		read    []string // the tools read
		failure string   // the line its read would have logged
		before  []string // the lines of the reads before the stop, kept as they were
	}{
		{"ffprobe's read, blocked until the stop", "ffprobe", blocked, nil, []string{"ffmpeg", "ffprobe"},
			"could not read the ffprobe version", []string{ffmpegLine}},
		{"ffmpeg's read, blocked until the stop", "ffmpeg", blocked, nil, []string{"ffmpeg"},
			"could not read the ffmpeg version", nil},
		{"ffmpeg's read, giving its version once the stop is in", "ffmpeg", readAfter, acceptedVersions{"8.1.3"}, []string{"ffmpeg"},
			ffmpegLine, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logged := captureInfoLocked(t)
			warned := captureErrorsLocked(t)
			standInGateTools(t)
			stubGate(t, noLandlock, reporting(sandboxReport{}))
			started := make(chan struct{})
			prev, prevStubbed := gateVersion, gateVersionStubbed
			t.Cleanup(func() { gateVersion, gateVersionStubbed = prev, prevStubbed })
			var read []string
			gateVersion = func(ctx context.Context, tool string) (string, error) {
				read = append(read, tool)
				if tool != tc.stopped {
					return versionOutput(tool, "8.1.3"), nil
				}
				close(started)
				return tc.run(ctx, tool)
			}
			gateVersionStubbed = true
			assertAStopEndsTheGate(t, logged, &VideoConfig{AllowUnsandboxed: true, AcceptToolVersion: tc.accept}, 1, started, tc.failure)
			assert.Equal(t, tc.read, read, "no tool is read after the stop")
			for _, line := range tc.before {
				assert.Contains(t, logged.String(), line, "the read before the stop is logged as it was")
			}
			if tc.before == nil {
				assert.NotContains(t, logged.String(), ffmpegLine, "nothing of the read the stop came in")
			}
			assert.Empty(t, warned.String(), "no warning of the key")
		})
	}
}
