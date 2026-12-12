package main

import (
	"errors"
	"io/fs"
	"syscall"
)

// ownedVideoJobsDir says why info, an Lstat of the install's video jobs'
// directory, a real directory (ownVideoJobsDir), is not the bot's own, or
// returns nil. On Windows one that is no reparse point (a symbolic link, a
// junction or a mount point) is enough: the temp directory os.TempDir
// names is the user's own.
func ownedVideoJobsDir(info fs.FileInfo) error {
	if a, ok := info.Sys().(*syscall.Win32FileAttributeData); !ok || a.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("a reparse point (a link, a junction or a mount point), not a directory of its own")
	}
	return nil
}

// videoTempRefused refuses no temp directory on Windows (on Unix, one whose
// path a user other than root and the bot's could change): the one
// os.TempDir names is the user's own.
func videoTempRefused(string) error { return nil }

// videoStoreMountPoint reports whether info, an os.Lstat of the video
// store's resolved root, is a Windows mount point, a junction above all:
// filepath.EvalSymlinks leaves one as it is since Go 1.23, and os.OpenRoot
// follows it, so the root's check compares what it leads to
// (videoStoreRootAt). Go 1.27 (os/types_windows.go, fileStat.mode) gives a
// name-surrogate reparse point other than a symbolic link neither ModeDir
// nor ModeSymlink but ModeIrregular, and Windows keeps its
// FILE_ATTRIBUTE_REPARSE_POINT and FILE_ATTRIBUTE_DIRECTORY; a symbolic
// link is ModeSymlink, and EvalSymlinks has resolved it before this.
func videoStoreMountPoint(info fs.FileInfo) bool {
	const dirPoint = syscall.FILE_ATTRIBUTE_REPARSE_POINT | syscall.FILE_ATTRIBUTE_DIRECTORY
	a, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && info.Mode().Type() == fs.ModeIrregular && a.FileAttributes&dirPoint == dirPoint
}
