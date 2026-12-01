//go:build unix

package main

import (
	"io/fs"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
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
