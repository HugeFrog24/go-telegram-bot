//go:build linux

package main

import (
	"context"
	"errors"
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
			job, err := newVideoJobDir(install)
			require.NoError(t, err)
			t.Cleanup(func() { job.close(); _ = os.RemoveAll(videoJobsParent(install)) })
			dir := job.path
			assert.Equal(t, videoJobsParent(install), filepath.Dir(dir), "in the process's video jobs' directory")
			info, err := os.Stat(dir)
			require.NoError(t, err)
			assert.Equal(t, fs.FileMode(0o700), info.Mode().Perm())
			_, err = job.write([]byte("video"))
			require.NoError(t, err)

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
	parent := videoJobsParent(b.install)
	assert.True(t, strings.HasPrefix(parent, filepath.Join(wd, "tmp", "tgbot-"+b.install+"-video-jobs-")), "taken from the working directory: %s", parent)
	assert.Contains(t, logged.String(), "[video_gate_bot] video: a video job's directory in "+parent+": the input directory ")
	assert.Contains(t, logged.String(), "lies beneath the bot's directory "+wd+"; video watching is off")
	assert.Equal(t, 1, strings.Count(logged.String(), "video watching is off"), "one line")
}

// HC2-26, the startup check where the sandbox runs: a TMPDIR any user may
// write that is not sticky turns video off for the bot, with one line
// naming the cause, and nothing is made there.
func TestNewBot_VideoOffWhenItsTempDirectoryAnyUserMayWriteIsNotSticky(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	onPath(t)
	stubGate(t, func() (int, error) { return 7, nil }, reporting(sandboxReport{ABI: 7, Seccomp: true, TaskCap: true}))
	logged := captureInfo(t)
	tmp := filepath.Join(t.TempDir(), "tmp")
	require.NoError(t, os.Mkdir(tmp, 0o700))
	require.NoError(t, os.Chmod(tmp, 0o777)) // past the umask
	prevRoot := videoTempRoot
	videoTempRoot = tmp
	t.Cleanup(func() { videoTempRoot = prevRoot })

	b := videoGateBot(t, setupTestDB(t), &VideoConfig{AllowUnsandboxed: true})

	assert.False(t, b.videoOn())
	assert.Contains(t, logged.String(), "[video_gate_bot] video: the temp directory "+tmp+" is writable by every user and not sticky; video watching is off")
	assert.Equal(t, 1, strings.Count(logged.String(), "video watching is off"), "one line")
	entries, err := os.ReadDir(tmp)
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing is made there")
}

// openFDs is how many files the process holds open (/proc/self/fd).
func openFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	return len(entries)
}

// HC2-26: a video job holds its temp directory and its jobs' directory
// open (two os.Roots) from its making until its removal, and lets both go
// however it ends: at its removal, or, where every removal failed, at its
// end, the directory left to the sweep.
func TestVideoJob_LetsItsDirectorysRootsGoHoweverItEnds(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, removal := range []string{"removed", "every removal failed"} {
		t.Run(removal, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			useVideoTempRoot(t)
			_ = captureErrors(t)
			if removal != "removed" {
				prev := removeVideoJobDir
				t.Cleanup(func() { removeVideoJobDir = prev })
				removeVideoJobDir = func(*os.Root, string) error { return errors.New("simulated: the file is in use") }
			}
			job, err := b.takeVideoJob(context.Background(), chatKey(ownerChat), 80, videoPerson{id: owner.ID})
			require.NoError(t, err)
			before := openFDs(t)
			require.NoError(t, job.makeDir())
			assert.Equal(t, before+2, openFDs(t), "its own and its jobs' directory, open")
			path, err := job.writeDownload([]byte("video"))
			require.NoError(t, err)
			assert.Equal(t, before+2, openFDs(t), "the download's file is closed once written")

			job.workDone()
			if removal == "removed" {
				assert.Equal(t, before, openFDs(t), "both let go once it is removed")
				assert.NoFileExists(t, path)
			} else {
				assert.Equal(t, before+1, openFDs(t), "its jobs' directory kept, for the next try")
				assert.FileExists(t, path)
			}
			job.end()
			assert.Equal(t, before, openFDs(t), "both let go at its end")
			requireJobsFree(t, b)
		})
	}
}
