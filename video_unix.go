//go:build unix

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// ownedVideoJobsDir says why info, an Lstat of the install's video jobs'
// directory, a real directory (ownVideoJobsDir), is not the bot's own, or
// returns nil. On Unix it must be owned by the process's user and be of
// mode 0700 (videoJobsDirMode): so no other user made it, can read the
// downloads in it, or can swap what lies in it, in a temp directory every
// user shares.
func ownedVideoJobsDir(info fs.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("its owner cannot be read")
	}
	if int64(st.Uid) != int64(os.Getuid()) {
		return fmt.Errorf("owned by uid %d, not the bot's %d", st.Uid, os.Getuid())
	}
	if perm := info.Mode().Perm(); perm != videoJobsDirMode {
		return fmt.Errorf("of mode %#o, not %#o", perm, videoJobsDirMode)
	}
	return nil
}
