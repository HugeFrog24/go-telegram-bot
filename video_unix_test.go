//go:build unix

package main

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// E2 on Unix: the install's video jobs' directory must be a real
// directory, owned by the bot's user, of mode 0700; a link, a file, another
// user's directory, one of any other mode, or one whose owner cannot be
// read is refused.
func TestOwnVideoJobsDir_OnUnix(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	uid := uint32(os.Getuid()) // #nosec G115 -- a test's own uid
	own := &syscall.Stat_t{Uid: uid}
	assert.NoError(t, ownVideoJobsDir(fakeFileInfo{fs.ModeDir | 0o700, own}))
	assert.ErrorContains(t, ownVideoJobsDir(fakeFileInfo{fs.ModeDir | 0o700, &syscall.Stat_t{Uid: uid + 1}}), "owned by uid")
	assert.ErrorContains(t, ownVideoJobsDir(fakeFileInfo{fs.ModeDir | 0o750, own}), "of mode 0750, not 0700")
	assert.ErrorContains(t, ownVideoJobsDir(fakeFileInfo{fs.ModeDir | 0o777, own}), "of mode 0777, not 0700")
	assert.ErrorContains(t, ownVideoJobsDir(fakeFileInfo{fs.ModeSymlink | 0o777, own}), "not a directory but a link or a file")
	assert.ErrorContains(t, ownVideoJobsDir(fakeFileInfo{0o700, own}), "not a directory but a link or a file")
	assert.ErrorContains(t, ownVideoJobsDir(fakeFileInfo{fs.ModeDir | 0o700, nil}), "its owner cannot be read")

	dir := t.TempDir()
	assert.NoError(t, os.Chmod(dir, 0o700))
	info, err := os.Lstat(dir)
	assert.NoError(t, err)
	assert.NoError(t, ownVideoJobsDir(info), "a real directory of the bot's own")
}

// HC2-26 (blind Task 5 r2 M5's option): on Unix, a temp directory any user
// may write that is not sticky is refused, as one where anyone could
// rename or replace what the bot makes in it: the jobs' directory is not
// made there (videoJobsDir), and the startup check refuses it too
// (videoJobsReady). A link is followed, and what it leads to judged: a
// link to one is refused, a link to a sticky one is not. A sticky one
// (1777, as /tmp), the user's own (0700) and one its group may write
// (0770) are not refused.
func TestVideoJobsDir_RefusesATempDirectoryAnyUserMayWriteUnlessSticky(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name    string
		mode    fs.FileMode
		link    bool
		refused bool
	}{
		{"0777", 0o777, false, true},
		{"a link to one of 0777", 0o777, true, true},
		{"1777", 0o777 | fs.ModeSticky, false, false},
		{"a link to one of 1777 (as macOS's /tmp)", 0o777 | fs.ModeSticky, true, false},
		{"0700", 0o700, false, false},
		{"0770", 0o770, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			tmp := filepath.Join(t.TempDir(), "tmp")
			require.NoError(t, os.Mkdir(tmp, 0o700))
			require.NoError(t, os.Chmod(tmp, c.mode)) // past the umask
			root := tmp
			if c.link {
				root = filepath.Join(t.TempDir(), "tmp-link")
				require.NoError(t, os.Symlink(tmp, root))
			}
			prev := videoTempRoot
			videoTempRoot = root
			t.Cleanup(func() { videoTempRoot = prev })
			asIfANewProcess(t)

			_, _, err := videoJobsDir("0123456789abcdef")
			readyErr := videoJobsReady("0123456789abcdef")
			if !c.refused {
				assert.NoError(t, err)
				assert.NoError(t, readyErr)
				return
			}
			assert.ErrorContains(t, err, "the temp directory "+root+" is writable by every user and not sticky")
			assert.ErrorContains(t, readyErr, "is writable by every user and not sticky")
			entries, err := os.ReadDir(tmp)
			require.NoError(t, err)
			assert.Empty(t, entries, "nothing is made in it")
		})
	}
}

// HC2-26: a video job whose temp directory any user may write, not sticky,
// is refused before its download, "could not be processed", the cause
// logged, and nothing is made there.
func TestVideoJob_ARefusedTempDirectoryIsCouldNotBeProcessed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	logged := captureInfo(t)
	standInVideoTools(t)
	require.NoError(t, os.Chmod(videoTempRoot, 0o777))
	files.put("v53", standInClip)
	b.handleUpdate(context.Background(), nil, privateVideo(53, "", models.Video{Duration: 5}))
	waitAllIdle(t, b)

	assert.Equal(t, []MediaNote{{TelegramMessageID: 53, Note: "[Video 0:05: not watched — could not be processed]"}},
		rowOf(t, b, chatKey(ownerChat), 53).MediaNotes)
	assert.Zero(t, files.gotten("v53"), "refused before its download")
	assert.Contains(t, logged.String(), "not watched: its temp directory: the temp directory "+videoTempRoot+" is writable by every user and not sticky")
	entries, err := os.ReadDir(videoTempRoot)
	require.NoError(t, err)
	assert.Empty(t, entries)
	assert.Len(t, stub.requestBetas(), 1, "the note is answered")
	requireJobsFree(t, b)
}

// HC2-26, the sweep on Unix: a video jobs' directory of the install's name
// that is not of mode 0700, or not the bot's user's, is no directory of
// the bot's own: nothing in it is swept, it stays, and it is counted, never
// named. Another user's is made where the test runs as root (Docker's
// uid-1001 probe: a directory owned by uid 1001); elsewhere only the
// mode's case runs.
func TestSweepStaleVideoJobs_LeavesOneOfAnotherModeOrUser(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, _ := videoTurnBot(t)
	root := videoTempRoot
	errs := captureErrors(t)
	_ = captureInfo(t)
	name := jobsDirName(b.install)
	old := time.Now().Add(-2 * staleVideoJobAge)
	open := filepath.Join(root, name+"-0755")
	openJob := staleDir(t, filepath.Join(open, "video-job-a"))
	require.NoError(t, os.Chmod(open, 0o755))
	require.NoError(t, os.Chtimes(open, old, old))
	refused := 1
	foreign, foreignJob := "", ""
	if os.Getuid() == 0 {
		foreign = filepath.Join(root, name+"-1001")
		foreignJob = staleDir(t, filepath.Join(foreign, "video-job-b"))
		for _, p := range []string{foreign, filepath.Dir(foreignJob), foreignJob} {
			require.NoError(t, os.Lchown(p, 1001, 1001))
		}
		require.NoError(t, os.Chmod(foreign, 0o700))
		require.NoError(t, os.Chtimes(foreign, old, old))
		refused = 2
	} else {
		t.Log("not root: no directory of another user's can be made here; the mode's case alone runs")
	}

	b.sweepStaleVideoJobs()

	assert.FileExists(t, openJob, "nothing in one of mode 0755 is swept")
	assert.DirExists(t, open, "and it stays")
	if foreign != "" {
		assert.FileExists(t, foreignJob, "nothing in another user's is swept")
		assert.DirExists(t, foreign, "and it stays")
	}
	assert.Contains(t, errs.String(), fmt.Sprintf("video sweep: 0 stale video job directories removed, 0 could not be; 0 earlier video jobs' directories removed, 0 could not be; %d not the bot's own, or changed as they were opened, not swept", refused))
	assert.NotContains(t, errs.String(), "tgbot-", "counts only, never a name")
}
