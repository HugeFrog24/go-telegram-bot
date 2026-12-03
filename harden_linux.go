//go:build linux

package main

import (
	"fmt"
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
//     and files (0600). Nothing that exists already changes mode: an older
//     database, and the -wal and -shm SQLite makes for it, keep the
//     database's (the README's upgrade steps make them private). The bot
//     writes no config file (a /set_model's choice goes to the database),
//     and the logs go to stdout and stderr. The tools inherit it. The systemd
//     example's UMask=0077 did this already; under Docker the container's
//     umask is 0022.
//   - prctl(PR_SET_DUMPABLE, 0): the bot's process is not dumpable, so the
//     kernel makes its /proc/<pid> files root's, and no process of its user
//     (an ffmpeg run under video.allow_unsandboxed, where nothing sandboxes
//     it, among them) reads its /proc/<pid>/environ (any token in its
//     environment) or its memory (/proc/<pid>/mem, ptrace) any more: only a
//     process with CAP_SYS_PTRACE can (the decisions doc, Task 8; Ruling 6),
//     so not a container's root under the compose file's cap_drop: ALL
//     either. That covers the bot's own process alone: under Docker's init
//     (the compose file's init: true), PID 1, docker-init, runs as the bot's
//     user, stays dumpable and holds the same environment, so a process of
//     that user still reads it there (Task 8 round 2); the README keeps
//     secrets in the config files for that. What anyone may read of a
//     process stays readable:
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
