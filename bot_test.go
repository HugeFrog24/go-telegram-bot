package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestContentBlocksForMessage(t *testing.T) {
	t.Run("empty message yields no blocks", func(t *testing.T) {
		blocks := contentBlocksForMessage(Message{IsUser: true})
		assert.Empty(t, blocks)
	})

	t.Run("user text only yields one text block", func(t *testing.T) {
		blocks := contentBlocksForMessage(Message{IsUser: true, Text: "hello"})
		assert.Len(t, blocks, 1)
		assert.NotNil(t, blocks[0].OfText)
		assert.Equal(t, "hello", blocks[0].OfText.Text)
	})

	t.Run("user single image without caption — no label, no text", func(t *testing.T) {
		blocks := contentBlocksForMessage(Message{
			IsUser:       true,
			ImageFileIDs: []string{"file_solo"},
		})
		assert.Len(t, blocks, 1)
		assert.NotNil(t, blocks[0].OfImage)
		assert.NotNil(t, blocks[0].OfImage.Source.OfFile)
		assert.Equal(t, "file_solo", blocks[0].OfImage.Source.OfFile.FileID)
	})

	t.Run("user single image with caption — image before text", func(t *testing.T) {
		blocks := contentBlocksForMessage(Message{
			IsUser:       true,
			Text:         "is this right?",
			ImageFileIDs: []string{"file_solo"},
		})
		assert.Len(t, blocks, 2)
		assert.NotNil(t, blocks[0].OfImage, "image block must come before text per Anthropic guidance")
		assert.Equal(t, "file_solo", blocks[0].OfImage.Source.OfFile.FileID)
		assert.NotNil(t, blocks[1].OfText)
		assert.Equal(t, "is this right?", blocks[1].OfText.Text)
	})

	t.Run("user album (multi-image) labels each with Image N:", func(t *testing.T) {
		blocks := contentBlocksForMessage(Message{
			IsUser:       true,
			Text:         "compare these",
			ImageFileIDs: []string{"file_a", "file_b", "file_c"},
		})
		assert.Len(t, blocks, 7)
		assert.Equal(t, "Image 1:", blocks[0].OfText.Text)
		assert.Equal(t, "file_a", blocks[1].OfImage.Source.OfFile.FileID)
		assert.Equal(t, "Image 2:", blocks[2].OfText.Text)
		assert.Equal(t, "file_b", blocks[3].OfImage.Source.OfFile.FileID)
		assert.Equal(t, "Image 3:", blocks[4].OfText.Text)
		assert.Equal(t, "file_c", blocks[5].OfImage.Source.OfFile.FileID)
		assert.Equal(t, "compare these", blocks[6].OfText.Text)
	})

	t.Run("assistant message with images-set is text-only (defensive)", func(t *testing.T) {
		blocks := contentBlocksForMessage(Message{
			IsUser:       false,
			Text:         "I see your screenshot",
			ImageFileIDs: []string{"file_should_be_ignored"},
		})
		assert.Len(t, blocks, 1)
		assert.NotNil(t, blocks[0].OfText)
		assert.Equal(t, "I see your screenshot", blocks[0].OfText.Text)
	})

	t.Run("whitespace-only text is skipped but images survive", func(t *testing.T) {
		blocks := contentBlocksForMessage(Message{
			IsUser:       true,
			Text:         "   \n  ",
			ImageFileIDs: []string{"file_x"},
		})
		assert.Len(t, blocks, 1)
		assert.NotNil(t, blocks[0].OfImage)
	})
}

func TestStripDeadFileIDFromMemory(t *testing.T) {
	b, _ := setupBotForTest(t, 100)
	chatID := int64(42)

	cm := b.getOrCreateChatMemory(chatKey(chatID))
	cm.Messages = []Message{
		{IsUser: true, Text: "first", ImageFileIDs: []string{"file_a", "file_b"}},
		{IsUser: false, Text: "reply"},
		{IsUser: true, Text: "third", ImageFileIDs: []string{"file_b", "file_c"}},
	}

	b.stripDeadFileIDFromMemory(chatKey(chatID), "file_b")

	assert.Equal(t, []string{"file_a"}, cm.Messages[0].ImageFileIDs, "file_b should be removed from message 1")
	assert.Empty(t, cm.Messages[1].ImageFileIDs, "assistant message untouched")
	assert.Equal(t, []string{"file_c"}, cm.Messages[2].ImageFileIDs, "file_b should be removed from message 3")
}

func TestStripDeadFileIDFromMemory_UnknownChatIsNoop(t *testing.T) {
	b, _ := setupBotForTest(t, 100)
	b.stripDeadFileIDFromMemory(chatKey(99999), "file_anything")
}

// videoGateBot builds a Bot around the given video block. The database is
// created by the caller so a test can change PATH after it and before NewBot.
// The gate may let tools run unsandboxed for the process; that is undone
// when the test ends. Where the version runs are the real ones and the
// test's block names no version to accept, the block accepts the tools on
// PATH that the gate cannot judge (testAcceptedTools), as an operator of
// such a host would, so the tests that need a real video bot run on a
// distribution's ffmpeg too (Ubuntu's, in CI): the test's config alone,
// never a production default. videoGateBotExact takes the block as given.
func videoGateBot(t *testing.T, db *gorm.DB, video *VideoConfig) *Bot {
	t.Helper()
	if video != nil && video.AcceptToolVersion == nil && !gateVersionStubbed {
		video.AcceptToolVersion = testAcceptedTools(t)
	}
	return videoGateBotExact(t, db, video)
}

// videoGateBotExact is videoGateBot with the video block exactly as given.
func videoGateBotExact(t *testing.T, db *gorm.DB, video *VideoConfig) *Bot {
	t.Helper()
	if videoTempRoot == "" {
		useVideoTempRoot(t) // the gate makes the install's video jobs' directory: in the test's own, not the OS's
	}
	prev := unsandboxedGrants.Load()
	t.Cleanup(func() { unsandboxedGrants.Store(prev) })
	b, err := NewBot(context.Background(), db, videoGateConfig(video), &MockClock{currentTime: time.Now()}, &MockTelegramClient{})
	assert.NoError(t, err)
	return b
}

// videoGateConfig is the config of the bot videoGateBotExact makes, its
// video block video.
func videoGateConfig(video *VideoConfig) BotConfig {
	return BotConfig{
		ID:              "video_gate_bot",
		OwnerTelegramID: 1,
		TelegramToken:   "test_token",
		MemorySize:      10,
		MessagePerHour:  5,
		MessagePerDay:   10,
		Model:           "claude-haiku-4-5",
		Active:          true,
		Video:           video,
	}
}

// stubGate replaces the gate's Landlock probe and, when selfTest is not nil,
// its self-test for one test.
func stubGate(t *testing.T, probe func() (int, error), selfTest func(context.Context, string, bool) (sandboxReport, error)) {
	t.Helper()
	prevProbe, prevSelfTest := gateSandbox, gateSelfTest
	t.Cleanup(func() { gateSandbox, gateSelfTest = prevProbe, prevSelfTest })
	gateSandbox = probe
	if selfTest != nil {
		gateSelfTest = selfTest
	}
}

// reporting is a stand-in self-test that passes and reports r's layers,
// with oom_score_adj and the nice level set and every capability dropped.
func reporting(r sandboxReport) func(context.Context, string, bool) (sandboxReport, error) {
	r.OOMScoreAdj, r.Nice, r.NoCapabilities = true, true, true
	return func(context.Context, string, bool) (sandboxReport, error) { return r, nil }
}

// assertSandboxLines checks that a gate which turned video on logged the
// sandbox's layers (layers, a prefix of that line) and its gaps; off Linux,
// that there is no sandbox (Ruling 19 item 8).
func assertSandboxLines(t *testing.T, logged, layers string) {
	t.Helper()
	if !sandboxHelper {
		assert.Contains(t, logged, "[video_gate_bot] video: there is no sandbox on this OS: ffmpeg can do anything the bot's user can")
		return
	}
	assert.Contains(t, logged, layers)
	assert.Contains(t, logged, "[video_gate_bot] video: the sandbox does not cover ")
}

// onPath skips the test unless ffmpeg and ffprobe are on PATH. Unlike
// requireFFmpeg it leaves the unsandboxed switch alone: the gate sets it.
func onPath(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not on PATH", tool)
		}
	}
}

// HC2-80 (I-4): "video watching on" is logged once the gate turns video
// on, by the bot's creation once it has succeeded (NewBot; R2-1 (d)), never
// at load, before the gate has run: a config with a video block, loaded,
// then created with no ffmpeg on PATH (the tool lookup's seam), logs the
// gate's off line and not it; the same config created with its gate
// passing logs it, once.
func TestNewBot_VideoWatchingOnIsLoggedOnceTheGateTurnsItOn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const on = "[video_on_bot] video watching on: lookups are narrated only on models that write progress notes"
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "video.json"),
		[]byte(`{"id":"video_on_bot","active":true,"telegram_token":"t-video-on","owner_telegram_id":123,"model":"claude-haiku-4-5",`+
			`"memory_size":10,"messages_per_hour":5,"messages_per_day":10,"temp_ban_duration":"1h","video":{}}`), 0o600))
	// loadAndCreate loads dir and creates its bot, its video block video
	// when that is set, and returns it with what was logged meanwhile.
	loadAndCreate := func(t *testing.T, video *VideoConfig) (*Bot, string) {
		t.Helper()
		info := captureInfoLocked(t)
		configs, _, err := loadConfigDir(dir)
		require.NoError(t, err)
		require.Len(t, configs, 1)
		cfg := configs[0]
		require.NotNil(t, cfg.Video, "the config's video block")
		if video != nil {
			cfg.Video = video
		}
		if videoTempRoot == "" {
			useVideoTempRoot(t)
		}
		prev := unsandboxedGrants.Load()
		t.Cleanup(func() { unsandboxedGrants.Store(prev) })
		b, err := NewBot(context.Background(), setupTestDB(t), cfg, &MockClock{currentTime: time.Now()}, &MockTelegramClient{})
		require.NoError(t, err)
		return b, info.String()
	}

	t.Run("its gate fails: no ffmpeg on PATH", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		unpinTools(t)
		b, logged := loadAndCreate(t, nil)
		assert.False(t, b.videoOn())
		assert.Contains(t, logged, "[video_on_bot] video: ffmpeg/ffprobe not found on PATH; video watching is off")
		assert.NotContains(t, logged, "video watching on")
	})
	t.Run("its gate passes", func(t *testing.T) {
		b, logged := loadAndCreate(t, grantingVideo(t, nil))
		require.True(t, b.videoOn())
		assert.Equal(t, 1, strings.Count(logged, on), logged)
	})
}

func TestNewBot_VideoGate(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var logged, warned bytes.Buffer
	prev, prevErr := InfoLogger, ErrorLogger
	InfoLogger, ErrorLogger = log.New(&logged, "", 0), log.New(&warned, "", 0)
	t.Cleanup(func() { InfoLogger, ErrorLogger = prev, prevErr })
	reset := func() {
		logged.Reset()
		warned.Reset()
	}

	t.Run("no video block: off", func(t *testing.T) {
		b := videoGateBot(t, setupTestDB(t), nil)
		assert.False(t, b.videoOn())
		assert.Nil(t, b.video)
		assert.NotContains(t, logged.String(), "video:")
	})

	// Real tools and the real sandbox probe. Where Landlock runs, video is on
	// (TestNewBot_VideoGateSandboxOn checks the ABI line). Elsewhere, as on
	// Windows, it is off unless allow_unsandboxed, and then on with a warning.
	t.Run("video block with ffmpeg and ffprobe", func(t *testing.T) {
		onPath(t)
		reset()
		block := &VideoConfig{SheetFrames: 8}
		b := videoGateBot(t, setupTestDB(t), block)
		// AcceptToolVersion: what the test accepted of the host's tools
		// (videoGateBot), Ubuntu's 6.1.1-3ubuntu5 in CI; none elsewhere.
		want := VideoConfig{MaxDurationSeconds: 600, SheetFrames: 8, MaxLookups: 6, MaxFramesPerLookup: 12, RetentionHours: 24,
			AcceptToolVersion: block.AcceptToolVersion}
		if sandboxUsable(sandboxAvailable()) != nil || taskCapUnboundHere(t) {
			assert.False(t, b.videoOn(), "no sandbox and no opt-out: off")
			assert.Nil(t, b.video)
			assert.Contains(t, logged.String(), "[video_gate_bot] video: no sandbox for ffmpeg (")
			assert.Contains(t, logged.String(), "video watching is off")
			assert.False(t, unsandboxedAllowed(), "nothing may run without the sandbox")

			reset()
			b = videoGateBot(t, setupTestDB(t), &VideoConfig{SheetFrames: 8, AllowUnsandboxed: true})
			want.AllowUnsandboxed = true
			assert.Contains(t, warned.String(), "[video_gate_bot] Warning: video: ffmpeg runs WITHOUT a full sandbox")
			assert.NotContains(t, logged.String(), "ffmpeg sandbox on")
		}
		assert.True(t, b.videoOn())
		require.NotNil(t, b.video)
		assert.Equal(t, want, *b.video)
		assert.Contains(t, logged.String(), `[video_gate_bot] video: "ffmpeg version `, "the version line is logged once video is on")
	})

	// The brief's test hook: Landlock unavailable, whatever the host has.
	t.Run("no Landlock: off without allow_unsandboxed, on with it", func(t *testing.T) {
		onPath(t)
		stubGate(t, func() (int, error) { return 0, errors.New("simulated: no Landlock") }, reporting(sandboxReport{Seccomp: true, TaskCap: true}))
		reset()
		b := videoGateBot(t, setupTestDB(t), &VideoConfig{})
		assert.False(t, b.videoOn())
		assert.Contains(t, logged.String(), "[video_gate_bot] video: no sandbox for ffmpeg (simulated: no Landlock); video watching is off")
		assert.Empty(t, warned.String())

		reset()
		b = videoGateBot(t, setupTestDB(t), &VideoConfig{AllowUnsandboxed: true})
		assert.True(t, b.videoOn(), "the opt-out runs ffmpeg without the sandbox")
		assert.True(t, unsandboxedAllowed())
		assert.Contains(t, warned.String(), "[video_gate_bot] Warning: video: ffmpeg runs WITHOUT a full sandbox (simulated: no Landlock)")
		assert.Contains(t, warned.String(), "read, write and run any file", "not only read (Ruling 19 item 8)")
		if sandboxHelper {
			assert.Contains(t, warned.String(), "a video that exploits ffmpeg could, without Landlock, read, write and run any file")
		}
		// The gate says "sandbox on" only when it found a sandbox. Its
		// layers and gaps are logged all the same.
		assert.NotContains(t, logged.String(), "ffmpeg sandbox on")
		assertSandboxLines(t, logged.String(), "[video_gate_bot] video: ffmpeg partial sandbox (")
	})

	// Ruling 15: Landlock below ABI 3 cannot deny truncation, so it counts as
	// no sandbox. The opt-out still runs the tools, through the helper,
	// which applies what the kernel's Landlock can deny.
	t.Run("Landlock ABI 2: off without allow_unsandboxed, on with it", func(t *testing.T) {
		onPath(t)
		stubGate(t, func() (int, error) { return 2, nil }, reporting(sandboxReport{ABI: 2, Seccomp: true, TaskCap: true}))
		reset()
		b := videoGateBot(t, setupTestDB(t), &VideoConfig{})
		assert.False(t, b.videoOn())
		assert.Contains(t, logged.String(),
			"[video_gate_bot] video: no sandbox for ffmpeg (the kernel's Landlock ABI 2 cannot deny file truncation, which takes ABI 3); video watching is off")
		assert.Empty(t, warned.String())

		reset()
		b = videoGateBot(t, setupTestDB(t), &VideoConfig{AllowUnsandboxed: true})
		assert.True(t, b.videoOn())
		assert.Contains(t, warned.String(), "[video_gate_bot] Warning: video: ffmpeg runs WITHOUT a full sandbox (the kernel's Landlock ABI 2 cannot deny file truncation")
		if sandboxHelper {
			assert.Contains(t, warned.String(), "could, with Landlock ABI 2, below 3, empty any file the bot's user can write")
		}
		assert.NotContains(t, logged.String(), "ffmpeg sandbox on")
		assertSandboxLines(t, logged.String(), "[video_gate_bot] video: ffmpeg partial sandbox (")
	})

	// Landlock without the seccomp filter (a kernel or container profile
	// without seccomp) is no sandbox either; the opt-out logs what only the
	// filter would close.
	t.Run("no seccomp filter: off without allow_unsandboxed, on with it", func(t *testing.T) {
		onPath(t)
		stubGate(t, func() (int, error) { return 7, fmt.Errorf("%w: seccomp: invalid argument", errNoSeccomp) },
			reporting(sandboxReport{ABI: 7, TaskCap: true}))
		reset()
		b := videoGateBot(t, setupTestDB(t), &VideoConfig{})
		assert.False(t, b.videoOn())
		assert.Contains(t, logged.String(), "[video_gate_bot] video: no sandbox for ffmpeg (no seccomp filter: seccomp: invalid argument); video watching is off")

		reset()
		b = videoGateBot(t, setupTestDB(t), &VideoConfig{AllowUnsandboxed: true})
		assert.True(t, b.videoOn())
		assert.Contains(t, warned.String(), "[video_gate_bot] Warning: video: ffmpeg runs WITHOUT a full sandbox (no seccomp filter")
		if sandboxHelper {
			assert.Contains(t, warned.String(), "could, without the seccomp filter, fork processes that leave the tool's group and outlive the run")
			assert.Contains(t, logged.String(), "[video_gate_bot] video: ffmpeg partial sandbox (Landlock ABI 7, no seccomp filter, task cap)\n")
			assert.Contains(t, logged.String(), "[video_gate_bot] video: the sandbox does not cover pathname unix sockets (ABI 9); UDP (ABI 10); "+gapFilterOnly)
		}
		assertSandboxLines(t, logged.String(), "[video_gate_bot] video: ffmpeg partial sandbox (")
		unsandboxedGrants.Add(-1)
	})

	// The warning names every layer the self-test found missing, not only
	// the first the probe met (Ruling 21 item 2): here neither Landlock nor
	// the filter, and then root's unbound task cap with the filter missing.
	for _, tc := range []struct {
		name   string
		probe  error
		report sandboxReport
		harms  []string
	}{
		{"neither layer", errors.New("simulated: no Landlock"), sandboxReport{TaskCap: true},
			[]string{"without Landlock, read, write and run any file", "; and, without the seccomp filter, fork processes"}},
		{"root plus a missing layer", fmt.Errorf("%w: seccomp: invalid argument", errNoSeccomp), sandboxReport{ABI: 7},
			[]string{"without the seccomp filter, fork processes", "; and, without a task cap (root), start threads"}},
	} {
		t.Run(tc.name+": the warning names every missing layer", func(t *testing.T) {
			onPath(t)
			stubGate(t, func() (int, error) { return tc.report.ABI, tc.probe }, reporting(tc.report))
			reset()
			b := videoGateBot(t, setupTestDB(t), &VideoConfig{AllowUnsandboxed: true})
			assert.True(t, b.videoOn())
			assert.Contains(t, warned.String(), "[video_gate_bot] Warning: video: ffmpeg runs WITHOUT a full sandbox (")
			if sandboxHelper {
				for _, harm := range tc.harms {
					assert.Contains(t, warned.String(), harm)
				}
			}
			assertSandboxLines(t, logged.String(), "[video_gate_bot] video: ffmpeg partial sandbox (")
			unsandboxedGrants.Add(-1)
		})
	}

	// Any self-test failure turns video off, and the log carries the tool's
	// stderr tail, quoted.
	t.Run("self-test fails: off, stderr logged", func(t *testing.T) {
		db := setupTestDB(t)
		fakeTool(t, "ffprobe", `echo 'probe "exploded"' >&2; exit 1`)
		fakeTool(t, "ffmpeg", "exit 0")
		reset()
		b := videoGateBot(t, db, &VideoConfig{AllowUnsandboxed: true})
		assert.False(t, b.videoOn())
		assert.Nil(t, b.video)
		assert.Contains(t, logged.String(), "[video_gate_bot] video: the ffmpeg self-test failed: probe: the tool failed: ffprobe: exit status 1",
			"a tool's exit is errToolFailed, not unsupported media (Ruling 19 item 2)")
		assert.Contains(t, logged.String(), `stderr "probe \"exploded\"\n"; video watching is off`)
	})

	// A gate that let tools run unsandboxed and then failed its self-test has
	// video off, so it takes that grant back; one that passed keeps it
	// (review Minor 6).
	t.Run("no Landlock, self-test fails: the unsandboxed grant is taken back", func(t *testing.T) {
		onPath(t)
		failing := func(context.Context, string, bool) (sandboxReport, error) {
			return sandboxReport{}, errors.New("simulated")
		}
		stubGate(t, func() (int, error) { return 0, errors.New("simulated: no Landlock") }, failing)
		before := unsandboxedGrants.Load()
		b := videoGateBot(t, setupTestDB(t), &VideoConfig{AllowUnsandboxed: true})
		assert.False(t, b.videoOn())
		assert.Equal(t, before, unsandboxedGrants.Load(), "the failed gate leaves no grant behind")

		passing := func(context.Context, string, bool) (sandboxReport, error) { return sandboxReport{}, nil }
		stubGate(t, func() (int, error) { return 0, errors.New("simulated: no Landlock") }, passing)
		b = videoGateBot(t, setupTestDB(t), &VideoConfig{AllowUnsandboxed: true})
		assert.True(t, b.videoOn())
		assert.Equal(t, before+1, unsandboxedGrants.Load(), "a passing gate keeps its grant")
	})

	// Only the check run, after the helper drops its capabilities, can tell
	// that the task cap binds no user (the bot as root): the sandbox is then
	// not whole, and video is off unless video.allow_unsandboxed, which runs
	// the self-test again without demanding the full sandbox (Ruling 19
	// item 4).
	t.Run("task cap unbound: off, or on under the opt-out", func(t *testing.T) {
		onPath(t)
		var demanded []bool
		selfTest := func(_ context.Context, _ string, landlock bool) (sandboxReport, error) {
			demanded = append(demanded, landlock)
			report := sandboxReport{ABI: 7, OOMScoreAdj: true, Seccomp: true, NoCapabilities: true}
			if landlock {
				return report, fmt.Errorf("sandbox check: %w", errTaskCapUnbound)
			}
			return report, nil
		}
		stubGate(t, func() (int, error) { return 7, nil }, selfTest)
		reset()
		before := unsandboxedGrants.Load()
		b := videoGateBot(t, setupTestDB(t), &VideoConfig{})
		assert.False(t, b.videoOn())
		assert.Contains(t, logged.String(), "[video_gate_bot] video: no sandbox for ffmpeg (sandbox check: the task cap does not bind")
		assert.Contains(t, logged.String(), "run the bot as a non-root user")
		assert.Contains(t, logged.String(), "video watching is off")
		assert.Equal(t, before, unsandboxedGrants.Load())

		reset()
		demanded = nil
		b = videoGateBot(t, setupTestDB(t), &VideoConfig{AllowUnsandboxed: true})
		assert.True(t, b.videoOn())
		assert.Equal(t, []bool{true, false}, demanded, "the full self-test, then the one without the demand")
		assert.Contains(t, warned.String(), "[video_gate_bot] Warning: video: ffmpeg runs WITHOUT a full sandbox (sandbox check: the task cap")
		if sandboxHelper {
			assert.Contains(t, warned.String(), "could, without a task cap (root), start threads until the host, or a container's pids limit, runs out of them")
		}
		assert.NotContains(t, logged.String(), "ffmpeg sandbox on")
		if sandboxHelper {
			assert.Contains(t, logged.String(),
				"[video_gate_bot] video: ffmpeg partial sandbox (Landlock ABI 7, seccomp filter, no task cap: run the bot as a non-root user)\n")
			assert.Contains(t, logged.String(), "[video_gate_bot] video: the sandbox does not cover "+gapAlways+"; "+gapThreads+"\n")
		}
		assertSandboxLines(t, logged.String(), "[video_gate_bot] video: ffmpeg partial sandbox (")
		assert.Equal(t, before+1, unsandboxedGrants.Load(), "the opt-out's grant")
		unsandboxedGrants.Add(-1)
	})

	// The real version runs, through stand-in tools (Task 8 round 2): a
	// release at the floor logs its two lines; a distribution's version, a
	// git build with no upstream number and a version run that fails turn
	// video off, each with a line naming its tool.
	// TestNewBot_VideoGateFFmpegFloor has every edge, with stand-in runs.
	for _, tc := range []struct{ name, ffmpeg, logs string }{
		{"a distribution's version: off", "echo 'ffmpeg version 6.1.1-3ubuntu5 Copyright (c) 2000-2023 the FFmpeg developers'",
			`[video_gate_bot] video: ffmpeg "6.1.1-3ubuntu5", an Ubuntu package, whose version does not show the fixes it carries, ` +
				`cannot be judged against the floor (8.1.3 or later of 8.1, 9.0.2 or later of 9.0, or 9.1 or later); video watching is off ` +
				`(only if this exact build carries the fixes the floor's releases carry`},
		{"a git build: off", "echo 'ffmpeg version N-118000-gabcdef0123 Copyright'",
			`[video_gate_bot] video: ffmpeg "N-118000-gabcdef0123", no upstream version number, cannot be judged against the floor (`},
		{"-version fails: off", "exit 1", "[video_gate_bot] video: could not read the ffmpeg version (ffmpeg: exit status 1); video watching is off"},
		{"8.1.3: on", "echo 'ffmpeg version 8.1.3 Copyright (c) 2000-2026 the FFmpeg developers'",
			`[video_gate_bot] video: "ffmpeg version 8.1.3`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTestDB(t)
			fakeTool(t, "ffprobe", "echo 'ffprobe version 8.1.3 Copyright (c) 2007-2026 the FFmpeg developers'")
			fakeTool(t, "ffmpeg", tc.ffmpeg)
			// The stand-ins cannot pass a real self-test; this is about the version runs.
			stubGate(t, func() (int, error) { return 7, nil },
				func(context.Context, string, bool) (sandboxReport, error) {
					return sandboxReport{ABI: 7, OOMScoreAdj: true, Seccomp: true}, nil
				})
			reset()
			b := videoGateBotExact(t, db, &VideoConfig{})
			assert.Contains(t, logged.String(), tc.logs)
			assert.Empty(t, warned.String())
			if !strings.HasSuffix(tc.name, ": on") {
				assert.False(t, b.videoOn())
				assert.NotContains(t, logged.String(), "ffmpeg sandbox on")
				return
			}
			assert.True(t, b.videoOn())
			assert.Contains(t, logged.String(), "[video_gate_bot] video: ffmpeg sandbox on (Landlock ABI 7, seccomp filter)")
			assert.Contains(t, logged.String(), `[video_gate_bot] video: "ffprobe version 8.1.3`)
		})
	}

	// oom_score_adj is a preference, not a control: when it cannot be set the
	// gate says so and video stays on (Ruling 14 note 4).
	t.Run("oom_score_adj not applied: on, logged", func(t *testing.T) {
		if !toolMemoryCapped {
			t.Skip("oom_score_adj is set only on Linux")
		}
		onPath(t)
		allowUnsandboxedWhereNeeded(t) // as root the task cap binds no one: without a grant the version reads' helper refuses
		stubGate(t, func() (int, error) { return 7, nil },
			func(context.Context, string, bool) (sandboxReport, error) { return sandboxReport{ABI: 7}, nil })
		reset()
		b := videoGateBot(t, setupTestDB(t), &VideoConfig{AllowUnsandboxed: true})
		assert.True(t, b.videoOn())
		assert.Contains(t, logged.String(), "[video_gate_bot] video: oom_score_adj could not be set")
	})

	// The nice level is a preference too (HC2-6): when the check run's
	// could not be set the gate says so, once, and video stays on; when it
	// was, the gate says nothing of it.
	t.Run("the nice level not applied: on, logged", func(t *testing.T) {
		if !sandboxHelper {
			t.Skip("the nice level is set only by the sandbox helper, on Linux")
		}
		onPath(t)
		allowUnsandboxedWhereNeeded(t) // as above
		stubGate(t, func() (int, error) { return 7, nil },
			func(context.Context, string, bool) (sandboxReport, error) {
				return sandboxReport{ABI: 7, OOMScoreAdj: true}, nil
			})
		reset()
		b := videoGateBot(t, setupTestDB(t), &VideoConfig{AllowUnsandboxed: true})
		assert.True(t, b.videoOn())
		assert.Contains(t, logged.String(), "[video_gate_bot] video: the nice level of ffmpeg's runs could not be set (10 was asked); "+
			"a run whose level cannot be set keeps the bot's own CPU priority\n")
		assert.Equal(t, 1, strings.Count(logged.String(), "nice level"))
		assert.NotContains(t, logged.String(), "oom_score_adj")

		stubGate(t, func() (int, error) { return 7, nil }, reporting(sandboxReport{ABI: 7}))
		reset()
		b = videoGateBot(t, setupTestDB(t), &VideoConfig{AllowUnsandboxed: true})
		assert.True(t, b.videoOn())
		assert.NotContains(t, logged.String(), "nice level")
	})

	// E2, the startup check (scoped F5): video on makes the process's video
	// jobs' directory, a directory of the bot's own, and leaves it empty;
	// a temp directory none can be made in (here a file) turns video off,
	// with one line naming the cause, before the sandbox is probed (so no
	// unsandboxed grant is taken), rather than every video being "could not
	// be processed".
	t.Run("the video jobs' directory: made, or unusable and off", func(t *testing.T) {
		onPath(t)
		stubGate(t, func() (int, error) { return 7, nil }, reporting(sandboxReport{ABI: 7, Seccomp: true, TaskCap: true}))
		stubVersions(t, tokens("8.1.3", "8.1.3")) // about the directory: the stand-in sandbox runs no real tool off Linux
		useVideoTempRoot(t)
		reset()
		b := videoGateBot(t, setupTestDB(t), &VideoConfig{AllowUnsandboxed: true})
		require.True(t, b.videoOn())
		info, err := os.Lstat(videoJobsParent(b.install))
		require.NoError(t, err, "made at startup")
		assert.NoError(t, ownVideoJobsDir(info))
		entries, err := os.ReadDir(videoJobsParent(b.install))
		require.NoError(t, err)
		assert.Empty(t, entries, "the startup check's job directory is removed again")

		db := setupTestDB(t)
		notADir := filepath.Join(t.TempDir(), "tmp")
		require.NoError(t, os.WriteFile(notADir, []byte("not a directory"), 0o600))
		videoTempRoot = notADir // useVideoTempRoot puts it back
		// No Landlock now: the opt-out would take a grant, were the jobs'
		// directory not checked first.
		stubGate(t, func() (int, error) { return 0, errors.New("simulated: no Landlock") }, reporting(sandboxReport{Seccomp: true, TaskCap: true}))
		before := unsandboxedGrants.Load()
		reset()
		b = videoGateBot(t, db, &VideoConfig{AllowUnsandboxed: true})
		assert.False(t, b.videoOn())
		assert.Nil(t, b.video)
		assert.Contains(t, logged.String(), "[video_gate_bot] video: "+notADirectoryCause(notADir))
		assert.Contains(t, logged.String(), "; video watching is off\n")
		assert.Equal(t, 1, strings.Count(logged.String(), "video watching is off"), "one line")
		assert.Empty(t, warned.String())
		assert.Equal(t, before, unsandboxedGrants.Load(), "no grant is taken")
	})

	t.Run("video block without the tools on PATH: off, logged", func(t *testing.T) {
		db := setupTestDB(t)
		reset()
		t.Setenv("PATH", "")
		unpinTools(t)
		b := videoGateBot(t, db, &VideoConfig{})
		assert.False(t, b.videoOn())
		assert.Nil(t, b.video)
		assert.Contains(t, logged.String(), "[video_gate_bot] video: ffmpeg/ffprobe not found on PATH; video watching is off")
	})
}

// Ruling 15: Landlock counts as a sandbox from ABI 3, the first that can deny
// truncation.
func TestSandboxUsable(t *testing.T) {
	assert.NoError(t, sandboxUsable(3, nil))
	assert.NoError(t, sandboxUsable(7, nil))
	for _, abi := range []int{1, 2} {
		assert.ErrorContains(t, sandboxUsable(abi, nil), "cannot deny file truncation", "ABI %d", abi)
	}
	probe := errors.New("no Landlock: it is Linux-only")
	assert.Equal(t, probe, sandboxUsable(0, probe), "no Landlock stays the probe's own reason")
}

// The gaps, by text, so that a change to the list shows here. Each part is
// what one layer, or none, leaves open (Rulings 18 item 4, 19 items 1, 2
// and 8).
const (
	gapFiles = "files: reading, writing and running any the bot's user may, the environment of each dumpable process of that user among them " +
		"(under Docker's init, PID 1, which holds the bot's environment) (ABI 1)"
	gapFilterOnly = "other processes' resource limits, priority and CPU affinity; " +
		"file metadata changes (mode, owner, times, extended attributes); SysV IPC, inotify and fanotify; " +
		"ioctl requests (TIOCSTI among them), priority-inheriting futexes and other prctl options; " +
		"new processes: one the tool forks can leave its group with setsid and outlive the run even while the bot lives, " +
		"with a fresh CPU-time budget and, below Landlock ABI 10, UDP; " +
		"every other system call (ptrace, namespaces, io_uring, bpf); "
	gapAlways = "file and process metadata (stat: whether a path exists, its size and times, and through /proc/<pid> whether a process does); " +
		"readlink targets and statfs; " +
		"the parent-death signal, which a thread the tool starts drops by exec (and which, without the filter, the tool can clear): " +
		"a tool may outlive a dead bot, under the layers and limits it ran with, until Docker's PID namespace or a systemd unit's " +
		"control-group kill ends it; " +
		"the user's pending-signal count, which the tool shares: real-time signals are queued to the tool only while that count " +
		"is under 64 (RLIMIT_SIGPENDING), but legacy ones that kill() or the kernel sends it are queued past that and counted, " +
		"at most one of each at a time for the process and for each thread (a run reached 92)"
	// Signals to other processes: only without the filter, below Landlock
	// ABI 6, which scopes them (T9-8.1: the always-printed entry's 64 is
	// the tool's own limit, not a bound on what it adds to the count here).
	gapSignals = "abstract unix sockets, and signals to other processes of the user, which may fill the user's pending-signal count " +
		"up to the receivers' own limits (ABI 6)"
	gapPool = "the user's task pool: RLIMIT_NPROC counts every task of the bot's user, so a compromised tool can take what is left of it " +
		"while other runs are going and make them fail until it ends, on any host, as every host runs two or more at once"
	gapThreads = "threads: RLIMIT_NPROC does not bind the bot's user (root), so a tool can start them until the host, " +
		"or a container's pids limit, runs out"
)

// What the layers leave open, in every mode that runs video: the full
// sandbox names only what no layer covers, the shared task pool among them;
// each partial one adds what its missing layer would close.
func TestSandboxGaps(t *testing.T) {
	full := gapAlways + "; " + gapPool
	for _, abi := range []int{3, 4, 7, 10} {
		assert.Equal(t, full, sandboxGaps(sandboxReport{ABI: abi, Seccomp: true, TaskCap: true}), "ABI %d with the filter", abi)
	}
	// Without the filter (Landlock from ABI 3, under the opt-out).
	assert.Equal(t, "TCP (ABI 4); "+gapSignals+"; pathname unix sockets (ABI 9); UDP (ABI 10); "+
		gapFilterOnly+full, sandboxGaps(sandboxReport{ABI: 3, TaskCap: true}))
	assert.Equal(t, gapSignals+"; pathname unix sockets (ABI 9); UDP (ABI 10); "+gapFilterOnly+full,
		sandboxGaps(sandboxReport{ABI: 4, TaskCap: true}))
	assert.Equal(t, "pathname unix sockets (ABI 9); UDP (ABI 10); "+gapFilterOnly+full, sandboxGaps(sandboxReport{ABI: 7, TaskCap: true}))
	assert.Equal(t, "UDP (ABI 10); "+gapFilterOnly+full, sandboxGaps(sandboxReport{ABI: 9, TaskCap: true}))
	assert.Equal(t, gapFilterOnly+full, sandboxGaps(sandboxReport{ABI: 10, TaskCap: true}))
	// Landlock below ABI 3, with the filter.
	assert.Equal(t, "file truncation (ABI 3); "+full, sandboxGaps(sandboxReport{ABI: 2, Seccomp: true, TaskCap: true}))
	// Without Landlock: the filter alone, then nothing but the limits.
	assert.Equal(t, gapFiles+"; file truncation (ABI 3); "+full, sandboxGaps(sandboxReport{Seccomp: true, TaskCap: true}),
		"the filter alone, under video.allow_unsandboxed")
	assert.Equal(t, gapFiles+"; file truncation (ABI 3); TCP (ABI 4); "+gapSignals+"; "+
		"pathname unix sockets (ABI 9); UDP (ABI 10); "+gapFilterOnly+full, sandboxGaps(sandboxReport{TaskCap: true}))
	// A task cap that binds no user (root, under the opt-out).
	assert.Equal(t, gapAlways+"; "+gapThreads, sandboxGaps(sandboxReport{ABI: 7, Seccomp: true}))
	for _, gaps := range []string{sandboxGaps(sandboxReport{ABI: 3, Seccomp: true}), sandboxGaps(sandboxReport{Seccomp: true})} {
		assert.NotContains(t, gaps, "signals to other processes")
	}
}

// The gate's log lines about the sandbox, in every mode that runs video
// (Ruling 19 item 8): the layers in place, then what they leave open; off
// Linux, that there is none.
func TestSandboxSummary(t *testing.T) {
	for _, tc := range []struct {
		name         string
		helper, full bool
		report       sandboxReport
		first        string
	}{
		{"full", true, true, sandboxReport{ABI: 7, Seccomp: true, TaskCap: true}, "ffmpeg sandbox on (Landlock ABI 7, seccomp filter)"},
		{"no Landlock", true, false, sandboxReport{Seccomp: true, TaskCap: true}, "ffmpeg partial sandbox (no Landlock, seccomp filter, task cap)"},
		{"Landlock ABI 2", true, false, sandboxReport{ABI: 2, Seccomp: true, TaskCap: true},
			"ffmpeg partial sandbox (Landlock ABI 2, seccomp filter, task cap)"},
		{"no filter", true, false, sandboxReport{ABI: 7, TaskCap: true}, "ffmpeg partial sandbox (Landlock ABI 7, no seccomp filter, task cap)"},
		{"neither", true, false, sandboxReport{TaskCap: true}, "ffmpeg partial sandbox (no Landlock, no seccomp filter, task cap)"},
		{"root", true, false, sandboxReport{ABI: 7, Seccomp: true},
			"ffmpeg partial sandbox (Landlock ABI 7, seccomp filter, no task cap: run the bot as a non-root user)"},
	} {
		assert.Equal(t, []string{tc.first, "the sandbox does not cover " + sandboxGaps(tc.report)},
			sandboxSummary(tc.helper, tc.full, tc.report), tc.name)
	}
	assert.Equal(t, []string{"there is no sandbox on this OS: ffmpeg can do anything the bot's user can, reading, writing and running any file and using the network"},
		sandboxSummary(false, false, sandboxReport{}), "off Linux, under the opt-out")
}

// The opt-out's warning says what a video that exploits ffmpeg could do for
// want of each layer the self-test found missing, every one of them, not
// only the first the probe met (Ruling 21 item 2); without Landlock, read,
// write and run files, not only read them (Ruling 19 item 8).
func TestUnsandboxedHarm(t *testing.T) {
	const (
		files    = "without Landlock, read, write and run any file the bot's user can (every bot's token, the chat database, other chats' media)"
		truncate = "with Landlock ABI 2, below 3, empty any file the bot's user can write (the chat database, stored videos, a writable config)"
		filter   = "without the seccomp filter, fork processes that leave the tool's group and outlive the run, and use what else only the filter " +
			"closes, as the gaps line lists (other processes, SysV IPC, ptrace, the sockets its Landlock ABI allows)"
		threads = "without a task cap (root), start threads until the host, or a container's pids limit, runs out of them"
	)
	for _, tc := range []struct {
		name   string
		helper bool
		report sandboxReport
		want   string
	}{
		{"off Linux", false, sandboxReport{},
			"with no sandbox on this OS, do anything the bot's user can: read, write and run any file " +
				"(every bot's token, the chat database, other chats' media) and use the network"},
		{"no Landlock", true, sandboxReport{Seccomp: true, TaskCap: true}, files},
		{"Landlock ABI 2", true, sandboxReport{ABI: 2, Seccomp: true, TaskCap: true}, truncate},
		{"no filter", true, sandboxReport{ABI: 7, TaskCap: true}, filter},
		{"Landlock ABI 2, no filter", true, sandboxReport{ABI: 2, TaskCap: true}, truncate + "; and, " + filter},
		{"neither layer", true, sandboxReport{TaskCap: true}, files + "; and, " + filter},
		{"root", true, sandboxReport{ABI: 7, Seccomp: true}, threads},
		{"root without Landlock", true, sandboxReport{Seccomp: true}, files + "; and, " + threads},
		{"root without the filter", true, sandboxReport{ABI: 7}, filter + "; and, " + threads},
		{"root with neither layer", true, sandboxReport{}, files + "; and, " + filter + "; and, " + threads},
	} {
		assert.Equal(t, tc.want, unsandboxedHarm(tc.helper, tc.report), tc.name)
	}
}
