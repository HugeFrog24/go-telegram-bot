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

// HC2-26, D1 round 2's R2-2: on Unix, a temp directory on whose path a
// user other than root and the bot's could change what the path names is
// refused: every component, from / to the temp directory itself, owned by
// root or the bot's user, and one its group or others may write, sticky.
// The jobs' directory is not made there (videoJobsDir), the startup check
// refuses it too (videoJobsReady), and the refusal names the component and
// why. A link is followed, its target's every component judged: a link to
// one refused is refused, a link to a sticky one, or a relative one through
// "..", is not. A sticky one (1777, as /tmp) and the user's own (0700)
// are not refused; one its group may write (0770, blind review hc2d1's ZZ1)
// and one beneath a parent its group or others may write (ZZ3) are. The
// owners' cases (another user's sticky one, ZZ2; a link of another
// user's) need root: video_linux_test.go.
func TestVideoJobsDir_RefusesATempPathItsGroupOrOthersCouldChange(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const writable = " is writable by its group or others and not sticky"
	for _, c := range []struct {
		name string
		// make makes the case's directories in base and returns the temp
		// directory's path, and the component refused ("" for none) and why.
		make func(t *testing.T, base string) (tmp, component, why string)
	}{
		{"0700", func(t *testing.T, base string) (string, string, string) {
			return tempDirOf(t, base, "tmp", 0o700), "", ""
		}},
		{"1777", func(t *testing.T, base string) (string, string, string) {
			return tempDirOf(t, base, "tmp", 0o777|fs.ModeSticky), "", ""
		}},
		{"1770, its group may write, sticky", func(t *testing.T, base string) (string, string, string) {
			return tempDirOf(t, base, "tmp", 0o770|fs.ModeSticky), "", ""
		}},
		{"0777", func(t *testing.T, base string) (string, string, string) {
			tmp := tempDirOf(t, base, "tmp", 0o777)
			return tmp, tmp, writable
		}},
		{"0770, its group may write, not sticky (ZZ1)", func(t *testing.T, base string) (string, string, string) {
			tmp := tempDirOf(t, base, "tmp", 0o770)
			return tmp, tmp, writable
		}},
		{"0707, others may write, not sticky", func(t *testing.T, base string) (string, string, string) {
			tmp := tempDirOf(t, base, "tmp", 0o707)
			return tmp, tmp, writable
		}},
		{"0700 beneath a parent its group may write", func(t *testing.T, base string) (string, string, string) {
			parent := tempDirOf(t, base, "shared", 0o770)
			return tempDirOf(t, parent, "tmp", 0o700), parent, writable
		}},
		{"1777 beneath a parent every user may write (ZZ3)", func(t *testing.T, base string) (string, string, string) {
			parent := tempDirOf(t, base, "shared", 0o777)
			return tempDirOf(t, parent, "tmp", 0o777|fs.ModeSticky), parent, writable
		}},
		{"a link to one of 1777 (as macOS's /tmp)", func(t *testing.T, base string) (string, string, string) {
			return linkOf(t, tempDirOf(t, base, "tmp", 0o777|fs.ModeSticky), filepath.Join(base, "tmp-link")), "", ""
		}},
		{"a link to one of 0777", func(t *testing.T, base string) (string, string, string) {
			tmp := tempDirOf(t, base, "tmp", 0o777)
			return linkOf(t, tmp, filepath.Join(base, "tmp-link")), tmp, writable
		}},
		{"a link to one of 0700 beneath a parent every user may write", func(t *testing.T, base string) (string, string, string) {
			parent := tempDirOf(t, base, "shared", 0o777)
			return linkOf(t, tempDirOf(t, parent, "tmp", 0o700), filepath.Join(base, "tmp-link")), parent, writable
		}},
		{"a relative link through \"..\"", func(t *testing.T, base string) (string, string, string) {
			tempDirOf(t, tempDirOf(t, base, "real", 0o755), "tmp", 0o700)
			links := tempDirOf(t, base, "links", 0o755)
			return linkOf(t, "../real/tmp", filepath.Join(links, "tmp-link")), "", ""
		}},
		{"a relative link through \"..\" to one of 0770", func(t *testing.T, base string) (string, string, string) {
			tmp := tempDirOf(t, tempDirOf(t, base, "real", 0o755), "tmp", 0o770)
			links := tempDirOf(t, base, "links", 0o755)
			return linkOf(t, "../real/tmp", filepath.Join(links, "tmp-link")), tmp, writable
		}},
		{"a file", func(t *testing.T, base string) (string, string, string) {
			tmp := filepath.Join(base, "tmp")
			require.NoError(t, os.WriteFile(tmp, nil, 0o600))
			return tmp, tmp, " is not a directory"
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			base := t.TempDir()
			tmp, component, why := c.make(t, base)
			prev := videoTempRoot
			videoTempRoot = tmp
			t.Cleanup(func() { videoTempRoot = prev })
			asIfANewProcess(t)

			refusal := videoTempRefused(tmp)
			_, _, err := videoJobsDir("0123456789abcdef")
			readyErr := videoJobsReady("0123456789abcdef")
			if component == "" {
				assert.NoError(t, refusal)
				assert.NoError(t, err)
				assert.NoError(t, readyErr)
				return
			}
			want := "the temp directory " + tmp + ": " + component + why
			assert.EqualError(t, refusal, want)
			assert.EqualError(t, err, want)
			assert.EqualError(t, readyErr, want)
			if info, err := os.Stat(tmp); err == nil && info.IsDir() {
				entries, err := os.ReadDir(tmp)
				require.NoError(t, err)
				assert.Empty(t, entries, "nothing is made in it")
			}
		})
	}
}

// tempDirOf makes the directory name in parent, of mode mode (past the
// umask), and returns its path.
func tempDirOf(t *testing.T, parent, name string, mode fs.FileMode) string {
	t.Helper()
	dir := filepath.Join(parent, name)
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.Chmod(dir, mode))
	return dir
}

// linkOf makes a symbolic link at link to target, and returns link.
func linkOf(t *testing.T, target, link string) string {
	t.Helper()
	require.NoError(t, os.Symlink(target, link))
	return link
}

// HC2-26, D1 round 2's R2-2: a temp directory's path reached through a
// chain of links is walked through each of them up to 40 (videoTempLinks,
// Linux's own bound): 40 are followed, the 41st refused, as a loop is
// (TestVideoTempRefused_ALinkLoopIsRefused).
func TestVideoTempRefused_FollowsLinksUpTo40(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	base := t.TempDir()
	tempDirOf(t, base, "tmp", 0o700)
	prev := "tmp"
	for i := 1; i <= videoTempLinks+1; i++ {
		name := fmt.Sprintf("link%02d", i)
		linkOf(t, prev, filepath.Join(base, name)) // each relative, to the one before
		prev = name
	}
	assert.NoError(t, videoTempRefused(filepath.Join(base, "link40")), "40 links followed")
	link41 := filepath.Join(base, "link41")
	assert.EqualError(t, videoTempRefused(link41),
		"the temp directory "+link41+": "+filepath.Join(base, "link01")+": more than 40 links")
}

// HC2-26, D1 round 2's R2-2: a temp directory's path through a loop of
// links is refused once it followed 40 of them, not walked forever.
func TestVideoTempRefused_ALinkLoopIsRefused(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	base := t.TempDir()
	linkOf(t, filepath.Join(base, "b"), filepath.Join(base, "a"))
	linkOf(t, "a", filepath.Join(base, "b"))
	tmp := filepath.Join(base, "a", "tmp")
	err := videoTempRefused(tmp)
	assert.ErrorContains(t, err, "the temp directory "+tmp+": ")
	assert.ErrorContains(t, err, ": more than 40 links")
}

// HC2-26: a video job whose temp directory any user may write, not sticky,
// is refused before its download, "could not be processed", the cause
// logged, naming the component and why (R2-2), and nothing is made there.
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
	assert.Contains(t, logged.String(), "not watched: its temp directory: the temp directory "+videoTempRoot+": "+videoTempRoot+" is writable by its group or others and not sticky")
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
	logged := captureInfo(t)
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
	assert.Contains(t, logged.String(), fmt.Sprintf("video sweep: 0 stale video job directories removed, 0 could not be; 0 earlier video jobs' directories removed, 0 could not be; %d names not the bot's own, not swept; 0 of the bot's own changed as they were opened, not swept", refused))
	assert.Empty(t, errs.String(), "names not the bot's own are logged as information (R2-5)")
	assert.NotContains(t, logged.String(), "tgbot-", "counts only, never a name")
}
