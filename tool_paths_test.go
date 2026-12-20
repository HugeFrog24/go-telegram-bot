package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// otherTools is a directory holding files named ffmpeg and ffprobe that are
// no program: a run of either fails.
func otherTools(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		name := tool
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("not a program\n"), 0o700)) // #nosec G306 -- executable bit for LookPath
	}
	return dir
}

// I-19 (T8 r3 blind #5, T9 blind #3, T9 r2 blind #3): the gates find
// ffmpeg's and ffprobe's paths until one finds both and keeps them, and
// those paths run from then on. After a bot's gate passed on the host's
// tools, a PATH that holds neither, or that holds other files named so,
// changes nothing: the tools' next runs (the version reads, and the
// self-test's probe and render, which a video job's are) run the files the
// gate judged, and the next bot's gate finds and judges those files too. At
// the parent each run looked PATH up again: "not found", or the other file
// ran.
func TestToolPaths_TheFilesTheGateJudgedAreTheFilesThatRun(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	onPath(t)
	unpinTools(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	accept := testAcceptedTools(t) // read on the host's PATH, before the test changes it
	block := func() *VideoConfig { return &VideoConfig{AllowUnsandboxed: true, AcceptToolVersion: accept} }
	b := videoGateBotExact(t, setupTestDB(t), block())
	require.True(t, b.videoOn(), "the gate passes on the host's tools")
	for name, path := range map[string]string{"no ffmpeg on PATH": t.TempDir(), "other files named so on PATH": otherTools(t)} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("PATH", path)
			for _, tool := range []string{"ffmpeg", "ffprobe"} {
				out, err := toolVersion(context.Background(), tool)
				require.NoError(t, err, "%s's version read", tool)
				assert.True(t, strings.HasPrefix(out, tool+" version "), "%s ran: %q", tool, out[:min(len(out), 80)])
			}
			_, err := toolSelfTest(context.Background(), "", sandboxUsable(gateSandbox()) == nil && !taskCapUnboundHere(t))
			require.NoError(t, err, "the self-test's probe and render: %q", toolStderr(err))
			again := videoGateBotExact(t, setupTestDB(t), block())
			assert.True(t, again.videoOn(), "the next bot's gate finds, and judges, the same files")
		})
	}
}
