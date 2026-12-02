package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The gate's version check (Ruling 12 item 6; Task 8 and its round 2, the
// user's decision "Judge builds, opt-in for distros"): before video comes on,
// each of the two tools, ffmpeg and ffprobe (ffprobe reads every untrusted
// video first), prints its version through the sandboxed runner, and each
// must pass on its own.
//
//   - A release's own version (upstream's "8.1.3", a tag build's "n8.1.3")
//     is judged against the floor (ffmpegFloor); so is one a builder added a
//     suffix of its own to ("7.0.2-static", "8.1.2-dirty",
//     "9.1-essentials_build-www.gyan.dev", a git describe "n8.1.2-7-g…"),
//     by the upstream number before it.
//   - A distribution's package ("6.1.1-3ubuntu5", "5.1.6-0+deb12u1",
//     distroSuffixes) is not judged: distributions backport fixes without
//     changing the upstream number, so the number says nothing about them.
//     It runs only when the operator names its exact version in
//     video.accept_tool_version, vouching for the distribution's updates.
//   - No upstream number ("N-119000-g…", a master build), a token the gate
//     cannot read, or libraries other than those the tool was built with
//     (a shared-library mismatch: the program's number then says nothing of
//     the code that runs) is not judged either, and runs on the same terms.
//   - A version run that fails, its wait for a tool slot included, turns
//     video off: the check fails closed.

const (
	maxVersionLine = 200 // bytes of a version line kept for the log
	// maxAcceptedVersions and maxAcceptedVersionLen bound
	// video.accept_tool_version: one entry for each tool, each a version
	// token as -version prints it.
	maxAcceptedVersions   = 2
	maxAcceptedVersionLen = 64
)

// versionTimeout bounds a version run, its wait for a tool slot included;
// a variable, so a test can shorten it.
var versionTimeout = 5 * time.Second

// ffmpegFloor is the lowest ffmpeg release the gate lets video run on, and
// ffmpegFloorWhy what it carries: 8.1.3, the lowest release with the fixes
// for the memory-safety CVEs the bot's inputs can reach, as known on
// 2026-12-02 (the controller's corrected ruling for Task 8, from
// cve-ffmpeg-8.1.3-r0.md § 3, checked against the 8.1.3 source; it holds
// the backports of CVE-2026-52297 from 8.1.1 and -96611 from 8.1.2 too).
// CVE-2026-40962, the MOV demuxer's out-of-bounds write on a CENC subsample
// (mov is one of the formats the bot reads), is fixed from 8.1 on (n8.1),
// and in the 8.1 line CVE-2026-30997 from 8.1.1, -30999 from 8.1.2, and
// -30998, -58049, -66036, -66037 and -70628 to -70632 first in 8.1.3.
// 8.1.4 adds fixes for denial-of-service ones (CVE-2026-107678, -125183,
// -125185), which the sandbox, RLIMIT_CPU and the timeouts contain.
const (
	ffmpegFloor    = "8.1.3"
	ffmpegFloorWhy = "which carries the fixes for CVE-2026-40962, CVE-2026-30999 and others"
)

// The ways a tool's version can stand (judgeToolVersion).
type versionVerdict int

const (
	versionPasses versionVerdict = iota // a release at or above the floor
	versionBelow                        // a release below the floor
	versionDistro                       // a distribution's package: not judged
	versionUnread                       // no upstream number, an unreadable token, or mismatched libraries: not judged
)

// toolRelease is what a tool's -version output says (judgeToolVersion).
type toolRelease struct {
	tool    string // "ffmpeg" or "ffprobe"
	line    string // its first line, cut to maxVersionLine bytes, for the log
	token   string // its version as printed ("6.1.1-3ubuntu5"); "" when there is none
	verdict versionVerdict
	// why: for versionDistro, the distribution; for versionUnread, the
	// cause, for the log.
	why                 string
	major, minor, patch int // the upstream number, when there is one
}

// upstreamVersion reads the upstream number at the start of a version
// token: "n"? MAJOR.MINOR(.PATCH)?, no leading zero, and what follows it.
var upstreamVersion = regexp.MustCompile(`^n?(0|[1-9][0-9]{0,3})\.(0|[1-9][0-9]{0,3})(?:\.(0|[1-9][0-9]{0,3}))?(.*)$`)

// distroSuffixes are the version suffixes of distributions' packages, each
// matched against what follows the upstream number (its separator
// included), and the distribution it names in the log, with its article. A package's
// suffix in another form is judged by its number, as a builder's is.
var distroSuffixes = []struct {
	name string
	re   *regexp.Regexp
}{
	{"an Ubuntu", regexp.MustCompile(`^-[0-9]+ubuntu`)},                       // -3ubuntu5, -0ubuntu0.22.04.1
	{"a Debian", regexp.MustCompile(`[-+~]deb[0-9]+u[0-9]+`)},                 // -0+deb12u1, +deb13u1, ~deb12u1
	{"a Debian", regexp.MustCompile(`^-[0-9]+\+b[0-9]+$`)},                    // -1+b2, a binary rebuild
	{"a Debian", regexp.MustCompile(`\+dfsg`)},                                // +dfsg, a repacked source
	{"a Debian", regexp.MustCompile(`^-[0-9]+$`)},                             // -1, a package revision
	{"a Fedora or RHEL", regexp.MustCompile(`(^|[-.])(el|fc)[0-9]+([._]|$)`)}, // .el9, .fc41, -1.el9_4
	{"an Alpine", regexp.MustCompile(`^-r[0-9]+$`)},                           // -r0
}

// builderSeparators begin a builder's or a distribution's suffix.
const builderSeparators = "-+~_"

// libVersionLine reads one of -version's library lines: the version a
// library had when the tool was built, and the one it runs with.
var libVersionLine = regexp.MustCompile(`^(lib[a-z]+)\s+([0-9]+)\.\s*([0-9]+)\.\s*([0-9]+)\s*/\s*([0-9]+)\.\s*([0-9]+)\.\s*([0-9]+)\s*$`)

// judgeToolVersion reads tool's -version output out: its first line, which
// must be "<tool> version <token> …", its token, and its library lines.
func judgeToolVersion(tool, out string) toolRelease {
	first, rest, _ := strings.Cut(out, "\n")
	first = strings.TrimSpace(first)
	r := toolRelease{tool: tool, line: first[:min(len(first), maxVersionLine)], verdict: versionUnread}
	after, ok := strings.CutPrefix(first, tool+" version ")
	fields := strings.Fields(after)
	if !ok || len(fields) == 0 {
		r.why = "no version line"
		return r
	}
	r.token = fields[0][:min(len(fields[0]), maxAcceptedVersionLen)]
	if mismatch := libraryMismatch(rest); mismatch != "" {
		r.why = mismatch
		return r
	}
	m := upstreamVersion.FindStringSubmatch(fields[0])
	if m == nil {
		r.why = "no upstream version number"
		return r
	}
	for i, n := range []*int{&r.major, &r.minor, &r.patch} {
		if m[i+1] != "" {
			*n, _ = strconv.Atoi(m[i+1]) // at most four digits
		}
	}
	suffix := m[4]
	for _, d := range distroSuffixes {
		if suffix != "" && d.re.MatchString(suffix) {
			r.verdict, r.why = versionDistro, d.name
			return r
		}
	}
	if suffix != "" && !strings.ContainsRune(builderSeparators, rune(suffix[0])) {
		r.why = "an unreadable version"
		return r
	}
	r.verdict = versionPasses
	if belowFFmpegFloor(r) {
		r.verdict = versionBelow
	}
	return r
}

// libraryMismatch says which library of a -version output's (its lines
// after the first) runs at another version than the tool was built with,
// or "".
func libraryMismatch(lines string) string {
	for line := range strings.SplitSeq(lines, "\n") {
		m := libVersionLine.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		built, running := m[2]+"."+m[3]+"."+m[4], m[5]+"."+m[6]+"."+m[7]
		if built != running {
			return fmt.Sprintf("its %s is %s, not the %s it was built with", m[1], running, built)
		}
	}
	return ""
}

// belowFFmpegFloor reports whether release r is below ffmpegFloor: every
// release before 8.1.3, all of 8.0 and 7.x and below among them. 8.1.3 and
// later of 8.1, and every release from 8.2 on, pass. The floor takes in
// what minFFmpegMajor was (a release before 8 only warned): every release
// before 8 is below it, so it turns video off as an 8.1.2 does.
func belowFFmpegFloor(r toolRelease) bool {
	switch {
	case r.major != 8:
		return r.major < 8
	case r.minor != 1:
		return r.minor < 1
	}
	return r.patch < 3
}

// toolVersion runs `<tool> -hide_banner -version` once through runTool,
// within versionTimeout (its wait for a tool slot included) and in a fresh
// directory holding one empty file (the shape every run's input directory
// must have, Ruling 16 item 4), and returns what it printed.
func toolVersion(ctx context.Context, tool string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	dir, err := os.MkdirTemp("", "ffmpeg-version-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := os.WriteFile(filepath.Join(dir, "none"), nil, 0o600); err != nil {
		return "", err
	}
	out, err := runTool(ctx, tool, dir, "", []string{"-hide_banner", "-version"})
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(string(out)) == "" {
		return "", errors.New(tool + " -version printed nothing")
	}
	return string(out), nil
}

// acceptedVersionsKey is video.accept_tool_version's name, for the log.
const acceptedVersionsKey = "video.accept_tool_version"

// checkToolVersions runs the gate's version check once the self-test passed
// and reports whether video may come on: each of ffmpeg and ffprobe must
// pass the floor, or be a build the bot cannot judge that accepted names
// exactly (video.accept_tool_version). Every line it logs names its tool.
// A tool that turns video off logs why, with the key to set where setting
// it would help; an accepted one logs that the operator vouches for it;
// and a key no tool needed logs a warning, as it vouches for nothing.
func checkToolVersions(botID string, accepted []string) bool {
	on, vouched := true, false
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		out, err := gateVersion(context.Background(), tool)
		if err != nil {
			InfoLogger.Printf("[%s] video: could not read the %s version (%v); video watching is off", botID, tool, err)
			on = false
			continue
		}
		r := judgeToolVersion(tool, out)
		switch r.verdict {
		case versionPasses:
			InfoLogger.Printf("[%s] video: %q", botID, r.line)
		case versionBelow:
			note := ""
			if slices.Contains(accepted, r.token) {
				note = " (" + acceptedVersionsKey + " vouches only for a build the bot cannot judge, never for a release below the floor)"
			}
			InfoLogger.Printf("[%s] video: %s %s is below %s, %s; video watching is off%s", botID, tool, r.token, ffmpegFloor, ffmpegFloorWhy, note)
			on = false
		default:
			// Matched whole, never as a prefix or a pattern.
			if r.token != "" && slices.Contains(accepted, r.token) {
				InfoLogger.Printf("[%s] video: %q", botID, r.line)
				ErrorLogger.Printf("[%s] Warning: video: %s %s, %s, is accepted by %s: the bot cannot judge it, so you vouch that it carries "+
					"its distribution's or builder's security fixes (those of %s and later)", botID, tool, r.token, unjudged(r), acceptedVersionsKey, ffmpegFloor)
				vouched = true
				continue
			}
			InfoLogger.Printf("[%s] video: %s, %s, cannot be judged against %s; video watching is off%s",
				botID, named(r), unjudged(r), ffmpegFloor, acceptHint(r))
			on = false
		}
	}
	if on && !vouched && len(accepted) > 0 {
		ErrorLogger.Printf("[%s] Warning: video: %s is set, but ffmpeg and ffprobe pass the floor without it; it accepts nothing", botID, acceptedVersionsKey)
	}
	return on
}

// named is r's tool and its version token, quoted, for the log.
func named(r toolRelease) string {
	if r.token == "" {
		return r.tool
	}
	return r.tool + " " + strconv.Quote(r.token)
}

// unjudged says why r cannot be judged, for the log.
func unjudged(r toolRelease) string {
	if r.verdict == versionDistro {
		return r.why + " package, whose version does not show the fixes it carries"
	}
	return r.why
}

// acceptHint is what the off line of r, a tool the gate cannot judge, adds:
// the key that would accept its exact version, when it has one.
func acceptHint(r toolRelease) string {
	if r.token == "" {
		return ""
	}
	return fmt.Sprintf(" (to vouch for this exact build, set %s to %q)", acceptedVersionsKey, r.token)
}
