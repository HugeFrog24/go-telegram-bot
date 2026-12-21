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
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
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

	b, err := NewBot(context.Background(), db, BotConfig{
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
	assert.Contains(t, logged.String(), "[video_gate_bot] video: the temp directory "+tmp+": "+tmp+" is writable by its group or others and not sticky; video watching is off")
	assert.Equal(t, 1, strings.Count(logged.String(), "video watching is off"), "one line")
	entries, err := os.ReadDir(tmp)
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing is made there")
}

// requireRootForOwners skips a test that needs another user to own a
// directory or a link, where the test does not run as root (Docker's
// ROOT=1 runs it).
func requireRootForOwners(t *testing.T) {
	t.Helper()
	if os.Getuid() != 0 {
		t.Skip("needs root, so another user can own a directory or a link: Docker's ROOT=1 runs it")
	}
}

// chownedTo gives path, a directory or a link (not followed), to uid:gid,
// and returns it.
func chownedTo(t *testing.T, path string, uid, gid int) string {
	t.Helper()
	require.NoError(t, os.Lchown(path, uid, gid))
	return path
}

// D1 round 2's R2-2, the owners' cases, as root (the bot's user, here):
// every component of the temp directory's path, links and their targets'
// components among them, must be owned by root or the bot's user. Another
// user's sticky directory (blind review hc2d1's ZZ2), a directory of
// another user's above, a link of another user's, and a root-owned link to
// a directory of another user's are refused, naming the component and its
// owner; a sticky directory of root's its group may write (1770), and a
// path through a link of root's, are not.
func TestVideoTempRefused_OwnersOtherThanRootAndTheBotsAreRefused(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireRootForOwners(t)
	const other, group = 1001, 2000
	owned := " is owned by uid 1001, neither root nor the bot's (0)"
	for _, c := range []struct {
		name string
		make func(t *testing.T, base string) (tmp, component, why string)
	}{
		{"1777 of another user's (ZZ2)", func(t *testing.T, base string) (string, string, string) {
			tmp := chownedTo(t, tempDirOf(t, base, "tmp", 0o777|fs.ModeSticky), other, other)
			return tmp, tmp, owned
		}},
		{"1770 of root's, its group may write, sticky", func(t *testing.T, base string) (string, string, string) {
			tmp := tempDirOf(t, base, "tmp", 0o770|fs.ModeSticky)
			chownedTo(t, tmp, 0, group)
			return tmp, "", ""
		}},
		{"0700 of root's beneath a directory of another user's", func(t *testing.T, base string) (string, string, string) {
			theirs := chownedTo(t, tempDirOf(t, base, "theirs", 0o755), other, other)
			return tempDirOf(t, theirs, "tmp", 0o700), theirs, owned
		}},
		{"through a link of root's", func(t *testing.T, base string) (string, string, string) {
			tmp := tempDirOf(t, tempDirOf(t, base, "real", 0o755), "tmp", 0o700)
			return linkOf(t, tmp, filepath.Join(base, "tmp-link")), "", ""
		}},
		{"through a link of another user's", func(t *testing.T, base string) (string, string, string) {
			tmp := tempDirOf(t, tempDirOf(t, base, "real", 0o755), "tmp", 0o700)
			link := chownedTo(t, linkOf(t, tmp, filepath.Join(base, "tmp-link")), other, other)
			return link, link, owned
		}},
		{"through a link of root's to a directory of another user's", func(t *testing.T, base string) (string, string, string) {
			theirs := chownedTo(t, tempDirOf(t, base, "theirs", 0o755), other, other)
			tempDirOf(t, theirs, "tmp", 0o700)
			return linkOf(t, filepath.Join(theirs, "tmp"), filepath.Join(base, "tmp-link")), theirs, owned
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			base := t.TempDir()
			tmp, component, why := c.make(t, base)
			err := videoTempRefused(tmp)
			if component == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, "the temp directory "+tmp+": "+component+why)
		})
	}
}

// D1 round 2's R2-2, as root: blind review hc2d1's three temp directories
// whose path a local user could change (ZZ1: one of root's its group may
// write, not sticky; ZZ2: a sticky one of another user's; ZZ3: a sticky one
// of root's beneath a parent every user may write) are each refused, at
// the startup check (videoJobsReady) and at the job: before its download,
// "could not be processed", no sheet uploaded, the cause logged naming the
// component and why, nothing made there.
func TestVideoJob_TheBlindReviewsTempDirectoriesAreRefused(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireRootForOwners(t)
	const other, group = 1001, 2000
	for _, c := range []struct {
		name string
		make func(t *testing.T, base string) (tmp, component, why string)
	}{
		{"ZZ1: 0770 of root's, its group may write", func(t *testing.T, base string) (string, string, string) {
			tmp := chownedTo(t, tempDirOf(t, base, "tmp", 0o770), 0, group)
			return tmp, tmp, " is writable by its group or others and not sticky"
		}},
		{"ZZ2: 1777 of another user's", func(t *testing.T, base string) (string, string, string) {
			tmp := chownedTo(t, tempDirOf(t, base, "tmp", 0o777|fs.ModeSticky), other, other)
			return tmp, tmp, " is owned by uid 1001, neither root nor the bot's (0)"
		}},
		{"ZZ3: 1777 of root's beneath a parent every user may write", func(t *testing.T, base string) (string, string, string) {
			parent := tempDirOf(t, base, "shared", 0o777)
			return tempDirOf(t, parent, "tmp", 0o777|fs.ModeSticky), parent, " is writable by its group or others and not sticky"
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, stub, _, files := videoTurnBot(t)
			logged := captureInfo(t)
			tools := standInVideoTools(t)
			base := t.TempDir()
			require.NoError(t, os.Chmod(base, 0o755))
			tmp, component, why := c.make(t, base)
			videoTempRoot = tmp // videoTurnBot's cleanup puts it back
			asIfANewProcess(t)
			want := "the temp directory " + tmp + ": " + component + why
			assert.EqualError(t, videoJobsReady(b.install), want, "the startup check refuses it")

			files.put("v54", standInClip)
			b.handleUpdate(context.Background(), nil, privateVideo(54, "", models.Video{Duration: 5}))
			waitAllIdle(t, b)

			assert.Equal(t, []MediaNote{{TelegramMessageID: 54, Note: "[Video 0:05: not watched — could not be processed]"}},
				rowOf(t, b, chatKey(ownerChat), 54).MediaNotes)
			assert.Zero(t, files.gotten("v54"), "refused before its download")
			assert.Zero(t, tools.probes.Load(), "no tool runs")
			assert.Empty(t, stub.uploadedBodies(), "no sheet")
			assert.Contains(t, logged.String(), "not watched: its temp directory: "+want)
			entries, err := os.ReadDir(tmp)
			require.NoError(t, err)
			assert.Empty(t, entries, "nothing is made there")
		})
	}
}

// D1 round 2's R2-3 (blind review hc2d1's ZZ7): the job's directory
// swapped after the probe, by the bot's own user here (what is shown is
// what the guard does with what the tools would be given, not who may
// swap: R2-2 lets no one else), for a directory of the same name whose
// media is a link to a video outside it, as another chat's in the store
// would be. The guard (inputDirSafe) refuses the swapped-in directory
// before the later runs (the keyframe scan, the render) begin, whether or
// not Landlock runs: its refusal is what is logged, no sheet is uploaded,
// and the video "could not be processed".
func TestVideoJob_ASwappedInLinkedMediaIsRefusedBeforeTheToolsRun(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	b, stub, _, files := videoTurnBot(t)
	logged := captureInfo(t)
	_ = captureErrors(t)
	user, err := os.ReadFile(ffmpegFixture(t, mp4Args...))
	require.NoError(t, err)
	secret := filepath.Join(t.TempDir(), "video.mp4")
	require.NoError(t, os.WriteFile(secret, user, 0o600))
	evil := t.TempDir()
	var once sync.Once
	var guard, swapErr error
	var swapped string
	probe := videoProbe
	t.Cleanup(func() { videoProbe = probe })
	videoProbe = func(ctx context.Context, path, kind string) (mediaProbe, error) {
		p, err := probe(ctx, path, kind) // the real probe, of the download
		once.Do(func() {
			jobDir := filepath.Dir(path)
			jobs := filepath.Dir(jobDir)
			swapped = path
			swapErr = errors.Join(os.Mkdir(filepath.Join(evil, filepath.Base(jobDir)), 0o700),
				os.Symlink(secret, filepath.Join(evil, filepath.Base(jobDir), videoDownloadName)),
				os.Rename(jobs, jobs+".moved"), os.Symlink(evil, jobs))
			guard = inputDirSafe(jobDir)
		})
		return p, err
	}
	files.put("v93", user)
	b.getOrCreateChatMemory(chatKey(ownerChat))

	b.handleUpdate(context.Background(), nil, privateVideo(93, "what is this?", models.Video{Duration: 3}))
	waitAllIdle(t, b)

	require.NoError(t, swapErr)
	refusal := "the input directory " + filepath.Dir(swapped) + " holds " + swapped + ", a link, not a regular file"
	require.ErrorIs(t, guard, errInputDirRefused)
	assert.EqualError(t, guard, refusal, "the guard refuses the swapped-in directory")
	assert.Empty(t, stub.uploadedBodies(), "no sheet")
	assert.Equal(t, []MediaNote{{TelegramMessageID: 93, Note: "[Video 0:03, " + videoSizeMB(int64(len(user))) + " MB: not watched — could not be processed]"}},
		rowOf(t, b, chatKey(ownerChat), 93).MediaNotes)
	assert.Contains(t, logged.String(), "its sheet failed: ")
	assert.Contains(t, logged.String(), refusal, "the render refused by the guard, before it ran")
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

// A jobs' directory of the bot's own whose names cannot be read is counted
// apart from the jobs' directories that could not be removed: none of its
// own was looked at. Here the earlier jobs' directory, empty and stale, is
// removed once the sweep has opened it (openVideoJobsRoot), and Linux
// refuses to list a removed directory (ENOENT). The line, an error, counts
// it in its own clause and nothing else.
func TestSweepStaleVideoJobs_AJobsDirectoryWhoseNamesCannotBeReadIsCountedApart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, _ := videoTurnBot(t)
	logged := captureErrors(t)
	counted := captureInfo(t)
	asIfANewProcess(t)
	earlier := filepath.Join(videoTempRoot, jobsDirName(b.install)+"-earlier")
	require.NoError(t, os.Mkdir(earlier, 0o700))
	old := time.Now().Add(-2 * staleVideoJobAge)
	require.NoError(t, os.Chtimes(earlier, old, old))
	removed := 0
	prev := openVideoJobsRoot
	t.Cleanup(func() { openVideoJobsRoot = prev })
	openVideoJobsRoot = func(name string) (*os.Root, error) {
		dir, err := prev(name)
		if err == nil && name == earlier {
			if err = os.Remove(name); err != nil {
				_ = dir.Close()
				return nil, err
			}
			removed++
		}
		return dir, err
	}

	b.sweepStaleVideoJobs()

	require.Equal(t, 1, removed, "the earlier jobs' directory, removed once opened")
	assert.Contains(t, logged.String(), "video sweep: 0 stale video job directories removed, 0 could not be; "+
		"0 earlier video jobs' directories removed, 0 could not be; 0 names not the bot's own, not swept; 0 of the bot's own changed as they were opened, not swept; "+
		"1 of the bot's own whose names could not be read, not swept\n", "counted apart, an error")
	assert.NotContains(t, counted.String(), "video sweep:", "one line, an error")
}
