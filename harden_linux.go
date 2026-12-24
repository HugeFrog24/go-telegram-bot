//go:build linux

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"syscall"

	"golang.org/x/sys/unix"
)

// processUmask is the bot's file mode creation mask (hardenProcess): what
// it makes is its own user's alone.
const processUmask = 0o077

// hardenProcess is the first thing the bot does as it starts, once it knows
// it is the bot and not its sandbox helper (main), before it makes or opens
// anything:
//
//   - umask(0o077): what the bot makes is its user's alone. The database a
//     new install makes (data/bot.db, 0644 under the usual umask of 0022) is
//     0600, and so are its -wal and -shm, which SQLite makes with the
//     database file's own mode; a data/ the bot makes itself (0750 asked) is
//     0700. The rest it makes asks for its user's modes already: the video
//     store's directories 0700 and files 0600, the video jobs' directories
//     0700 and downloads 0600, the start-up checks' temp directories (0700)
//     and files (0600). It changes nothing that exists already: an older
//     database's files and data/ are made private as the database is opened
//     (makeDataPrivate). The bot
//     writes no config file (a /set_model's choice goes to the database),
//     and the logs go to stdout and stderr. The tools inherit it. The systemd
//     example's UMask=0077 did this already; under Docker the container's
//     umask is 0022.
//   - prctl(PR_SET_DUMPABLE, 0): the bot's process is not dumpable, so the
//     kernel makes its /proc/<pid> files root's, and no process of its user
//     (an ffmpeg run under video.allow_unsandboxed, where nothing sandboxes
//     it, among them) reads its /proc/<pid>/environ (any token in its
//     environment) or its memory (/proc/<pid>/mem, ptrace) any more: only a
//     process with CAP_SYS_PTRACE can, so not a container's root under the
//     compose file's cap_drop: ALL either. That covers the bot's own process
//     alone: under Docker's init (the compose file's init: true), PID 1,
//     docker-init, runs as the bot's user, stays dumpable and holds the same
//     environment, so a process of that user still reads it there; the
//     README keeps secrets in the config files for that. What anyone may
//     read of a process stays readable:
//     /proc/<pid>/status, stat and cmdline, which pgrep (the compose file's
//     health check) and the helper's count of its user's tasks (uidTasks)
//     read. Nothing the bot does needs it dumpable: it reads none of its own
//     /proc files after it starts (the Go runtime reads its cgroup before
//     main); its sandbox helper is a new exec of its own binary through
//     /proc/self/exe, which a process resolves for itself whatever its flag,
//     and execve makes the helper, and the tool it becomes, dumpable again,
//     so the helper still writes its own /proc/self/oom_score_adj; and no
//     core dump is wanted (LimitCORE=0, the compose file's core: 0).
//
// Only the prctl can fail; the bot then goes on as before, and says so.
func hardenProcess() error {
	syscall.Umask(processUmask)
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return fmt.Errorf("prctl(PR_SET_DUMPABLE, 0): %w", err)
	}
	return nil
}

// makeDataPrivate takes the group's and others' permissions off data/ and
// the database's files in it that others have any on (privateMode): those an
// earlier version made under a umask of 0022, which any account of the host
// can read. Each change is logged, and so is what it cannot change; the bot
// starts all the same.
//
// It must run before SQLite opens the database (initDB), never after: a
// process that closes any descriptor of a file drops all its POSIX locks on
// it, SQLite's own among them, and another process could then write to the
// database under the bot's feet.
func makeDataPrivate() {
	makePrivate("data", true)
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		makePrivate("data/bot.db"+suffix, false)
	}
}

// makePrivate is makeDataPrivate for path, the data directory (dir), which
// may be a link the operator made, or a file, which may not. One that needs
// no change is not opened.
func makePrivate(path string, dir bool) {
	stat, flags := unix.Lstat, unix.O_NOFOLLOW|unix.O_NONBLOCK
	if dir {
		stat, flags = unix.Stat, unix.O_DIRECTORY
	}
	var st unix.Stat_t
	err := stat(path, &st)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var old, private uint32
	if err == nil {
		if old = st.Mode & 0o7777; privateMode(old, dir) == old {
			return
		}
		old, private, err = chmodPrivate(path, flags, dir)
	}
	switch {
	case err != nil:
		WarnLogger.Printf("%s could not be made private to the bot's user, and other accounts of this host may have access to it: %v", path, err)
	case private != old:
		InfoLogger.Printf("%s made private to the bot's user: mode %04o, was %04o", path, private, old)
	}
}

// chmodPrivate gives path, opened with flags, the mode privateMode says, if
// it is a directory (dir) or a regular file, and the bot's user owns it: all
// by one descriptor, so what is looked at is what is changed. It returns the
// mode it had and the one it has.
func chmodPrivate(path string, flags int, dir bool) (old, private uint32, err error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|flags, 0)
	if err != nil {
		return 0, 0, fmt.Errorf("open: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return 0, 0, fmt.Errorf("stat: %w", err)
	}
	if !dir && st.Mode&unix.S_IFMT != unix.S_IFREG {
		return 0, 0, errors.New("not a regular file")
	}
	if uid := unix.Geteuid(); int64(st.Uid) != int64(uid) {
		return 0, 0, fmt.Errorf("owned by uid %d, not the bot's %d", st.Uid, uid)
	}
	old = st.Mode & 0o7777
	if private = privateMode(old, dir); private == old {
		return old, old, nil
	}
	if err := unix.Fchmod(fd, private); err != nil {
		return 0, 0, fmt.Errorf("chmod: %w", err)
	}
	return old, private, nil
}
