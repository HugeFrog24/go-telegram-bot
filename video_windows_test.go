package main

import (
	"io/fs"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
)

// E2 on Windows: the install's video jobs' directory must be a real
// directory that is no reparse point; a symbolic link, a junction or a
// mount point, or a file, is refused.
func TestOwnVideoJobsDir_OnWindows(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	plain := &syscall.Win32FileAttributeData{FileAttributes: syscall.FILE_ATTRIBUTE_DIRECTORY}
	reparse := &syscall.Win32FileAttributeData{FileAttributes: syscall.FILE_ATTRIBUTE_DIRECTORY | syscall.FILE_ATTRIBUTE_REPARSE_POINT}
	assert.NoError(t, ownVideoJobsDir(fakeFileInfo{fs.ModeDir | 0o777, plain}))
	assert.ErrorContains(t, ownVideoJobsDir(fakeFileInfo{fs.ModeDir | 0o777, reparse}), "a reparse point")
	assert.ErrorContains(t, ownVideoJobsDir(fakeFileInfo{fs.ModeDir | 0o777, nil}), "a reparse point")
	assert.ErrorContains(t, ownVideoJobsDir(fakeFileInfo{fs.ModeSymlink | 0o777, plain}), "not a directory but a link")
	assert.ErrorContains(t, ownVideoJobsDir(fakeFileInfo{fs.ModeDir | fs.ModeIrregular | 0o777, reparse}), "not a directory but a link")
	assert.ErrorContains(t, ownVideoJobsDir(fakeFileInfo{0o666, plain}), "not a directory but a link")

	info, err := os.Lstat(t.TempDir())
	assert.NoError(t, err)
	assert.NoError(t, ownVideoJobsDir(info), "a real directory, as os.Lstat sees it")
}
