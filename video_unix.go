//go:build unix

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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

// videoTempLinks is how many links the walk of the temp directory's path
// follows before it refuses it (videoTempRefused): Linux's own bound on a
// path's lookup (MAXSYMLINKS), past which a link loop is refused too.
const videoTempLinks = 40

// videoTempRefused says why tmp, the temp directory the video jobs'
// directories lie in (videoJobsTemp), is refused, or returns nil (HC2-26,
// D1 round 2's R2-2): every component of its path, from / to tmp itself,
// must be owned by root or the bot's user, and one that is a directory its
// group or others may write must be sticky. A link is a component too,
// owned by root or the bot's user, and every component of its target is
// checked the same way, as the path's lookup resolves it (a relative
// target from the link's directory, ".." from the directory resolved): so
// macOS's /var/folders/…, through the root-owned link /var, is accepted,
// as /tmp of root's (1777), Docker's tmpfs /tmp, systemd's PrivateTmp and a
// 0700 directory of the bot's own are. More than videoTempLinks links, a
// loop among them, is refused. On any other path a user other than root
// and the bot's could rename or replace a directory on it, or what the bot
// makes there, between the bot's check of a file and the tools' opening of
// it by path (blind review hc2d1's ZZ1, ZZ2, ZZ3); on one accepted, only
// root or the bot's user can change what the path names. The refusal names
// the component and why: its owner, that it is writable and not sticky,
// that it is no directory, or that the path holds more than videoTempLinks
// links (an os.Lstat that fails names its path too).
func videoTempRefused(tmp string) error {
	if err := videoTempPathRefused(tmp); err != nil {
		return fmt.Errorf("the temp directory %s: %w", tmp, err)
	}
	return nil
}

// videoTempPathRefused walks tmp, an absolute path, from /, one component
// at a time, each looked at by os.Lstat (videoTempComponentRefused); a
// link's target's components are walked in its place.
func videoTempPathRefused(tmp string) error {
	if !filepath.IsAbs(tmp) {
		return errors.New("not an absolute path")
	}
	cur := "/"
	info, err := os.Lstat(cur)
	if err != nil {
		return err
	}
	if err := videoTempComponentRefused(cur, info); err != nil {
		return err
	}
	rest := strings.Split(tmp, "/")
	links := 0
	for len(rest) > 0 {
		name := rest[0]
		rest = rest[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur) // cur holds no link: its parent is checked already
			continue
		}
		next := filepath.Join(cur, name)
		info, err := os.Lstat(next)
		if err != nil {
			return err
		}
		if err := videoTempComponentRefused(next, info); err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			cur = next
			continue
		}
		if links++; links > videoTempLinks {
			return fmt.Errorf("%s: more than %d links", next, videoTempLinks)
		}
		target, err := os.Readlink(next)
		if err != nil {
			return err
		}
		if filepath.IsAbs(target) {
			cur = "/"
		}
		rest = append(strings.Split(target, "/"), rest...)
	}
	return nil
}

// videoTempComponentRefused says why path, a component of the temp
// directory's path whose os.Lstat is info, is refused, or returns nil: it
// must be owned by root or the bot's user, be a link or a directory, and,
// a directory its group or others may write, be sticky.
func videoTempComponentRefused(path string, info fs.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s: its owner cannot be read", path)
	}
	if uid := int64(st.Uid); uid != 0 && uid != int64(os.Getuid()) {
		return fmt.Errorf("%s is owned by uid %d, neither root nor the bot's (%d)", path, uid, os.Getuid())
	}
	switch mode := info.Mode(); {
	case mode&fs.ModeSymlink != 0:
		return nil
	case !mode.IsDir():
		return fmt.Errorf("%s is not a directory", path)
	case mode&0o022 != 0 && mode&fs.ModeSticky == 0:
		return fmt.Errorf("%s is writable by its group or others and not sticky", path)
	}
	return nil
}

// videoStoreMountPoint is false on Unix: filepath.EvalSymlinks resolves
// every link of the video store's root, so its check goes by its os.Lstat
// (videoStoreRootAt).
func videoStoreMountPoint(fs.FileInfo) bool { return false }
