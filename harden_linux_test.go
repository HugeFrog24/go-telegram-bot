//go:build linux

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func init() { testStandIns["harden-probe"] = hardenProbeStandIn }

// hardenReport is what hardenProbeStandIn found in its own process, once
// hardenProcess ran: its dumpable flag and umask, the modes of what the bot
// makes, and the self-test's outcome under them.
type hardenReport struct {
	Dumpable int
	Umask    int
	Modes    map[string]uint32 // by path relative to the probe's directory
	Tools    bool              // ffmpeg and ffprobe on PATH: the self-test ran
	SelfTest string            // its error, "" when it passed
	Own      string            // its own /proc/self files read back, or why not
}

// hardenReportMark begins the stand-in's report line on its stdout, which
// the bot's own log lines share.
const hardenReportMark = "HARDEN-REPORT "

// hardenProbeStandIn is the bot's start in a process of its own, in the
// directory args[0]: hardenProcess, then what the bot does after it. It
// makes the bot's database (initDB, its data/ and bot.db with its -wal and
// -shm), opens (openDB) another whose file is 0644 already (old/bot.db),
// runs the gate's self-test (the sandbox helper re-execs this process's
// binary: /proc/self/exe) where the tools are, reads its own /proc/self
// files, and reports it all on stdout. Then it waits for its stdin to close,
// so the test can look at it from outside.
func hardenProbeStandIn(args []string) int {
	initLoggers()
	if len(args) != 1 {
		return 2
	}
	if err := hardenProcess(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 3
	}
	var r hardenReport
	var err error
	if r.Dumpable, err = unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 4
	}
	r.Umask = syscall.Umask(processUmask) // reads it, and leaves it as it was
	if err := os.Chdir(args[0]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 5
	}
	if err := hardenProbeFiles(&r); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 6
	}
	r.Tools = toolsOnPath()
	if r.Tools {
		r.SelfTest = hardenProbeSelfTest()
	}
	r.Own = hardenProbeOwnProc()
	line, err := json.Marshal(r)
	if err != nil {
		return 7
	}
	fmt.Println(hardenReportMark + string(line))
	_, _ = io.Copy(io.Discard, os.Stdin)
	return 0
}

// hardenProbeFiles makes the bot's database as it starts (initDB), opens an
// older one (a file of 0644 the probe makes first, as an earlier version's
// would be), writes to it, and records every mode.
func hardenProbeFiles(r *hardenReport) error {
	db, err := initDB()
	if err != nil {
		return fmt.Errorf("initDB: %w", err)
	}
	defer closeDB(db)
	if err := os.Mkdir("old", 0o700); err != nil {
		return err
	}
	if err := os.WriteFile("old/bot.db", nil, 0o600); err != nil {
		return err
	}
	if err := os.Chmod("old/bot.db", 0o644); err != nil { // #nosec G302 -- an earlier version's database, as the umask 0022 made it
		return err
	}
	old, err := openDB("old/bot.db")
	if err != nil {
		return fmt.Errorf("openDB: %w", err)
	}
	defer closeDB(old)
	if err := old.Exec("CREATE TABLE t (x INTEGER)").Error; err != nil {
		return err
	}
	r.Modes = map[string]uint32{}
	for _, p := range []string{"data", "data/bot.db", "data/bot.db-wal", "data/bot.db-shm", "old/bot.db", "old/bot.db-wal", "old/bot.db-shm"} {
		info, err := os.Stat(p)
		if err != nil {
			return err
		}
		r.Modes[p] = uint32(info.Mode().Perm())
	}
	return nil
}

// toolsOnPath reports whether ffmpeg and ffprobe are on PATH.
func toolsOnPath() bool {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := lookupTool(tool); err != nil {
			return false
		}
	}
	return true
}

// hardenProbeSelfTest runs the gate's self-test as the gate does: the full
// sandbox where there is one, else as video.allow_unsandboxed would. It
// returns its error, "" when it passed.
func hardenProbeSelfTest() string {
	landlock := sandboxUsable(sandboxAvailable()) == nil
	if !landlock {
		unsandboxedGrants.Add(1)
	}
	_, err := toolSelfTest(context.Background(), "", landlock)
	if landlock && errors.Is(err, errTaskCapUnbound) {
		unsandboxedGrants.Add(1) // root: the opt-out's run
		_, err = toolSelfTest(context.Background(), "", false)
	}
	if err != nil {
		return fmt.Sprintf("%v, stderr %q", err, toolStderr(err))
	}
	return ""
}

// hardenProbeOwnProc reads back what the process may read of its own
// /proc/self: its status, and its binary's path (os.Executable, the link
// the helper is started through). "ok", or why not.
func hardenProbeOwnProc() string {
	if _, err := os.ReadFile("/proc/self/status"); err != nil {
		return err.Error()
	}
	exe, err := os.Executable()
	if err != nil {
		return err.Error()
	}
	if _, err := os.Stat(exe); err != nil {
		return err.Error()
	}
	return "ok"
}

// T8-15 and T8-17: the bot's process, once hardenProcess ran (main), is not
// dumpable, so another process of its user (here the test) cannot read its
// environment or its memory, while what pgrep and the helper's task count
// read stays readable; and what it makes is its user's alone, while the
// umask alone leaves a database that exists its mode, with the -wal and -shm
// made for it (initDB makes the bot's own private: makeDataPrivate). Its
// self-test, through the sandbox helper it starts, passes as before.
func TestHardenProcess_NotDumpableAndPrivateFiles(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	link := standInTool(t, "harden-probe")
	dir := t.TempDir()
	cmd := exec.Command(link, dir) // #nosec G204 -- the test binary
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })

	reports := make(chan string, 1)
	go func() {
		scan := bufio.NewScanner(stdout)
		scan.Buffer(make([]byte, 64<<10), 1<<20)
		for scan.Scan() {
			if line, ok := strings.CutPrefix(scan.Text(), hardenReportMark); ok {
				reports <- line
			}
		}
		close(reports)
	}()
	var r hardenReport
	select {
	case line, ok := <-reports:
		if !ok {
			// os/exec copies the probe's stderr into the builder on a
			// goroutine of its own: read it only once the probe is gone and
			// Wait has it all, never while it runs (R2-4).
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("the probe ended without its report: %s", stderr.String())
		}
		require.NoError(t, json.Unmarshal([]byte(line), &r))
	case <-time.After(90 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("no report from the probe within 90 s: %s", stderr.String())
	}

	assert.Equal(t, 0, r.Dumpable, "PR_GET_DUMPABLE")
	assert.Equal(t, 0o077, r.Umask, "the umask")
	for p, want := range map[string]uint32{
		"data": 0o700, "data/bot.db": 0o600, "data/bot.db-wal": 0o600, "data/bot.db-shm": 0o600,
		// A database that exists keeps its mode under the umask, and SQLite
		// gives the -wal and -shm it makes the database's own.
		"old/bot.db": 0o644, "old/bot.db-wal": 0o644, "old/bot.db-shm": 0o644,
	} {
		assert.Equal(t, fmt.Sprintf("%04o", want), fmt.Sprintf("%04o", r.Modes[p]), p)
	}
	if r.Tools {
		assert.Empty(t, r.SelfTest, "the gate's self-test, through the helper, under a parent not dumpable")
	} else {
		t.Log("ffmpeg or ffprobe not on PATH: no self-test")
	}
	assert.Equal(t, "ok", r.Own, "the process's own /proc/self")

	// From outside, as another process of the same user.
	pid := strconv.Itoa(cmd.Process.Pid)
	for _, name := range []string{"status", "stat", "cmdline"} {
		_, err := os.ReadFile(filepath.Join("/proc", pid, name)) // #nosec G304 -- a procfs path
		assert.NoError(t, err, "/proc/<bot>/%s stays readable (pgrep, the helper's task count)", name)
	}
	if os.Geteuid() == 0 {
		t.Log("root reads every process's /proc files: the denials are not checked")
	} else {
		for _, name := range []string{"environ", "mem"} {
			f, err := os.Open(filepath.Join("/proc", pid, name)) // #nosec G304 -- a procfs path
			if err == nil {
				_ = f.Close()
			}
			assert.ErrorIs(t, err, fs.ErrPermission, "/proc/<bot>/%s is no longer its user's to read", name)
		}
	}

	require.NoError(t, stdin.Close())
	require.NoError(t, cmd.Wait(), stderr.String())
}
