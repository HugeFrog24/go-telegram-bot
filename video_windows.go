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
