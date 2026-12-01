//go:build linux

package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// V3 step 3, where the sandbox runs: a video job's temp directory, made
// where production makes it (the OS's temp directory, videoTempRoot "")
// and where tests make it, passes the sandbox's input-directory guard
// (inputDirSafe, as newSandboxSpec asks it) while it holds the download
// alone, mode 0700; the guard refuses it once it holds anything else.
func TestVideoJobDir_PassesTheSandboxGuardWhileItHoldsTheDownloadAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, root := range map[string]string{"the OS's temp directory": "", "a test's": t.TempDir()} {
		t.Run(name, func(t *testing.T) {
			prev := videoTempRoot
			videoTempRoot = root
			t.Cleanup(func() { videoTempRoot = prev })
			install := fmt.Sprintf("test%d", time.Now().UnixNano()) // an install of the test's own
			dir, err := newVideoJobDir(install)
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(videoJobsParent(install)) })
			assert.Equal(t, videoJobsParent(install), filepath.Dir(dir), "in the install's video jobs' directory")
			info, err := os.Stat(dir)
			require.NoError(t, err)
			assert.Equal(t, fs.FileMode(0o700), info.Mode().Perm())
			require.NoError(t, os.WriteFile(filepath.Join(dir, videoDownloadName), []byte("video"), videoFileMode))

			assert.NoError(t, inputDirSafe(dir), "the guard lets the tools read it")

			require.NoError(t, os.WriteFile(filepath.Join(dir, "other"), nil, 0o600))
			assert.ErrorContains(t, inputDirSafe(dir), "holds 2 entries", "and refuses it once it holds more")
		})
	}
}

// E2, the startup check where the sandbox runs (scoped F5): a TMPDIR
// beneath the bot's own directories puts the install's video jobs'
// directory where the sandbox's input-directory guard refuses every job's
// directory. The startup check finds it and turns video off for the bot,
// with one line naming the cause, rather than letting every video be "could
// not be processed"; its own job directory is removed again.
func TestNewBot_VideoOffWhenItsJobsDirectoryIsBeneathTheBots(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	onPath(t)
	stubGate(t, func() (int, error) { return 7, nil }, reporting(sandboxReport{ABI: 7, Seccomp: true, TaskCap: true}))
	logged := captureInfo(t)
	data := t.TempDir() // the bot's data/
	prev := botPathsOf
	t.Cleanup(func() { botPathsOf = prev })
	botPathsOf = func() (botPaths, error) { return botPaths{data: data}, nil }
	tmp := filepath.Join(data, "tmp") // a TMPDIR beneath it
	require.NoError(t, os.Mkdir(tmp, 0o700))
	prevRoot := videoTempRoot
	videoTempRoot = tmp
	t.Cleanup(func() { videoTempRoot = prevRoot })

	b := videoGateBot(t, setupTestDB(t), &VideoConfig{AllowUnsandboxed: true})

	assert.False(t, b.videoOn())
	parent := videoJobsParent(b.install)
	assert.Contains(t, logged.String(), "[video_gate_bot] video: a video job's directory in "+parent+": the input directory ")
	assert.Contains(t, logged.String(), "lies beneath the bot's directory "+data+"; video watching is off")
	assert.Equal(t, 1, strings.Count(logged.String(), "video watching is off"), "one line")
	entries, err := os.ReadDir(parent)
	require.NoError(t, err)
	assert.Empty(t, entries, "the check's job directory is removed again")
}

// Scoped Task 5 r2 F4, where the sandbox runs: a relative TMPDIR beneath
// the bot's working directory is taken from the working directory by the
// startup check, as by each job's guard. The check refuses it and turns
// video off, with one line naming the cause, rather than letting it pass
// and every video be "could not be processed".
func TestNewBot_VideoOffWhenARelativeTMPDIRIsBeneathTheWorkingDirectory(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	onPath(t)
	stubGate(t, func() (int, error) { return 7, nil }, reporting(sandboxReport{ABI: 7, Seccomp: true, TaskCap: true}))
	logged := captureInfo(t)
	db := setupTestDB(t) // in the test's own temp directory, made before TMPDIR changes
	t.Chdir(t.TempDir())
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Mkdir("tmp", 0o700))
	t.Setenv("TMPDIR", "tmp")
	prevRoot := videoTempRoot
	videoTempRoot = "" // the OS's temp directory, as in production
	t.Cleanup(func() { videoTempRoot = prevRoot })
	prevGrants := unsandboxedGrants.Load()
	t.Cleanup(func() { unsandboxedGrants.Store(prevGrants) })

	b, err := NewBot(db, BotConfig{
		ID: "video_gate_bot", OwnerTelegramID: 1, TelegramToken: "test_token", MemorySize: 10,
		MessagePerHour: 5, MessagePerDay: 10, Model: "claude-haiku-4-5", Active: true, Video: &VideoConfig{},
	}, &MockClock{currentTime: time.Now()}, &MockTelegramClient{})
	require.NoError(t, err)

	assert.False(t, b.videoOn(), "video is off")
	parent := filepath.Join(wd, "tmp", "tgbot-"+b.install+"-video-jobs")
	assert.Equal(t, parent, videoJobsParent(b.install), "taken from the working directory")
	assert.Contains(t, logged.String(), "[video_gate_bot] video: a video job's directory in "+parent+": the input directory ")
	assert.Contains(t, logged.String(), "lies beneath the bot's directory "+wd+"; video watching is off")
	assert.Equal(t, 1, strings.Count(logged.String(), "video watching is off"), "one line")
}
