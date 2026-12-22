//go:build unix

package main

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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
			base := resolvedDir(t, t.TempDir())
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

// resolvedDir returns dir with every link in its path resolved, for a test
// that counts links or names what lies in dir: t.TempDir()'s path goes
// through a link where TMPDIR's does (macOS's /var, by default).
func resolvedDir(t *testing.T, dir string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	return resolved
}

// HC2-26, D1 round 2's R2-2: a temp directory's path reached through a
// chain of links is walked through each of them up to 40 (videoTempLinks,
// Linux's own bound): 40 are followed, the 41st refused, as a loop is
// (TestVideoTempRefused_ALinkLoopIsRefused).
func TestVideoTempRefused_FollowsLinksUpTo40(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	base := resolvedDir(t, t.TempDir())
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
	base := resolvedDir(t, t.TempDir())
	linkOf(t, filepath.Join(base, "b"), filepath.Join(base, "a"))
	linkOf(t, "a", filepath.Join(base, "b"))
	tmp := filepath.Join(base, "a", "tmp")
	err := videoTempRefused(tmp)
	assert.ErrorContains(t, err, "the temp directory "+tmp+": ")
	assert.ErrorContains(t, err, ": more than 40 links")
}

// walkWritable ends the walk's refusal of a directory its group or others
// may write that is not sticky (videoTempComponentRefused).
const walkWritable = " is writable by its group or others and not sticky"

// D1 round 3's R3-1 (the scoped re-check's SR1): a 0700 directory of the
// bot's beneath a sticky directory every user may write is accepted (as a
// TMPDIR beneath /tmp is). The chain is the test's own, made beneath a
// directory whose path is accepted (acceptedTempBase), so a TMPDIR the walk
// refuses does not decide it.
func TestVideoTempRefused_ADirectoryBeneathAStickyOneOthersMayWriteIsAccepted(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	base := acceptedTempBase(t)
	shared := tempDirOf(t, base, "shared", 0o777|fs.ModeSticky)
	tmp := tempDirOf(t, shared, "tmp", 0o700)
	assert.NoError(t, videoTempRefused(tmp), "0700 beneath 1777: accepted")
}

// acceptedTempBase returns a new directory of the test's own (t.TempDir()'s
// is 0777 less the umask; one os.MkdirTemp makes, 0700), whose path
// videoTempRefused accepts: t.TempDir() when its path, beneath
// os.TempDir(), is; else one made beneath the first of /tmp, /var/tmp and
// /dev/shm whose path is. Only a refusal the rule itself gives
// (tempPathRuleRefuses) moves on to the next: a path the rule accepts and
// the walk refuses fails the test. The walk starts at /, which no test can
// make, so with every one refused the test is skipped, each one's refusal
// named.
func acceptedTempBase(t *testing.T) string {
	t.Helper()
	var refusals []string
	accepted := func(base string) bool {
		err := videoTempRefused(base)
		if err == nil {
			return true
		}
		if why := tempPathRuleRefuses(base); why == "" {
			t.Fatalf("the walk refuses %s, which the rule accepts: %v", base, err)
		}
		refusals = append(refusals, err.Error())
		return false
	}
	if base := t.TempDir(); accepted(base) {
		return base
	}
	for _, dir := range []string{"/tmp", "/var/tmp", "/dev/shm"} {
		base, err := os.MkdirTemp(dir, "video-temp-")
		if err != nil {
			refusals = append(refusals, err.Error())
			continue
		}
		t.Cleanup(func() { assert.NoError(t, os.RemoveAll(base)) })
		if accepted(base) {
			t.Logf("t.TempDir() is refused (%s): the test's directories lie beneath %s", refusals[0], dir)
			return base
		}
	}
	t.Skipf("no directory here whose path the walk accepts to make the test's beneath: %s", strings.Join(refusals, "; "))
	return ""
}

// tempPathRuleRefuses is the walk's rule (videoTempRefused) written apart
// from the walk, for a test's choice of where to make its directories: why
// path, an absolute one, is refused, or "" if it is not. It looks the path
// up as the kernel does, a link at a time, a relative target from the
// link's directory, and judges each component it crosses: each must be
// root's or the user's, and each but a link a directory its group and
// others may not write, unless it is sticky; so the directories a link
// lies in, and those its target names, are judged as the rest are. More
// than 40 links, Linux's own bound, a loop among them, is a refusal.
func tempPathRuleRefuses(path string) string {
	const maxLinks = 40
	if !filepath.IsAbs(path) {
		return path + " is not absolute"
	}
	judge := func(p string) (link bool, why string) {
		info, err := os.Lstat(p)
		if err != nil {
			return false, err.Error()
		}
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || (st.Uid != 0 && int64(st.Uid) != int64(os.Getuid())) {
			return false, p + " is neither root's nor the user's"
		}
		mode := info.Mode()
		if mode&fs.ModeSymlink != 0 {
			return true, ""
		}
		if !mode.IsDir() || (mode&0o022 != 0 && mode&fs.ModeSticky == 0) {
			return false, p + " is not a directory, or others may write it and it is not sticky"
		}
		return false, ""
	}
	links := 0
	// lookup looks rel up from dir, a directory judged already (no link),
	// and returns the directory it names, or why it is refused.
	var lookup func(dir, rel string) (string, string)
	lookup = func(dir, rel string) (string, string) {
		for _, name := range strings.Split(rel, "/") {
			switch name {
			case "", ".":
				continue
			case "..":
				dir = filepath.Dir(dir)
				continue
			}
			p := filepath.Join(dir, name)
			link, why := judge(p)
			switch {
			case why != "":
				return "", why
			case !link:
				dir = p
				continue
			}
			if links++; links > maxLinks {
				return "", p + ": more than 40 links"
			}
			target, err := os.Readlink(p)
			if err != nil {
				return "", err.Error()
			}
			if filepath.IsAbs(target) {
				dir = "/"
			}
			if dir, why = lookup(dir, target); why != "" {
				return "", why
			}
		}
		return dir, ""
	}
	if _, why := judge("/"); why != "" {
		return why
	}
	_, why := lookup("/", path)
	return why
}

// tempPathRuleRefuses, the rule read apart from the walk, judges as the
// walk does along links: a directory a link lies in that its group or
// others may write and that is not sticky refuses the path, however fine
// the link's target, and so does one only the middle link of a chain lies
// in; the rest of a path after a link is judged in the link's target; a
// chain of 40 links is followed, and one of 41, or a loop, refused; a
// chain through the test's own directories, a relative link through ".."
// among it, is accepted. As root a link of another user's is refused too.
// Both judge each path, and agree.
func TestTempPathRuleRefuses_JudgesWhatTheWalkDoesAlongLinks(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	base := resolvedDir(t, acceptedTempBase(t))
	open := tempDirOf(t, base, "open", 0o777)
	fine := tempDirOf(t, base, "real", 0o700)
	mine := tempDirOf(t, base, "mine", 0o700)
	inOpen := linkOf(t, fine, filepath.Join(open, "link"))
	chained := linkOf(t, inOpen, filepath.Join(mine, "first"))
	linkOf(t, filepath.Join(mine, "loop-b"), filepath.Join(mine, "loop-a"))
	linkOf(t, "loop-a", filepath.Join(mine, "loop-b"))
	prev := "../real"
	for i := 1; i <= videoTempLinks+1; i++ {
		name := fmt.Sprintf("link%02d", i)
		linkOf(t, prev, filepath.Join(mine, name)) // each relative, to the one before
		prev = name
	}
	mid := linkOf(t, fine, filepath.Join(mine, "mid"))
	shared := tempDirOf(t, fine, "shared", 0o777)
	tempDirOf(t, fine, "own", 0o700)
	cases := []struct{ path, refused string }{
		{inOpen, open + " is"},
		{filepath.Join(mid, "shared"), shared + " is"},
		{filepath.Join(mid, "own"), ""},
		{chained, open + " is"},
		{filepath.Join(mine, "loop-a", "tmp"), ": more than 40 links"},
		{filepath.Join(mine, "link40"), ""},
		{filepath.Join(mine, "link41"), ": more than 40 links"},
		{linkOf(t, "../real", filepath.Join(mine, "rel")), ""},
	}
	if os.Getuid() == 0 {
		theirs := linkOf(t, fine, filepath.Join(mine, "theirs"))
		require.NoError(t, os.Lchown(theirs, 1, 1))
		cases = append(cases, struct{ path, refused string }{theirs, theirs + " is"})
	}
	for _, c := range cases {
		why, walk := tempPathRuleRefuses(c.path), videoTempRefused(c.path)
		if c.refused == "" {
			assert.Empty(t, why, "%s: the rule accepts it", c.path)
			assert.NoError(t, walk, "%s: the walk accepts it", c.path)
			continue
		}
		assert.Contains(t, why, c.refused, "%s: the rule refuses it", c.path)
		assert.ErrorContains(t, walk, c.refused, "%s: the walk refuses it", c.path)
	}
}

// D1 round 3's R3-1 (SR2): a link in the middle of the path (macOS's /var
// -> private/var shape): the rest of the path, after the link's target, is
// checked too, the link relative or absolute; the kernel resolves the path
// to the directory checked.
func TestVideoTempRefused_ALinkMidPathHasTheRestOfThePathChecked(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name           string
		folders, leaf  fs.FileMode
		absolute       bool
		refusedFolders bool
		refusedLeaf    bool
	}{
		{"relative link, all fine", 0o755, 0o700, false, false, false},
		{"relative link, a 0777 directory after the link", 0o777, 0o700, false, true, false},
		{"relative link, a 0770 leaf after the link", 0o755, 0o770, false, false, true},
		{"absolute link, a 0777 directory after the link", 0o777, 0o700, true, true, false},
		{"absolute link, all fine", 0o755, 0o700, true, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			base := resolvedDir(t, t.TempDir())
			pv := tempDirOf(t, tempDirOf(t, base, "private", 0o755), "var", 0o755)
			folders := tempDirOf(t, pv, "folders", c.folders)
			leaf := tempDirOf(t, tempDirOf(t, folders, "xx", 0o755), "T", c.leaf)
			target := "private/var"
			if c.absolute {
				target = pv
			}
			linkOf(t, target, filepath.Join(base, "var"))
			tmp := filepath.Join(base, "var", "folders", "xx", "T")
			a, err := os.Stat(tmp)
			require.NoError(t, err)
			b, err := os.Stat(leaf)
			require.NoError(t, err)
			require.True(t, os.SameFile(a, b), "the kernel resolves the path to the leaf")
			err = videoTempRefused(tmp)
			switch {
			case c.refusedFolders:
				assert.EqualError(t, err, "the temp directory "+tmp+": "+folders+walkWritable)
			case c.refusedLeaf:
				assert.EqualError(t, err, "the temp directory "+tmp+": "+leaf+walkWritable)
			default:
				assert.NoError(t, err)
			}
		})
	}
}

// D1 round 3's R3-1 (SR3): ".." after a link inside a link's target goes
// to the parent of the directory the link resolved to, as the kernel does,
// not the lexical one. base/l2 -> "l1/../x", base/l1 -> "real/sub": the
// kernel's base/l2 is base/real/x, not base/x.
func TestVideoTempRefused_DotDotAfterALinkInATargetIsPhysical(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name          string
		physical, lex fs.FileMode
		refused       bool
	}{
		{"the physical directory 0770, the lexical one 0700: refused", 0o770, 0o700, true},
		{"the physical directory 0700, the lexical one 0770: accepted", 0o700, 0o770, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			base := resolvedDir(t, t.TempDir())
			real := tempDirOf(t, base, "real", 0o755)
			tempDirOf(t, real, "sub", 0o755)
			physical := tempDirOf(t, real, "x", c.physical)
			tempDirOf(t, base, "x", c.lex)
			linkOf(t, "real/sub", filepath.Join(base, "l1"))
			tmp := linkOf(t, "l1/../x", filepath.Join(base, "l2"))
			a, err := os.Stat(tmp)
			require.NoError(t, err)
			b, err := os.Stat(physical)
			require.NoError(t, err)
			require.True(t, os.SameFile(a, b), "the kernel resolves base/l2 to base/real/x")
			err = videoTempRefused(tmp)
			if c.refused {
				assert.EqualError(t, err, "the temp directory "+tmp+": "+physical+walkWritable)
				return
			}
			assert.NoError(t, err)
		})
	}
}

// D1 round 3's R3-1 (SR4): ".." at / stays at /, as the kernel's does: a
// relative link that climbs past / and comes down again to the real
// directory.
func TestVideoTempRefused_DotDotPastTheRootStaysThere(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, mode := range []fs.FileMode{0o700, 0o770} {
		base := resolvedDir(t, t.TempDir())
		real := tempDirOf(t, base, "real-"+mode.String(), mode)
		target := strings.Repeat("../", 64) + strings.TrimPrefix(real, "/")
		tmp := linkOf(t, target, filepath.Join(base, "up"))
		a, err := os.Stat(tmp)
		require.NoError(t, err)
		b, err := os.Stat(real)
		require.NoError(t, err)
		require.True(t, os.SameFile(a, b))
		err = videoTempRefused(tmp)
		if mode == 0o700 {
			assert.NoError(t, err)
		} else {
			assert.EqualError(t, err, "the temp directory "+tmp+": "+real+walkWritable)
		}
	}
}

// D1 round 3's R3-1 (SR5): a relative path is refused (videoJobsTemp makes
// the path absolute first, so this guard is defensive only).
func TestVideoTempRefused_ARelativePathIsRefused(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assert.EqualError(t, videoTempRefused("relative/tmp"), "the temp directory relative/tmp: not an absolute path")
}

// D1 round 3's R3-1 (SR6): a link to a file, and a missing temp directory,
// are refused, naming the path (the second's message is the os.Lstat's).
func TestVideoTempRefused_ALinkToAFileAndAMissingDirectoryAreRefused(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	base := resolvedDir(t, t.TempDir())
	file := filepath.Join(base, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	link := linkOf(t, file, filepath.Join(base, "link"))
	assert.EqualError(t, videoTempRefused(link), "the temp directory "+link+": "+file+" is not a directory")
	missing := filepath.Join(base, "missing")
	err := videoTempRefused(missing)
	assert.ErrorIs(t, err, fs.ErrNotExist)
	t.Logf("a missing temp directory: %v", err)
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

// A FIFO put in place of a jobs' directory of the bot's own between the
// sweep's check of it (os.Lstat) and its open is refused at once
// (openVideoJobsRoot), never opened: opening a FIFO blocks until something
// opens it to write, and the sweep, with every job it would sweep after,
// would wait as long. The directory checked is not at its path as it is
// opened, so it is counted as one that changed as it was opened, the line
// an error, and nothing in the directory moved away is swept.
func TestSweepStaleVideoJobs_AFIFOInAJobsDirectorysPlaceAtTheOpenIsRefusedAtOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, _ := videoTurnBot(t)
	logged := captureErrors(t)
	counted := captureInfo(t)
	asIfANewProcess(t)
	earlier := filepath.Join(videoTempRoot, jobsDirName(b.install)+"-earlier")
	staleDir(t, filepath.Join(earlier, "video-job-kept"))
	old := time.Now().Add(-2 * staleVideoJobAge)
	require.NoError(t, os.Chmod(earlier, 0o700))
	require.NoError(t, os.Chtimes(earlier, old, old))
	moved := filepath.Join(t.TempDir(), "moved")
	tried, swapped := false, error(nil)
	prev := openVideoJobsRoot
	t.Cleanup(func() { openVideoJobsRoot = prev })
	openVideoJobsRoot = func(name string) (*os.Root, error) {
		if name == earlier && !tried {
			tried = true
			if swapped = os.Rename(earlier, moved); swapped == nil {
				swapped = syscall.Mkfifo(earlier, 0o600)
			}
		}
		return prev(name)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		b.sweepStaleVideoJobs()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		if w, err := os.OpenFile(earlier, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil { // a writer, so the open returns
			_ = w.Close()
		}
		<-done
		t.Fatal("the sweep blocked opening the FIFO in the jobs' directory's place")
	}

	require.True(t, tried, "the earlier jobs' directory was opened")
	require.NoError(t, swapped, "the FIFO put in the directory's place")
	info, err := os.Lstat(earlier)
	require.NoError(t, err)
	assert.Equal(t, fs.ModeNamedPipe, info.Mode().Type(), "the FIFO stays")
	assert.FileExists(t, filepath.Join(moved, "video-job-kept", videoDownloadName), "nothing in the directory moved is swept")
	assert.Contains(t, logged.String(), "video sweep: 0 stale video job directories removed, 0 could not be; "+
		"0 earlier video jobs' directories removed, 0 could not be; 0 names not the bot's own, not swept; 1 of the bot's own changed as they were opened, not swept; "+
		"0 of the bot's own whose names could not be read, not swept\n", "changed, an error")
	assert.NotContains(t, counted.String(), "video sweep:", "one line, an error")
}
