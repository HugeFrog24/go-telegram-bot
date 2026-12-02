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

// The gate's version check (Ruling 12 item 6; Task 8 and its rounds 2 and
// 3, the user's decision "Judge builds, opt-in for distros"): before video
// comes on, each of the two tools, ffmpeg and ffprobe (ffprobe reads every
// untrusted video first), prints its version through the sandboxed runner,
// and each must pass on its own.
//
//   - A release's own version (upstream's "8.1.3", a tag build's "n8.1.3")
//     is judged against its branch's floor (branchFloors); so is one a
//     builder added a suffix of its own to ("7.0.2-static", "8.1.2-dirty",
//     "9.1-essentials_build-www.gyan.dev", a git describe "n8.1.2-7-g…"),
//     by the upstream number before it. A number below its branch's floor
//     is always off: no opt-in accepts it, whatever its libraries.
//   - A distribution's package in one of distroSuffixes' forms
//     ("6.1.1-3ubuntu5", "5.1.6-0+deb12u1") is not judged: distributions
//     backport fixes without changing the upstream number, so the number
//     says nothing about them. It runs only when the operator names its
//     exact version in video.accept_tool_version, vouching that it carries
//     the fixes the floor's releases carry (floorFixes). A package's suffix
//     in another form is judged by its number, as a builder's is.
//   - No upstream number ("N-119000-g…", a master build), or a token the
//     gate cannot read, is not judged either, and runs on the same terms;
//     nor is a pre-release or snapshot marker ("~", "-dev", "-rc1"…) after
//     a number that would pass. After a number below its branch's floor,
//     the marker changes nothing: that is below, as the release is.
//   - A number that would pass but whose libraries are other than those the
//     tool was built with (a shared-library mismatch, as -version prints
//     them) is not judged either: the number then says nothing of the code
//     that runs. Vouching for it names its run-time libraries too
//     (acceptKey), so other libraries are never accepted by the same key.
//   - A version run that fails, its wait for a tool slot included, turns
//     video off: the check fails closed.

const (
	maxVersionLine = 200 // bytes of a version line kept for the log
	// maxAcceptedVersions and maxAcceptedVersionLen bound
	// video.accept_tool_version: one entry for each tool, each a version
	// as -version prints it (with its libraries, for a mismatch), compared
	// whole; real tokens are 50 bytes or less.
	maxAcceptedVersions   = 2
	maxAcceptedVersionLen = 128
)

// versionTimeout bounds a version run, its wait for a tool slot included;
// a variable, so a test can shorten it.
var versionTimeout = 5 * time.Second

// branchFloors are the floor, by release branch: the first release of each
// branch that the gate lets video run on. Every release from
// openBranchMajor.openBranchMinor on passes; a branch this table does not
// name, and older than that (8.0, 7.x and older), never passes: the gate
// judges it below. REVIEW THIS TABLE, openBranch and floorText WHENEVER THE
// FLOOR CHANGES (the controller's ruling for Task 8 round 3).
//
// As known on 2026-12-02 (cve-ffmpeg-8.1.3-r0.md § 3, checked against the
// 8.1.3 source; NVD):
//   - 8.1.3 is the lowest 8.1 release with the fixes for the memory-safety
//     CVEs the bot's inputs can reach: CVE-2026-40962, the MOV demuxer's
//     out-of-bounds write on a CENC subsample (mov is one of the formats the
//     bot reads), fixed from 8.1 on (n8.1); -52297, the MOV demuxer's iacb,
//     from 8.1.1; -96611 (mov's HEIF) and -30999 (av_bprint_finalize) from
//     8.1.2. 8.1.3 also adds fixes for decoders and a parser the allowlists
//     already keep from the tools (-58049, RASC; -70628 to -70632, the
//     dvbsub parser, rscc, screenpresso, tiff, cfhd), for a tool and a
//     filter setting the bot does not use (-30998, zmqsend; -66036, hqdn3d
//     under -reinit_filter 0), and for IAMF memory exhaustion through mov
//     (-66037), which RLIMIT_AS caps. 8.1.4 adds fixes for denial-of-service
//     ones (-107678, -125183, -125185), which the sandbox, RLIMIT_CPU and
//     the timeouts contain.
//   - 9.0.2: NVD lists fixes for "FFmpeg before 8.1.3 and 9.x before 9.0.2"
//     (CVE-2026-125244, a VVC out-of-bounds write; -125267, an APAC heap
//     out-of-bounds write; -125174, -125209, -125228, -107660), so 9.0 and
//     9.0.1 lack fixes 8.1.3 has. None of them is reachable today (the
//     allowlists keep VVC, APAC and the rest from the tools); the floor
//     keeps 9.0 at 9.0.2 so that it carries what 8.1.3 does.
//   - 9.1 and later carry them all.
//   - 8.0, 7.x and older: NVD gives CVE-2026-40962 as "FFmpeg before 8.1",
//     and the gate does not track which of their later point releases carry
//     a backport of its fix, or of the others, so it judges them all below.
var branchFloors = []struct{ major, minor, patch int }{
	{8, 1, 3},
	{9, 0, 2},
}

// openBranchMajor and openBranchMinor are the first branch every release of
// which passes (branchFloors).
const openBranchMajor, openBranchMinor = 9, 1

// floorText is branchFloors in words, and floorFixes what the floor's
// releases carry that the bot relies on, for the log.
const (
	floorText  = "8.1.3 or later of 8.1, 9.0.2 or later of 9.0, or 9.1 or later"
	floorFixes = "CVE-2026-40962, CVE-2026-52297, CVE-2026-96611, CVE-2026-30999 and others"
)

// The ways a tool's version can stand (judgeToolVersion).
type versionVerdict int

const (
	versionPasses versionVerdict = iota // a release at or above its branch's floor
	versionBelow                        // a release below its branch's floor: always off
	versionDistro                       // a distribution's package: not judged
	versionUnread                       // no upstream number, a pre-release, an unreadable token, or mismatched libraries: not judged
)

// toolRelease is what a tool's -version output says (judgeToolVersion).
type toolRelease struct {
	tool    string // "ffmpeg" or "ffprobe"
	line    string // its first line, cut to maxVersionLine bytes, for the log
	token   string // its version as printed, whole ("6.1.1-3ubuntu5"); "" when there is none
	verdict versionVerdict
	// why: for versionDistro, the distribution; for versionUnread, the
	// cause, for the log.
	why string
	// libs are its libraries that run at another version than it was built
	// with, in the order -version prints them, when its number is not
	// judged below its floor.
	libs                []libraryVersion
	major, minor, patch int // the upstream number, when there is one
}

// libraryVersion is one library a tool was built with at one version and
// runs with at another.
type libraryVersion struct {
	name, built, running string
}

// upstreamVersion reads the upstream number at the start of a version
// token: "n"? MAJOR.MINOR(.PATCH)?, no leading zero, and what follows it.
var upstreamVersion = regexp.MustCompile(`^n?(0|[1-9][0-9]{0,3})\.(0|[1-9][0-9]{0,3})(?:\.(0|[1-9][0-9]{0,3}))?(.*)$`)

// debianName is distroSuffixes' name for Debian's forms.
const debianName = "a Debian"

// distroSuffixes are the version suffixes of distributions' packages, each
// matched against what follows the upstream number (its separator
// included), and the distribution it names in the log, with its article. A
// package's suffix in another form is judged by its number, as a builder's
// is.
var distroSuffixes = []struct {
	name string
	re   *regexp.Regexp
}{
	{"an Ubuntu", regexp.MustCompile(`^-[0-9]+ubuntu`)},                       // -3ubuntu5, -0ubuntu0.22.04.1, -3ubuntu5+esm10
	{debianName, regexp.MustCompile(`[-+~]deb[0-9]+u[0-9]+`)},                 // -0+deb12u1, +deb13u1, ~deb12u1
	{debianName, regexp.MustCompile(`^-[0-9]+\+b[0-9]+$`)},                    // -1+b2, a binary rebuild
	{debianName, regexp.MustCompile(`\+dfsg`)},                                // +dfsg, a repacked source
	{debianName, regexp.MustCompile(`\+really`)},                              // +really8.0.2-1, a version that is really an older one
	{debianName, regexp.MustCompile(`^-[0-9]+$`)},                             // -1, a package revision
	{"a Fedora or RHEL", regexp.MustCompile(`(^|[-.])(el|fc)[0-9]+([._]|$)`)}, // .el9, .fc41, -1.el9_4
	{"an Alpine", regexp.MustCompile(`^-r[0-9]+$`)},                           // -r0
}

// preRelease is a suffix that marks a pre-release or a snapshot, whose
// number overstates its code: a "~" anywhere (it sorts before the release
// in Debian's order), or a dev, rc, pre, alpha, beta, snapshot or git
// marker right after its separator ("-dev", "-rc1", ".rc1", "~rc1",
// "_beta1", a git describe "n9.1-dev-3-g…"), in any case. It only keeps a
// number that would pass from being judged: one below its branch's floor
// is below, whatever follows it.
var preRelease = regexp.MustCompile(`(?i)~|^[-._+](dev|rc|pre|alpha|beta|snapshot|git)`)

// builderSeparators begin a builder's or a distribution's suffix.
const builderSeparators = "-+~_"

// libVersionLine reads one of -version's library lines: the version a
// library had when the tool was built, and the one it runs with.
var libVersionLine = regexp.MustCompile(`^(lib[a-z]+)\s+([0-9]+)\.\s*([0-9]+)\.\s*([0-9]+)\s*/\s*([0-9]+)\.\s*([0-9]+)\.\s*([0-9]+)\s*$`)

// judgeToolVersion reads tool's -version output out: its first line, which
// must be "<tool> version <token> …", its token, and its library lines. The
// number is judged first: below its branch's floor is off whatever else is
// true of the build; a pre-release marker or a library mismatch only keeps a
// number that would pass from being judged.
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
	r.token = fields[0]
	m := upstreamVersion.FindStringSubmatch(r.token)
	if m == nil {
		r.why = "no upstream version number"
		return r.withLibraries(rest)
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
			return r.withLibraries(rest)
		}
	}
	pre := preRelease.MatchString(suffix)
	switch {
	case !pre && suffix != "" && !strings.ContainsRune(builderSeparators, rune(suffix[0])):
		r.why = "an unreadable version"
		return r.withLibraries(rest)
	case belowFFmpegFloor(r):
		// A pre-release of a release below its floor is older still.
		r.verdict = versionBelow
		return r
	case pre:
		r.why = "a pre-release or snapshot"
		return r.withLibraries(rest)
	}
	r.verdict = versionPasses
	if r = r.withLibraries(rest); len(r.libs) > 0 {
		r.verdict, r.why = versionUnread, "a release whose libraries are not those it was built with"
	}
	return r
}

// withLibraries is r with the libraries of the -version output's lines after
// the first that run at another version than the tool was built with (libs).
func (r toolRelease) withLibraries(lines string) toolRelease {
	for line := range strings.SplitSeq(lines, "\n") {
		m := libVersionLine.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		lib := libraryVersion{name: m[1], built: m[2] + "." + m[3] + "." + m[4], running: m[5] + "." + m[6] + "." + m[7]}
		if lib.built != lib.running {
			r.libs = append(r.libs, lib)
		}
	}
	return r
}

// belowFFmpegFloor reports whether release r is below its branch's floor
// (branchFloors): every release of 8.0, 7.x and older, and of any branch
// before 9.1 the table does not name; 8.1 before 8.1.3; 9.0 before 9.0.2.
// The floor takes in what minFFmpegMajor was (a release before 8 only
// warned): every release before 8 is below it.
func belowFFmpegFloor(r toolRelease) bool {
	if r.major > openBranchMajor || r.major == openBranchMajor && r.minor >= openBranchMinor {
		return false
	}
	for _, b := range branchFloors {
		if r.major == b.major && r.minor == b.minor {
			return r.patch < b.patch
		}
	}
	return true
}

// acceptKey is what video.accept_tool_version must name to vouch for r, a
// build the gate cannot judge: its whole token, and, when its libraries are
// not those it was built with, each of them as it runs, after an "@":
// "8.1.3@libavformat=62.3.100", or "…@libavformat=62.3.100,libavcodec=62.11.100".
func (r toolRelease) acceptKey() string {
	if len(r.libs) == 0 {
		return r.token
	}
	parts := make([]string, len(r.libs))
	for i, l := range r.libs {
		parts[i] = l.name + "=" + l.running
	}
	return r.token + "@" + strings.Join(parts, ",")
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
// pass its branch's floor, or be a build the bot cannot judge that accepted
// names exactly (acceptKey; video.accept_tool_version). Every line it logs
// names its tool. A tool that turns video off logs why, and, where vouching
// for it would help, what that vouches for and the key to set; an accepted
// one logs that the operator vouches for it; and an entry that accepts
// nothing logs a warning.
func checkToolVersions(botID string, accepted []string) bool {
	on := true
	seen := map[string]bool{} // the entries that name a tool's build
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
			InfoLogger.Printf("[%s] video: %s %s is below the floor (%s), whose releases carry the fixes for %s; video watching is off%s",
				botID, tool, logToken(r.token), floorText, floorFixes, belowNote(r, accepted, seen))
			on = false
		default:
			// Matched whole, never as a prefix or a pattern.
			if key := r.acceptKey(); r.token != "" && slices.Contains(accepted, key) {
				InfoLogger.Printf("[%s] video: %q", botID, r.line)
				ErrorLogger.Printf("[%s] Warning: video: %s %s, %s, is accepted by %s: the bot cannot judge it, so you vouch that it carries "+
					"the fixes the floor's releases carry (%s)", botID, tool, logToken(key), unjudged(r), acceptedVersionsKey, floorFixes)
				seen[key] = true
				continue
			}
			InfoLogger.Printf("[%s] video: %s, %s, cannot be judged against the floor (%s); video watching is off%s",
				botID, named(r), unjudged(r), floorText, acceptHint(r))
			on = false
		}
	}
	warnUnaccepting(botID, accepted, seen, on)
	return on
}

// belowNote is what the off line of r, a release below its branch's floor,
// adds when accepted names it (its version, alone or with libraries): that
// the key never vouches for such a release. It marks those entries seen.
func belowNote(r toolRelease, accepted []string, seen map[string]bool) string {
	note := ""
	for _, entry := range accepted {
		if entry == r.token || strings.HasPrefix(entry, r.token+"@") {
			note = " (" + acceptedVersionsKey + " vouches only for a build the bot cannot judge, never for a release below its branch's floor)"
			seen[entry] = true
		}
	}
	return note
}

// warnUnaccepting warns of what in accepted accepts nothing, given the
// entries that named a tool's build (accepted it, or named a release below
// its floor, which its off line explains) and whether video came on: the
// whole key, when both tools pass without it; else each entry that named
// neither tool's build, beside one that did.
func warnUnaccepting(botID string, accepted []string, seen map[string]bool, on bool) {
	if len(seen) == 0 {
		if on && len(accepted) > 0 {
			ErrorLogger.Printf("[%s] Warning: video: %s is set, but ffmpeg and ffprobe pass the floor without it; it accepts nothing", botID, acceptedVersionsKey)
		}
		return
	}
	for _, entry := range accepted {
		if !seen[entry] {
			ErrorLogger.Printf("[%s] Warning: video: %s's entry %q is neither ffmpeg's nor ffprobe's build as the log names it: it accepts nothing",
				botID, acceptedVersionsKey, logToken(entry))
		}
	}
}

// logToken is a version, or an accepted key, cut to maxAcceptedVersionLen
// bytes for the log alone: it is always compared whole.
func logToken(s string) string {
	if len(s) <= maxAcceptedVersionLen {
		return s
	}
	return s[:maxAcceptedVersionLen] + "…"
}

// named is r's tool and its version token, quoted, for the log.
func named(r toolRelease) string {
	if r.token == "" {
		return r.tool
	}
	return r.tool + " " + strconv.Quote(logToken(r.token))
}

// unjudged says why r cannot be judged, for the log.
func unjudged(r toolRelease) string {
	why := r.why
	if r.verdict == versionDistro {
		why += " package, whose version does not show the fixes it carries"
	}
	for _, l := range r.libs {
		why += fmt.Sprintf(", its %s %s, not the %s it was built with", l.name, l.running, l.built)
	}
	return why
}

// acceptHint is what the off line of r, a tool the gate cannot judge, adds:
// what vouching for it means, and the key that would accept it, when it has
// one the key can hold.
func acceptHint(r toolRelease) string {
	key := r.acceptKey()
	switch {
	case r.token == "":
		return ""
	case len(key) > maxAcceptedVersionLen:
		return fmt.Sprintf(" (its version is longer than the %d bytes %s takes, so it cannot be vouched for)", maxAcceptedVersionLen, acceptedVersionsKey)
	}
	return fmt.Sprintf(" (only if this exact build carries the fixes the floor's releases carry, %s, may you vouch for it: set %s to %q)",
		floorFixes, acceptedVersionsKey, key)
}
