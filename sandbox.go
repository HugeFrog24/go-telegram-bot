package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// The media sandbox's cross-platform part: the helper's marker and exit
// status, the switch that lets tools run without the sandbox, the helper's
// report and the gate's self-test. The sandbox itself is Linux's
// (sandbox_linux.go, landlock_linux.go); other OSes have none
// (sandbox_other.go).

// mediaSandboxArg, as the first argument, makes the bot's binary the media
// sandbox helper instead of the bot (main, sandbox_linux.go).
const mediaSandboxArg = "__media_sandbox"

// sandboxExitCode is the helper's exit status when it refuses or fails to run
// the tool.
const sandboxExitCode = 125

// botPaths are the bot's own places, which no sandbox rule may reach
// (Ruling 16 item 4, Ruling 17): its working directory, its config/ and
// data/, the video store's root, and the files config/*.json are, links
// resolved (one may point anywhere). An empty one is none.
type botPaths struct {
	wd, config, data, videos string
	configFiles              []string
}

// all is every place of p's.
func (p botPaths) all() []string {
	var all []string
	for _, d := range append([]string{p.wd, p.config, p.data, p.videos}, p.configFiles...) {
		if d != "" {
			all = append(all, d)
		}
	}
	return all
}

// inputDirRefusal says why dir, which resolves to in, cannot be a run's
// input directory, given the bot's places p, each resolved by real (links
// followed), or returns nil; its entries are inputDirSafe's to check
// (Ruling 16 item 4, Ruling 17). It must not be any of them, nor hold one
// (a config file's target among them); it never lies beneath config/; and
// beneath the working directory or data/ only as a video's own directory
// in the store, exactly <store>/<bot>/<conversation>/<ref>, each named as
// the store names it (videoDirIn), which it must also be wherever it is
// named in the store, so no link leads out of it. Within the resolved
// store it can be nothing else either, however it is named, and its name
// ends as where it resolves does (the bot's, the conversation's and the
// ref's), so no link leads from one video's directory to another's (E7).
// A store that is, or holds, the working directory or data/ (a link to
// one of them or above) is none of the bot's own: it allows nothing, and
// still refuses whatever lies in it or is named in it, as any store does
// (scoped r2 I-1, blind r2 #2), and beneath the working directory and
// data/ stays refused. A store that resolves to / is none of the bot's own
// too, so it refuses every input directory: video fails closed there. A
// bot whose working directory is / still has its other places checked:
// everything lies beneath /, so / itself cannot count as one of them.
// Paths are clean, absolute and slash-separated (Linux's). Every refusal
// wraps errInputDirRefused.
func inputDirRefusal(dir, in string, p botPaths, real func(string) string) error {
	place := func(d string) string {
		if d == "" {
			return ""
		}
		if r := real(d); r != "/" {
			return r
		}
		return ""
	}
	for _, d := range p.all() {
		if bot := place(d); bot != "" && within(in, bot) {
			return fmt.Errorf("%w %s is or holds the bot's directory or file %s", errInputDirRefused, dir, d)
		}
	}
	if config := place(p.config); config != "" && within(config, in) {
		return fmt.Errorf("%w %s lies beneath the bot's directory %s", errInputDirRefused, dir, p.config)
	}
	if p.videos != "" {
		// The store as real resolves it, not as place does: a store at / is
		// none of the bot's own either, and refuses all that lies in it,
		// which is everything (scoped r3 Minor 1, blind r3 #2).
		store := real(p.videos)
		own := store != "/" && !within(store, place(p.wd)) && !within(store, place(p.data))
		if rel, ok := videoDirIn(store, in); own && ok && strings.HasSuffix(dir, "/"+rel) {
			return nil
		}
		if within(p.videos, dir) || within(store, dir) || within(store, in) {
			return fmt.Errorf("%w %s is not a video's own directory in the bot's video store %s", errInputDirRefused, dir, p.videos)
		}
	}
	for _, d := range []string{p.wd, p.data} {
		if bot := place(d); bot != "" && within(bot, in) {
			return fmt.Errorf("%w %s lies beneath the bot's directory %s", errInputDirRefused, dir, d)
		}
	}
	return nil
}

// errInputDirRefused is a refusal of a run's input directory, the one
// directory the sandbox lets a tool read: for where it lies among the bot's
// own places (inputDirRefusal), and on Linux also for being / (a spec's
// validate, on both sides of the re-exec), for holding anything but the
// input, for an input that is no regular file of the bot's user's (D1
// round 2's R2-3), or for a failure to read it or to find the bot's places
// (inputDirSafe, inputDirPlaced). A lookup whose video's directory is
// refused says the video is no longer available (lookupFailure). Its text
// begins each refusal's message, which reads "the input directory ...",
// as each did before the sentinel (H-C2 batch B1) but one: the failure to
// find the bot's places (inputDirPlaced, sandbox_linux.go), which read
// "cannot find the bot's directories: ...", gained the prefix and the
// directory's name, so a getwd failure among them (botPathsOf) now names
// the directory too.
var errInputDirRefused = errors.New("the input directory")

// videoDirIn reports whether in lies where a video's own directory does
// beneath the video store's root store, and returns where, relative to
// store: three levels below it, its bot's, its conversation's and its
// ref's, each named as videoRelDir names them (videoBotDirPattern,
// videoConvDirPattern, videoRefPattern).
func videoDirIn(store, in string) (rel string, ok bool) {
	rel, ok = strings.CutPrefix(in, store+"/")
	parts := strings.Split(rel, "/")
	if !ok || len(parts) != 3 || !videoBotDirPattern.MatchString(parts[0]) || !videoConvDirPattern.MatchString(parts[1]) ||
		!videoRefPattern.MatchString(parts[2]) {
		return "", false
	}
	return rel, true
}

// within reports whether p is dir or beneath it (both clean, absolute and
// slash-separated): everything is within /.
func within(dir, p string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// errSandboxRefused means the sandbox helper refused or failed to run the
// tool, exiting with sandboxExitCode (Ruling 21 item 5): a bot-side
// condition, such as a layer it was told to apply and could not, a task cap
// that binds no user without the opt-out, or the bot gone, and never the
// media's. Callers must not hold it against the file, and a retry helps
// only once the bot's environment has changed.
//
// The exit status is the helper's alone. ffprobe exits 0 or 1. ffmpeg exits
// 0, 1, 69, 123, 255 or the low byte of the AVERROR main returns, which is
// 125 only for AVERROR(ENOTRECOVERABLE); in the 8.1.3 and 6.1.1 sources only
// the libcelt decoder returns that, and neither the Alpine nor the Ubuntu
// build has it, nor does any whitelist list it.
var errSandboxRefused = errors.New("the sandbox refused the run")

// unsandboxedGrants counts the bots whose gate lets tools run without the
// Landlock sandbox: video.allow_unsandboxed where the kernel or OS has none.
// While it is 0 no tool runs without the sandbox (errNoSandbox). A gate whose
// self-test then fails takes its grant back (review Minor 6); bots start
// concurrently, so this is a count rather than a flag one bot could clear
// under another.
var unsandboxedGrants atomic.Int32

// unsandboxedAllowed reports whether some bot's gate lets tools run without
// the sandbox.
func unsandboxedAllowed() bool { return unsandboxedGrants.Load() > 0 }

// errNoSandbox means a tool was not run: there is no sandbox, and no bot
// allowed running without one.
var errNoSandbox = errors.New("no sandbox for ffmpeg")

// minSandboxABI is the oldest Landlock ABI that counts as a sandbox. Before
// ABI 3 Landlock cannot deny truncation (kernel docs: "File truncation could
// not be denied before the third Landlock ABI"), so a tool there could empty
// any file the bot's user can write: the database, stored videos, a writable
// config (Ruling 15).
const minSandboxABI = 3

// sandboxUsable turns the sandbox probe's answer into why there is no
// sandbox, or nil: no Landlock or no seccomp filter (the probe's error), or a
// Landlock ABI before minSandboxABI.
func sandboxUsable(abi int, err error) error {
	if err != nil {
		return err
	}
	if abi < minSandboxABI {
		return fmt.Errorf("the kernel's Landlock ABI %d cannot deny file truncation, which takes ABI %d", abi, minSandboxABI)
	}
	return nil
}

// sandboxGapList is what the sandbox's two layers may leave open: what each
// Landlock ABI cannot deny, and whether the seccomp allowlist denies it
// instead (Ruling 18 items 1 and 4, Ruling 19 item 8). Without Landlock the
// tool reaches every file the bot's user may. Not the bot's own
// /proc/<pid>/environ or memory: the bot's process is not dumpable
// (hardenProcess) and the tool holds no capability (dropCapabilities), so
// the kernel gives those files to root and refuses the tool access to its
// memory. But it does reach the environment of every dumpable process of
// the bot's user, and under Docker's init (the compose file's init: true)
// PID 1, docker-init, is one, holding the same environment as the bot
// (task 8 round 2). Neither layer hides a file's metadata from a read by
// path (stat, access, readlink, statfs), which the tools use, nor whether a
// process exists (a stat of /proc/<pid>), nor keeps the parent-death signal
// (Ruling 19 item 1): the filter refuses
// prctl(PR_SET_PDEATHSIG), but the signal is per task and a new thread has
// none, so a thread the tool starts can exec it again without one, and
// de_thread keeps its PID. That orphan keeps the layers it ran under (in the
// whole sandbox, Landlock and the filter; under the opt-out, those the host
// had, perhaps neither), the rlimits, its PID and its group; it outlives
// only a bot that dies, and only outside a supervisor: Docker's PID
// namespace and systemd's default KillMode=control-group kill it. Without
// the filter (the opt-out) the tool can also clear the signal itself, and
// fork, and a child that calls setsid leaves the group, so it outlives the
// run even while the bot lives, with a fresh RLIMIT_CPU budget (Ruling 21
// item 2); the entry that is always printed does not claim the group kill
// covers it, nor that the orphan is sandboxed.
var sandboxGapList = []struct {
	abi     int  // the Landlock ABI that denies it; 0 for none
	seccomp bool // whether the seccomp filter denies it
	what    string
}{
	{1, false, "files: reading, writing and running any the bot's user may, the environment of each dumpable process of that user among them " +
		"(under Docker's init, PID 1, which holds the bot's environment)"},
	{3, false, "file truncation"},
	{4, true, "TCP"},
	{6, true, "abstract unix sockets, and signals to other processes of the user, which may fill the user's pending-signal count " +
		"up to the receivers' own limits"},
	{9, true, "pathname unix sockets"},
	{10, true, "UDP"},
	{0, true, "other processes' resource limits, priority and CPU affinity"},
	{0, true, "file metadata changes (mode, owner, times, extended attributes)"},
	{0, true, "SysV IPC, inotify and fanotify"},
	{0, true, "ioctl requests (TIOCSTI among them), priority-inheriting futexes and other prctl options"},
	{0, true, "new processes: one the tool forks can leave its group with setsid and outlive the run even while the bot lives, " +
		"with a fresh CPU-time budget and, below Landlock ABI 10, UDP"},
	{0, true, "every other system call (ptrace, namespaces, io_uring, bpf)"},
	{0, false, "file and process metadata (stat: whether a path exists, its size and times, and through /proc/<pid> whether a process does)"},
	{0, false, "readlink targets and statfs"},
	{0, false, "the parent-death signal, which a thread the tool starts drops by exec (and which, without the filter, the tool can clear): " +
		"a tool may outlive a dead bot, under the layers and limits it ran with, until Docker's PID namespace or a systemd unit's " +
		"control-group kill ends it"},
	{0, false, "the user's pending-signal count, which the tool shares: real-time signals are queued to the tool only while that count " +
		"is under 64 (RLIMIT_SIGPENDING), but legacy ones that kill() or the kernel sends it are queued past that and counted, " +
		"at most one of each at a time for the process and for each thread (a run reached 92)"},
}

// The task cap's gap (Ruling 19 items 2 and 4): RLIMIT_NPROC is per user, so
// where it binds, the headroom is a pool every concurrent run shares, and
// where it binds no one (root), there is no cap at all. Every host runs two
// or more tools at once (toolConcurrency: at least a video job's and a
// video sticker's), so on any host a compromised run, still sandboxed, can
// take what is left of the pool while other runs are going, and they fail
// until its timeout ends it (blind Task 6 r3 #2). Accounting per run (a uid
// of its own, or a pids cgroup per run) would close it.
const (
	sandboxGapTaskPool = "the user's task pool: RLIMIT_NPROC counts every task of the bot's user, so a compromised tool can take what is left of it " +
		"while other runs are going and make them fail until it ends, on any host, as every host runs two or more at once"
	sandboxGapNoTaskCap = "threads: RLIMIT_NPROC does not bind the bot's user (root), so a tool can start them until the host, " +
		"or a container's pids limit, runs out"
)

// sandboxGaps lists what the layers in r leave open: what neither Landlock
// at r.ABI nor, when r.Seccomp, the seccomp filter covers, each with the ABI
// that would, and what the task cap leaves, separated by semicolons.
func sandboxGaps(r sandboxReport) string {
	var gaps []string
	for _, g := range sandboxGapList {
		switch {
		case r.Seccomp && g.seccomp, g.abi > 0 && r.ABI >= g.abi:
		case g.abi > 0:
			gaps = append(gaps, fmt.Sprintf("%s (ABI %d)", g.what, g.abi))
		default:
			gaps = append(gaps, g.what)
		}
	}
	if r.TaskCap {
		gaps = append(gaps, sandboxGapTaskPool)
	} else {
		gaps = append(gaps, sandboxGapNoTaskCap)
	}
	return strings.Join(gaps, "; ")
}

// sandboxReport is what the helper's check run reports to the gate.
type sandboxReport struct {
	ABI            int  `json:"landlock_abi"`    // the Landlock ABI applied; 0 for none
	OOMScoreAdj    bool `json:"oom_score_adj"`   // whether oom_score_adj was set to 1000
	Nice           bool `json:"nice"`            // whether the check run's nice level, toolNice, was set (HC2-6)
	Seccomp        bool `json:"seccomp"`         // whether the seccomp filter was installed
	TaskCap        bool `json:"task_cap"`        // whether RLIMIT_NPROC binds the user (root is exempt)
	NoCapabilities bool `json:"no_capabilities"` // whether every capability set was empty after the drop
}

// sandboxSummary is what the gate logs, line by line, about the sandbox a
// passing self-test reported, in every mode that runs video (Ruling 19 item
// 8): the layers in place, then what they leave open. helper is whether the
// sandbox helper runs the tools at all (Linux; elsewhere there is no
// sandbox), full whether the gate found the whole sandbox; a partial one
// runs only under video.allow_unsandboxed.
func sandboxSummary(helper, full bool, r sandboxReport) []string {
	if !helper {
		return []string{"there is no sandbox on this OS: ffmpeg can do anything the bot's user can, reading, writing and running any file and using the network"}
	}
	layers := fmt.Sprintf("ffmpeg sandbox on (Landlock ABI %d, seccomp filter)", r.ABI)
	if !full {
		layers = "ffmpeg partial sandbox (" + sandboxLayers(r) + ")"
	}
	return []string{layers, "the sandbox does not cover " + sandboxGaps(r)}
}

// sandboxLayers names the layers r reports, and the missing ones.
func sandboxLayers(r sandboxReport) string {
	landlock, filter, taskCap := "no Landlock", "no seccomp filter", "no task cap: run the bot as a non-root user"
	if r.ABI > 0 {
		landlock = fmt.Sprintf("Landlock ABI %d", r.ABI)
	}
	if r.Seccomp {
		filter = "seccomp filter"
	}
	if r.TaskCap {
		taskCap = "task cap"
	}
	return landlock + ", " + filter + ", " + taskCap
}

// errNoSeccomp means the kernel, or a container's own seccomp profile, offers
// no seccomp filter the helper can install. That is no sandbox either.
var errNoSeccomp = errors.New("no seccomp filter")

// errTaskCapUnbound means RLIMIT_NPROC binds no user here, as for root in the
// initial user namespace even without capabilities: a tool could start
// threads until the user's or the host's run out. That is no whole sandbox
// (Ruling 19 item 4).
var errTaskCapUnbound = errors.New("the task cap does not bind the bot's user (root, say): run the bot as a non-root user")

// selfTestGIF is the gate's self-test input: a 16×16, four-frame GIF made
// once with `ffmpeg -f lavfi -i testsrc2=size=16x16:rate=4:duration=1 -f gif`.
//
//go:embed selftest.gif
var selfTestGIF []byte

const selfTestTimeout = 30 * time.Second

// toolSelfTest is the gate's self-test (Ruling 14 note 5). It writes the
// embedded GIF to a fresh input directory and runs, through the production
// runner: the helper's check run (where landlock is true it must apply
// Landlock, the seccomp filter and a task cap that binds the user, failing
// with errTaskCapUnbound otherwise, and each layer there must pass its
// negative checks: Landlock's a read outside the input directory and
// creating a file, the filter's a socket, a signal to the bot, the bot's
// limits, F_SETOWN, shmget, chmod and inotify; see checkSandboxed), then
// probeMedia and a one-frame renderSheet with font. That catches a blocked
// Landlock, a bad rlimit, a broken ffmpeg and a missing font at once.
func toolSelfTest(ctx context.Context, font string, landlock bool) (sandboxReport, error) {
	ctx, cancel := context.WithTimeout(ctx, selfTestTimeout)
	defer cancel()
	dir, err := os.MkdirTemp("", "video-selftest-")
	if err != nil {
		return sandboxReport{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "media")
	if err := os.WriteFile(path, selfTestGIF, 0o600); err != nil {
		return sandboxReport{}, err
	}
	report, err := sandboxSelfCheck(ctx, dir, path)
	switch {
	case err != nil:
		return report, fmt.Errorf("sandbox check: %w", err)
	case landlock && (report.ABI < minSandboxABI || !report.Seccomp):
		return report, fmt.Errorf("sandbox check: Landlock ABI %d or later and the seccomp filter were not both applied", minSandboxABI)
	case landlock && !report.TaskCap:
		return report, fmt.Errorf("sandbox check: %w", errTaskCapUnbound)
	}
	probe, err := probeMedia(ctx, path, "animation")
	if err != nil {
		return report, fmt.Errorf("probe: %w", err)
	}
	img, _, err := renderSheet(ctx, path, probe, sheetSpec{Frames: 1, MaxEdge: minSheetEdge, FontFile: font})
	if err != nil {
		return report, fmt.Errorf("render: %w", err)
	}
	if !bytes.HasPrefix(img, []byte{0xFF, 0xD8, 0xFF}) {
		return report, errors.New("render: not a JPEG")
	}
	return report, nil
}
