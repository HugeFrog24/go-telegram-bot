package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// toolsIn writes stand-in files for tools into a new directory, and gives
// it with each tool's path there.
func toolsIn(t *testing.T, tools ...string) (string, map[string]string) {
	t.Helper()
	dir := t.TempDir()
	paths := map[string]string{}
	for _, tool := range tools {
		name := tool
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		paths[tool] = filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(paths[tool], []byte("#!/bin/sh\nexit 0\n"), 0o700)) // #nosec G306 -- an executable stand-in
	}
	return dir, paths
}

// keptToolPaths is a copy of the gate's kept paths (pinTools), nil for none.
func keptToolPaths() map[string]string {
	toolPathsMu.Lock()
	defer toolPathsMu.Unlock()
	if toolPaths == nil {
		return nil
	}
	kept := map[string]string{}
	for tool, p := range toolPaths {
		kept[tool] = p
	}
	return kept
}

// I-19: the paths the gate keeps are lookupTool's, with its refusals: a
// tool found relative to the working directory (exec.ErrDot, or a relative
// result under GODEBUG=execerrdot=0) is not kept, and the gate finds no
// tools; nor is one tool kept without the other. Once both are kept, they
// are kept: a later PATH, another directory's tools or none, changes
// neither the paths runs take (toolPath) nor what the next gate finds. A
// tool no gate judges is looked up on each run, as before.
func TestToolPaths_KeptOnceWithTheLookupsRefusals(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	unpinTools(t)
	dir, paths := toolsIn(t, "ffmpeg", "ffprobe")

	t.Run("found in the working directory: ErrDot, none kept", func(t *testing.T) {
		t.Chdir(dir)
		t.Setenv("PATH", ".")
		err := pinTools()
		require.Error(t, err)
		assert.ErrorIs(t, err, exec.ErrDot)
		assert.Nil(t, keptToolPaths())
		_, err = toolPath("ffmpeg")
		assert.ErrorIs(t, err, exec.ErrDot, "a run refuses it too")
		assert.EqualError(t, videoRunnable(), "ffmpeg/ffprobe not found on PATH")
	})

	t.Run("a relative result without ErrDot: none kept", func(t *testing.T) {
		t.Chdir(dir)
		t.Setenv("PATH", ".")
		t.Setenv("GODEBUG", "execerrdot=0")
		p, err := exec.LookPath("ffmpeg")
		if err != nil {
			t.Skipf("GODEBUG=execerrdot=0 is not in effect here: %v", err)
		}
		require.False(t, filepath.IsAbs(p), "LookPath gives a relative path, with no error")
		err = pinTools()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "resolves to the relative path")
		assert.Nil(t, keptToolPaths())
		assert.EqualError(t, videoRunnable(), "ffmpeg/ffprobe not found on PATH")
	})

	t.Run("ffmpeg without ffprobe: neither kept", func(t *testing.T) {
		alone, _ := toolsIn(t, "ffmpeg")
		t.Setenv("PATH", alone)
		err := pinTools()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ffprobe not found")
		assert.Nil(t, keptToolPaths())
		assert.EqualError(t, videoRunnable(), "ffmpeg/ffprobe not found on PATH")
	})

	t.Run("both found: kept, whatever PATH holds later", func(t *testing.T) {
		t.Setenv("PATH", dir)
		require.NoError(t, videoRunnable())
		assert.Equal(t, paths, keptToolPaths())
		other, _ := toolsIn(t, "ffmpeg", "ffprobe", "sh-tool")
		for _, path := range []string{other, ""} {
			t.Setenv("PATH", path)
			require.NoError(t, videoRunnable(), "PATH %q: the next gate finds the kept files", path)
			assert.Equal(t, paths, keptToolPaths(), "PATH %q", path)
			for tool, want := range paths {
				got, err := toolPath(tool)
				require.NoError(t, err)
				assert.Equal(t, want, got, "PATH %q: %s runs the kept file", path, tool)
			}
		}
		t.Setenv("PATH", other)
		got, err := toolPath("sh-tool")
		require.NoError(t, err)
		assert.Equal(t, other, filepath.Dir(got), "a tool no gate judges: looked up on its run")
		t.Setenv("PATH", "")
		_, err = toolPath("sh-tool")
		assert.True(t, errors.Is(err, exec.ErrNotFound), "%v", err)
	})
}
