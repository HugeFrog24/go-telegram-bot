//go:build !linux

package main

import (
	"fmt"
	"os/exec"
)

// toolMemoryCapped is false: there is no per-child memory cap here. The
// rlimits, oom_score_adj, Pdeathsig and Landlock are Linux's, and the bot is
// deployed on Linux; other OSes are for development (Ruling 12 item 2,
// Ruling 13).
const toolMemoryCapped = false

// toolTimeLimitFlag is true: with no helper to set RLIMIT_CPU here, ffmpeg's
// own -timelimit is the CPU-time backstop.
const toolTimeLimitFlag = true

// toolCommand runs the tool directly, and only once a bot's gate allowed
// tools without a sandbox (video.allow_unsandboxed): there is none here.
// Nor is there an address-space cap: the run's memory (toolMemoryFor) goes
// unset, as every rlimit does off Linux, so a video sticker's run here is
// bounded as a video's is, by -max_alloc and -max_pixels: its alpha is not
// decoded here, so libvpx, which -max_pixels does not bound, never runs
// (alphaDecoder, HC2-18a). Nor a nice level: the run's (niceOf) is
// ignored, and the tool keeps the bot's own.
func toolCommand(bin, _, _ string, _, _ int, _ uint64, args []string) (string, []string, error) {
	if !unsandboxedAllowed() {
		_, err := sandboxAvailable()
		return "", nil, fmt.Errorf("%w: %w", errNoSandbox, err)
	}
	return bin, args, nil
}

// setToolProcAttr does nothing here: Pdeathsig and process groups are set up
// only on Linux (see ffmpeg_linux.go). A timeout kills just the direct child.
// On Windows that can be a launcher shim (Chocolatey's ffmpeg.exe is one), and
// the real ffmpeg it started keeps running, orphaned, until it finishes on
// its own; runTool still returns within toolWaitDelay. A Job Object would
// close this, but it is declined, as Windows is dev-only (Ruling 12 items 5
// and 10).
func setToolProcAttr(*exec.Cmd) {
	// Nothing to set off Linux, as explained above.
}

// endToolGroup does nothing here: there is no process group to end.
func endToolGroup(*exec.Cmd) {
	// The tool runs without a group off Linux; Wait reaps it alone.
}
