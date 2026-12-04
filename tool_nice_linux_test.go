//go:build linux

package main

// H-C2 batch B2b, HC2-6, on Linux, through the real sandbox helper: every
// tool run has the nice level toolNice, a frame lookup's probe and render
// lookupNice, read from outside in /proc/<pid>/stat; a tool cannot change
// its own level; and a spec asks for one of the two or is refused.

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// standInSleepNice is the nice level of the stand-in tool this test
// started (standInSleepFile): field 19 of its /proc stat.
func standInSleepNice(t *testing.T) int {
	t.Helper()
	_, rest, ok := strings.Cut(standInSleepFile(t, "stat"), ") ") // pid (comm) state ppid pgrp ...
	require.True(t, ok)
	fields := strings.Fields(rest) // from the state, field 3
	require.GreaterOrEqual(t, len(fields), 17)
	nice, err := strconv.Atoi(fields[16])
	require.NoError(t, err)
	return nice
}

// Stand-in tools named ffprobe and ffmpeg (shell scripts that exec sleep)
// run through the real sandbox helper, so each has the level a real run
// gets; the test reads it from outside and then ends the run. A video's
// probe, its render and its keyframe scan (HC2-9) have toolNice; a
// lookup's probe and, with the probe already made in the call, its render
// have lookupNice.
func TestToolRuns_ALookupsRunsHaveTheHighestNiceLevel(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	fakeTool(t, "ffprobe", "exec sleep 37")
	fakeTool(t, "ffmpeg", "exec sleep 37")
	b, _ := setupBotForTest(t, 123)
	path := filepath.Join(t.TempDir(), "media")
	ebml := append([]byte{0x1A, 0x45, 0xDF, 0xA3}, make([]byte, 28)...) // Matroska's first bytes, as probeDemuxer reads them
	require.NoError(t, os.WriteFile(path, ebml, 0o600))
	p := mediaProbe{Format: "matroska,webm", Codec: "vp9", Duration: 3, Width: 512, Height: 512}
	row := b.createMessage(chatKey(1), 1, "u", "user", "", true)
	require.NoError(t, b.storeMessage(&row))
	v := Video{Path: path, Kind: "video", MessageID: row.ID} // its message's row: a lookup reads its video's sender there (R2-1)
	v.ID = 7
	spec := sheetSpec{Start: 0, End: 3, Frames: 6, MaxEdge: maxImageEdge}
	for _, tc := range []struct {
		name string
		want int
		run  func(ctx context.Context) error
	}{
		{"a video's probe", toolNice, func(ctx context.Context) error {
			_, err := probeMedia(ctx, path, "video")
			return err
		}},
		{"a video's render", toolNice, func(ctx context.Context) error {
			_, _, err := renderSheet(ctx, path, p, spec)
			return err
		}},
		{"a video's keyframe scan", toolNice, func(ctx context.Context) error {
			_, err := productionKeyframeGap(ctx, path, p)
			return err
		}},
		{"a lookup's probe", lookupNice, func(ctx context.Context) error {
			_, _, err := b.renderLookup(ctx, v, spec, b.newLookupBudget())
			return err
		}},
		{"a lookup's render", lookupNice, func(ctx context.Context) error {
			budget := b.newLookupBudget()
			budget.probes[v.ID] = p
			_, _, err := b.renderLookup(ctx, v, spec, budget)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- tc.run(ctx) }()
			nice := standInSleepNice(t)
			cancel()
			assert.ErrorIs(t, await(t, done, tc.name+"'s end"), context.Canceled, "%s ends with its context", tc.name)
			assert.Equal(t, tc.want, nice, tc.name)
		})
	}
}

// The tool cannot take its level back: the seccomp filter refuses
// setpriority (ENOSYS), whether the tool asks for more of the CPU (a lower
// level than its own) or for less, and a lookup's tool the same.
func TestMediaSandbox_AToolCannotChangeItsNiceLevel(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireLandlock(t)
	if seccompProbe() != nil {
		t.Skip("no seccomp filter here")
	}
	standInTool(t, "sandbox-probe")
	for _, tc := range []struct {
		name string
		ctx  context.Context
		nice int
	}{
		{"a tool lowering its level", context.Background(), toolNice - 1},
		{"a tool lowering its level to the bot's", context.Background(), 0},
		{"a tool raising its level", context.Background(), lookupNice},
		{"a lookup's tool lowering its level", lookupRun(context.Background()), toolNice},
	} {
		out, err := runTool(tc.ctx, "sandbox-probe", inputDir(t), "", []string{"setpriority", "0", strconv.Itoa(tc.nice)})
		var te *toolError
		if assert.ErrorAs(t, err, &te, "%s: the run must fail", tc.name) {
			assert.Contains(t, strings.ToLower(te.Stderr()), "function not implemented", tc.name)
		}
		assert.Empty(t, out, tc.name)
	}
}

// A spec asks for one of the two levels: validate, which runs on both
// sides of the re-exec, refuses every other.
func TestSandboxSpec_OnlyTheTwoNiceLevels(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	spec := sandboxSpec{InputDir: t.TempDir(), MemoryLimit: toolMemoryLimit, CPUSeconds: 60}
	for _, nice := range []int{toolNice, lookupNice} {
		spec.Nice = nice
		assert.NoError(t, spec.validate(), "nice %d", nice)
	}
	for _, nice := range []int{-20, -1, 0, 1, 9, 11, 18, 20} {
		spec.Nice = nice
		assert.ErrorContains(t, spec.validate(), "nice level", "nice %d", nice)
	}
}
