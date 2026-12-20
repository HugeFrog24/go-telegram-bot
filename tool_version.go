package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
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
//     the fixes the floor's releases carry (floorFixes). A token in one of
//     those forms is taken for a distribution's package whoever built it,
//     whatever its number ("8.1.2-20260101" has Debian's bare "-N" form).
//     A package's suffix in another form is judged by its number, as a
//     builder's is.
//   - No upstream number ("N-119000-g…", a master build), or a token the
//     gate cannot read, is not judged either, and runs on the same terms;
//     nor is a pre-release or snapshot marker ("~", "-dev", "-rc1"…), or a
//     suffix the gate cannot read ("8.1.3.4", "8.1.3x"), after a number
//     that would pass. After a number below its branch's floor, neither
//     changes anything: that is below, as the release is ("8.1.2~rc1",
//     "8.1.2.4", "8.1.2x"). So is a token the strict pattern refuses whose
//     number a loose read, after an epoch and any prefix without a digit,
//     finds below its branch's floor ("v8.1.2", "N7.1.1", "7:8.1.2",
//     "release-8.1.2", "FFmpeg-n8.1.2"; looseVersion). A prefix that holds a
//     digit ("x264-8.1.2") leaves the token unread.
//   - A build with the LCEVC decoder (lcevcEnable on its configuration
//     line, not disabled after it: builtWithLCEVC) is always off, whatever
//     its version: no opt-in accepts it.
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
	// video.accept_tool_version: one entry for each tool, each a key, a
	// version as -version prints it (with its libraries, for a mismatch:
	// acceptKey), compared whole. Real tokens are 50 bytes or less, and a
	// key naming all eight of a build's libraries as they run about 180
	// (Ubuntu 24.04's, swapped whole).
	maxAcceptedVersions   = 2
	maxAcceptedVersionLen = 256
)

// keyCharsOK reports whether s holds only the characters an entry of
// video.accept_tool_version may hold: printable ASCII, no space. validate
// refuses any other entry, and acceptHint offers no key that holds another.
func keyCharsOK(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r < '!' || r > '~' }) < 0
}

// versionTimeout bounds a version run, its wait for a tool slot included;
// a variable, so a test can shorten it.
var versionTimeout = 5 * time.Second

// branchFloors are the floor, by release branch: the first release of each
// branch that the gate lets video run on. Every release from
// openBranchMajor.openBranchMinor on passes; a branch this table does not
// name, and older than that (8.0, 7.x and older), never passes: the gate
// judges it below. REVIEW THIS TABLE AND openBranch WHENEVER THE FLOOR
// CHANGES (the controller's ruling for Task 8 round 3); floorText, the
// floor in words, is made from them. Each entry is a branch below
// openBranchMajor.openBranchMinor, and no branch has two:
// belowFFmpegFloor passes the open branch before it reads the table, and
// reads a branch's first entry alone, so an entry at or above it, or a
// second for a branch, would be named by floorText and never read. A test
// holds the table to both.
//
// The table is about the memory-safety fixes the bot's inputs can reach,
// and only those. As known on 2026-12-02 (cve-ffmpeg-8.1.3-r0.md, checked
// against the 8.1.3 source; NVD; Debian's tracker):
//   - 8.1.3 is the lowest 8.1 release with the fixes for the memory-safety
//     CVEs the bot's inputs can reach: CVE-2026-40962, the MOV demuxer's
//     out-of-bounds write on a CENC subsample (mov is one of the formats the
//     bot reads), fixed from 8.1 on (n8.1); -52297, the MOV demuxer's iacb,
//     from 8.1.1; -96611 (mov's HEIF) from 8.1.2. 8.1.3 also adds fixes the
//     bot does not rely on: for decoders and a parser the allowlists already
//     keep from the tools (-58049, RASC; -70628 to -70632, the dvbsub
//     parser, rscc, screenpresso, tiff, cfhd), for a tool and a filter
//     setting the bot does not use (-30998, zmqsend; -66036, hqdn3d under
//     -reinit_filter 0), for IAMF memory exhaustion through mov (-66037),
//     which RLIMIT_AS caps, and for -30999 (av_bprint_finalize, from
//     8.1.2), which Debian's tracker rates no security impact: a memory
//     leak in the ffmpeg command-line tool.
//   - 8.1.4 (2026-11-30) is the first 8.1 release with the fixes for three
//     denial-of-service CVEs the bot's inputs can reach: -107678, MOV's
//     pssh (release/8.1 cf5842c8, a cherry-pick of master 969c7eb0), and
//     -125183 (696b9f94) and -125185 (d42dd1bc), HEVC, each commit first
//     in n8.1.4 (cve-ffmpeg-8.1.3-r0.md). The sandbox, RLIMIT_CPU and the
//     timeouts contain them; the floor does not require them. The Docker
//     image's ffmpeg, Alpine 3.24's, is 8.1.4 as of 2026-12-03, so an image
//     built since with --no-cache carries them. Whether any 9.x release
//     carries them is unknown: NVD's "through 9.0.2" names the newest
//     release when it published them, before 9.0.3 existed, so it says
//     nothing of 9.0.3, and Debian's tracker lists its 9.1 package as open
//     to all three. Treat 9.x as lacking them.
//   - 9.0.2: NVD lists fixes for "FFmpeg before 8.1.3 and 9.x before 9.0.2"
//     (CVE-2026-125244, a VVC out-of-bounds write; -125267, an APAC heap
//     out-of-bounds write; -125174, -125209, -125228, -107660), so 9.0 and
//     9.0.1 lack fixes 8.1.3 has. None of them is reachable today (the
//     allowlists keep VVC, APAC and the rest from the tools); the floor
//     keeps 9.0 at 9.0.2 so that it carries what 8.1.3 does.
//   - 9.1 and later carry the memory-safety fixes above.
//   - A build with the LCEVC decoder is off on any branch (lcevcEnable).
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

// floorFixes is what the floor's releases carry that the bot relies on, the
// reachable memory-safety fixes, for the log.
const floorFixes = "CVE-2026-40962, CVE-2026-52297, CVE-2026-96611 and others"

// floorText is the floor in words, for the log, made from branchFloors and
// openBranchMajor.openBranchMinor as they stand: "8.1.3 or later of 8.1,
// 9.0.2 or later of 9.0, or 9.1 or later".
func floorText() string {
	var b strings.Builder
	for _, f := range branchFloors {
		fmt.Fprintf(&b, "%d.%d.%d or later of %d.%d, ", f.major, f.minor, f.patch, f.major, f.minor)
	}
	if b.Len() > 0 {
		b.WriteString("or ")
	}
	fmt.Fprintf(&b, "%d.%d or later", openBranchMajor, openBranchMinor)
	return b.String()
}

// lcevcEnable is the configure option that builds the LCEVC decoder in
// (liblcevc_dec), as a -version configuration line may print it.
// Configure reads "-" and "_" alike in an option's name (its option loop
// turns every "-" after the action into "_"), so "--enable-liblcevc-dec"
// and "--enable-liblcevc_dec" both build it. Its enhancement is applied
// inside the h264 and hevc decoders the allowlist lets run, so no
// allowlist keeps a video's enhancement data from it, and CVE-2026-125262,
// a heap overflow in libavcodec/lcevcdec.c, reaches it. Upstream fixed it
// on the 8.1 branch in 8.1.4 (release/8.1 d7a5ea2026, first in n8.1.4:
// cve-ffmpeg-8.1.3-r0.md), but the gate does not track which builds carry
// the fix: a build whose configuration line enables the decoder
// (builtWithLCEVC) is off, whatever its version, and no opt-in accepts it:
// the opt-in vouches for the floor's fixes, which do not cover it (the
// controller's ruling for Task 9; revisit when the floor moves to 8.1.4).
// The Docker image's Alpine build has no LCEVC decoder.
//
// The check reads the tool's own configuration line: a shared libavcodec
// built with the decoder, under a tool built without it, shows nothing
// there, and the library check (withLibraries) sees it only when its
// version differs from the one the tool was built with.
var lcevcEnable = regexp.MustCompile(`--enable-liblcevc[-_]dec`)

// lcevcDisable is the configure option that leaves the LCEVC decoder out,
// in either spelling, as a whole field (builtWithLCEVC).
var lcevcDisable = regexp.MustCompile(`^--disable-liblcevc[-_]dec$`)

// The ways a tool's version can stand (judgeToolVersion).
type versionVerdict int

const (
	versionPasses versionVerdict = iota // a release at or above its branch's floor
	versionBelow                        // a release below its branch's floor: always off
	versionDistro                       // a distribution's package: not judged
	versionUnread                       // no upstream number, a pre-release, an unreadable token, or mismatched libraries: not judged
	versionLCEVC                        // a build with the LCEVC decoder (builtWithLCEVC): always off, whatever its version
)

// toolRelease is what a tool's -version output says (judgeToolVersion).
type toolRelease struct {
	tool    string // "ffmpeg" or "ffprobe"
	line    string // its first line, cut to maxVersionLine bytes, for the log
	token   string // its version as printed, whole ("6.1.1-3ubuntu5"); "" when there is none
	verdict versionVerdict
	// why: for versionDistro, the distribution; for versionUnread, the
	// cause; for versionLCEVC, the option that builds the decoder in, as
	// its configuration line spells it: for the log.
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

// looseVersion reads, more loosely, the number in a token that
// upstreamVersion refuses: after an epoch ("7:"), if any, and a prefix that
// holds no digit, if any ("v", "N", "release-", "ffmpeg-", "FFmpeg-n",
// "x"), MAJOR.MINOR(.PATCH) with leading zeros ("v8.1.2", "N7.1.1",
// "7:8.1.2", "08.1.2", "release-8.1.2"). A token whose first digit does not
// begin MAJOR.MINOR gives none: one whose prefix holds a digit, in any
// script ("x264-8.1.2", "８.1.3"), since a number after it need not be the
// release's, and a master build's "N-119000-g…". The gate never lets a
// build run on it: it only finds a release below its branch's floor, which
// is then below, as the plain release is (blind r3 #1, blind t9 #2); a
// number that would pass leaves the token unread.
var looseVersion = regexp.MustCompile(`^(?:\d+:)?\P{Nd}*0*(\d+)\.0*(\d+)(?:\.0*(\d+))?`)

// looseRelease is the release looseVersion reads in token, and whether it
// reads one. A part too large for an int reads as the largest int, so the
// read never fails on a number's size: a readable major below the floor's
// branches is below ("v7.99999999999999999999.1"), and a number that would
// pass still leaves the token unread ("v9.99999999999999999999"; blind
// t9r2 #4).
func looseRelease(token string) (toolRelease, bool) {
	var r toolRelease
	m := looseVersion.FindStringSubmatch(token)
	if m == nil {
		return r, false
	}
	for i, n := range []*int{&r.major, &r.minor, &r.patch} {
		if m[i+1] == "" {
			continue
		}
		v, err := strconv.Atoi(m[i+1])
		if err != nil {
			// The part is ASCII digits alone, so the only error is its size.
			v = math.MaxInt
		}
		*n = v
	}
	return r, true
}

// debianName is distroSuffixes' name for Debian's forms.
const debianName = "a Debian"

// distroSuffixes are the version suffixes of distributions' packages, each
// matched against what follows the upstream number (its separator
// included), and the distribution it names in the log, with its article. A
// package's suffix in another form is judged by its number, as a builder's
// is. Debian's "+debNuM", "+dfsg" and "+really" count only at the
// suffix's start, and a stable update's "+debNuM" after a revision too:
// a "-" and one or more of Debian's revision characters (letters, digits,
// "+", "." and "~"), as in "-0+deb12u1", Raspberry Pi OS's
// "-0+rpt3+deb12u1" and deb-multimedia's "-dmo1+deb12u1". Fedora's and
// RHEL's ".elN" and ".fcN" count only at the suffix's start (".el9"), or
// after an RPM release: a "-" and one or more of RPM's release characters
// (letters, digits, ".", "_", "+", "~" and "^"; never a "-"), as in
// "-1.el9_4". So a suffix holding one of them after anything else
// ("8.1.2x+deb12u1", "8.1.2.4+dfsg", "8.1.2x.el9", "8.1.2x-1.fc41") is
// judged by its number.
var distroSuffixes = []struct {
	name string
	re   *regexp.Regexp
}{
	{"an Ubuntu", regexp.MustCompile(`^-[0-9]+ubuntu`)},                                       // -3ubuntu5, -0ubuntu0.22.04.1, -3ubuntu5+esm10
	{debianName, regexp.MustCompile(`^(-[0-9A-Za-z+.~]+)?[-+~]deb[0-9]+u[0-9]+`)},             // +deb13u1, ~deb12u1, after a revision -0+deb12u1, -0+rpt3+deb12u1, -dmo1+deb12u1
	{debianName, regexp.MustCompile(`^-[0-9]+\+b[0-9]+$`)},                                    // -1+b2, a binary rebuild
	{debianName, regexp.MustCompile(`^\+dfsg`)},                                               // +dfsg, a repacked source
	{debianName, regexp.MustCompile(`^\+really`)},                                             // +really8.0.2-1, a version that is really an older one
	{debianName, regexp.MustCompile(`^-[0-9]+$`)},                                             // -1, a package revision
	{"a Fedora or RHEL", regexp.MustCompile(`^(-[0-9A-Za-z._+~^]+)?\.(el|fc)[0-9]+([._]|$)`)}, // .el9, .fc41, after a release -1.el9_4, -1.fc41
	{"an Alpine", regexp.MustCompile(`^-r[0-9]+$`)},                                           // -r0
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
// must be "<tool> version <token> …", its token, its configuration line and
// its library lines. A build with the LCEVC decoder is off whatever its
// version. Then the number is judged first: below its branch's floor is off
// whatever else is true of the build, whatever follows the number (a
// pre-release marker, a suffix the gate cannot read) and whatever comes
// before it in a token the strict pattern refuses (looseVersion); a
// pre-release marker, an unreadable suffix or a library mismatch only keeps
// a number that would pass from being judged.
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
	if option, ok := builtWithLCEVC(rest); ok {
		r.verdict, r.why = versionLCEVC, option
		return r
	}
	m := upstreamVersion.FindStringSubmatch(r.token)
	if m == nil {
		return r.unnumbered(rest)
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
	case belowFFmpegFloor(r):
		// A pre-release of a release below its floor is older still, and a
		// suffix the gate cannot read leaves the number below (scoped r3 F1).
		r.verdict = versionBelow
		return r
	case !pre && suffix != "" && !strings.ContainsRune(builderSeparators, rune(suffix[0])):
		r.why = "an unreadable version"
		return r.withLibraries(rest)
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

// unnumbered judges r, whose token the strict pattern refuses, with lines,
// the -version output's lines after the first: below when a loose read
// finds a number below its branch's floor (looseVersion), else not judged.
func (r toolRelease) unnumbered(lines string) toolRelease {
	if l, ok := looseRelease(r.token); ok && belowFFmpegFloor(l) {
		r.major, r.minor, r.patch, r.verdict = l.major, l.minor, l.patch, versionBelow
		return r
	}
	r.why = "no upstream version number"
	return r.withLibraries(lines)
}

// builtWithLCEVC reports whether one of the -version output's lines after
// the first, lines, is a configuration line that builds the LCEVC decoder
// in, and the option that does, as the line spells it. As configure reads
// its options, the last of an enable and a disable wins. An enable
// (lcevcEnable) counts wherever it appears on the line, even inside
// another option's quoted value: the check fails closed. A disable
// (lcevcDisable) counts only as a bare field, as configure prints the
// options it was given (bareFields): never inside a quoted value, and
// never with anything after "dec". An output with no configuration line
// says nothing of it.
func builtWithLCEVC(lines string) (string, bool) {
	for line := range strings.SplitSeq(lines, "\n") {
		conf, ok := strings.CutPrefix(strings.TrimSpace(line), "configuration:")
		if !ok {
			continue
		}
		enables := lcevcEnable.FindAllStringIndex(conf, -1)
		if len(enables) == 0 {
			continue
		}
		disabled := -1 // where the last disable starts
		for _, f := range bareFields(conf) {
			if lcevcDisable.MatchString(conf[f[0]:f[1]]) {
				disabled = f[0]
			}
		}
		if last := enables[len(enables)-1]; last[0] > disabled {
			return conf[last[0]:last[1]], true
		}
	}
	return "", false
}

// bareFields are the [start, end) offsets in s of the fields a shell would
// split it into (at whitespace outside quotes; a backslash escapes the next
// character outside single quotes) that hold no quote and no backslash: the
// options configure prints as given, unquoted. A field with a quoted part,
// such as a value configure quoted ("--extra-cflags='-O2 -g'"), or one an
// unclosed quote runs on to the end of s, is never bare.
func bareFields(s string) [][2]int {
	var fields [][2]int
	var quote rune
	start, bare, escaped := -1, true, false
	end := func(i int) {
		if start >= 0 && bare {
			fields = append(fields, [2]int{start, i})
		}
		start, bare = -1, true
	}
	for i, c := range s {
		if shellSplits(&quote, &escaped, c) {
			end(i)
			continue
		}
		if start < 0 {
			start = i
		}
		bare = bare && !strings.ContainsRune(`'"\`, c)
	}
	end(len(s))
	return fields
}

// shellSplits moves a shell's quoting state, the quote it is inside (0 for
// none) and whether the last character escapes this one, past c, and
// reports whether c is whitespace that ends a field.
func shellSplits(quote *rune, escaped *bool, c rune) bool {
	switch {
	case *escaped:
		*escaped = false
	case *quote != 0:
		if c == *quote {
			*quote = 0
		} else {
			*escaped = c == '\\' && *quote == '"'
		}
	case c == '\'' || c == '"':
		*quote = c
	case c == '\\':
		*escaped = true
	default:
		return unicode.IsSpace(c)
	}
	return false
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
// It is a key only when r is keyable.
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

// keyable reports whether r has a key an entry can name (acceptKey): it has
// a token, and its token holds no "@". The "@" is the key's, before the
// libraries: a token holding one would share its key with another build's
// (the token "8.1.3@libavformat=62.3.100" on the libraries it was built
// with, and 8.1.3 running on libavformat 62.3.100), so no entry accepts
// such a token, and its off line says why (acceptHint). It is refused, not
// escaped: a build the gate cannot key stays off, and a key keeps one
// spelling, the one the log gives.
func (r toolRelease) keyable() bool {
	return r.token != "" && !strings.Contains(r.token, "@")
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
// nothing logs a warning where warnUnaccepting says (not one naming a
// release below its branch's floor, a build with the LCEVC decoder, or a
// build it cannot judge whose version holds an "@", which that build's
// off line explains). Its version reads run under ctx, the process's run
// (resolveVideo): once the process has stopped by a read's end, it
// returns ctx's error, and logs nothing for that read, for a tool after
// it, or for the key.
func checkToolVersions(ctx context.Context, botID string, accepted []string) (bool, error) {
	on := true
	seen := map[string]bool{}     // the entries that accepted a tool's build, or that markNamed marked
	passed := map[string]string{} // the version of each build that passed, and its tool
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		out, err := gateVersion(ctx, tool)
		if ctx.Err() != nil {
			return false, ctx.Err() // the process's stop, not the tool: no line
		}
		if err != nil {
			InfoLogger.Printf("[%s] video: could not read the %s version (%v); video watching is off", botID, tool, err)
			on = false
			continue
		}
		r := judgeToolVersion(tool, out)
		switch r.verdict {
		case versionPasses:
			InfoLogger.Printf("[%s] video: %q", botID, r.line)
			passed[r.token] = tool
		case versionBelow:
			InfoLogger.Printf("[%s] video: %s %s is below the floor (%s), whose releases carry the fixes for %s; video watching is off%s",
				botID, tool, logToken(r.token), floorText(), floorFixes, neverNote(r, accepted, seen, "a release below its branch's floor"))
			on = false
		case versionLCEVC:
			InfoLogger.Printf("[%s] video: %s %s is built with the LCEVC decoder (%s): CVE-2026-125262, a heap overflow in it, is "+
				"reachable through H.264 and HEVC videos, past the decoder allowlist, and the bot does not track which builds carry its fix "+
				"(upstream's 8.1 branch has it from 8.1.4); video watching is off: use a build without the LCEVC decoder%s", botID, tool, logToken(r.token), r.why, neverNote(r, accepted, seen, "a build with the LCEVC decoder"))
			on = false
		default:
			// Matched whole, never as a prefix or a pattern.
			if key := r.acceptKey(); r.keyable() && slices.Contains(accepted, key) {
				InfoLogger.Printf("[%s] video: %q", botID, r.line)
				ErrorLogger.Printf("[%s] Warning: video: %s %s, %s, is accepted by %s: the bot cannot judge it, so you vouch that it carries "+
					"the fixes the floor's releases carry (%s)", botID, tool, logToken(key), unjudged(r), acceptedVersionsKey, floorFixes)
				seen[key] = true
				continue
			}
			if strings.Contains(r.token, "@") {
				// No key accepts it (keyable), and the off line below says
				// so: an entry naming it is explained, not warned of.
				markNamed(r, accepted, seen)
			}
			InfoLogger.Printf("[%s] video: %s, %s, cannot be judged against the floor (%s); video watching is off%s",
				botID, named(r), unjudged(r), floorText(), acceptHint(r))
			on = false
		}
	}
	warnUnaccepting(botID, accepted, seen, passed, on)
	return on, nil
}

// neverNote is what the off line of r, a build no key accepts (a release
// below its branch's floor, or one with the LCEVC decoder: what), adds when
// accepted names it (markNamed): that the key never vouches for such a
// build. It marks those entries seen.
func neverNote(r toolRelease, accepted []string, seen map[string]bool, what string) string {
	if !markNamed(r, accepted, seen) {
		return ""
	}
	return " (" + acceptedVersionsKey + " vouches only for a build the bot cannot judge, never for " + what + ")"
}

// markNamed marks seen each entry of accepted that names r (its version,
// alone or with libraries after an "@", as acceptKey names them), and
// reports whether one did. Its callers pass a release below its branch's
// floor or a build with the LCEVC decoder (neverNote), and a build the
// gate cannot judge whose version holds an "@" (checkToolVersions): no
// entry accepts any of them, and the build's off line says why
// (neverNote's note, or acceptHint's), so warnUnaccepting does not warn of
// such an entry.
func markNamed(r toolRelease, accepted []string, seen map[string]bool) bool {
	found := false
	for _, entry := range accepted {
		if entry == r.token || strings.HasPrefix(entry, r.token+"@") {
			seen[entry] = true
			found = true
		}
	}
	return found
}

// warnUnaccepting warns of what in accepted accepts nothing, given the
// entries seen (each named a tool's build and accepted it, or markNamed
// marked it, as that tool's off line explains it),
// the versions of the builds that passed the floor (passed, each with its
// tool) and whether video came on: the whole key, when both tools pass
// without it; else, beside an entry seen, each entry not seen: as naming a
// build that passes without it when it is the version of one that passed,
// else as naming neither tool's build.
func warnUnaccepting(botID string, accepted []string, seen map[string]bool, passed map[string]string, on bool) {
	if len(seen) == 0 {
		if on && len(accepted) > 0 {
			ErrorLogger.Printf("[%s] Warning: video: %s is set, but ffmpeg and ffprobe pass the floor without it; it accepts nothing", botID, acceptedVersionsKey)
		}
		return
	}
	for _, entry := range accepted {
		if seen[entry] {
			continue
		}
		if tool, ok := passed[entry]; ok {
			ErrorLogger.Printf("[%s] Warning: video: %s's entry %q is %s's build, which passes the floor without it: it accepts nothing",
				botID, acceptedVersionsKey, logToken(entry), tool)
			continue
		}
		ErrorLogger.Printf("[%s] Warning: video: %s's entry %q is neither ffmpeg's nor ffprobe's build as the log names it: it accepts nothing",
			botID, acceptedVersionsKey, logToken(entry))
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
// one an entry of the key can be (validate's rule: its length, and
// keyCharsOK; and a token without an "@", keyable), else why it has none.
func acceptHint(r toolRelease) string {
	key := r.acceptKey()
	switch {
	case r.token == "":
		return ""
	case len(key) > maxAcceptedVersionLen:
		what := "the version"
		if len(r.libs) > 0 {
			what = "the version and its libraries"
		}
		return fmt.Sprintf(" (its key, %s, is %d bytes, more than the %d %s takes, so it cannot be vouched for)",
			what, len(key), maxAcceptedVersionLen, acceptedVersionsKey)
	case !keyCharsOK(key):
		return fmt.Sprintf(" (its version holds characters other than the printable ASCII %s takes, so it cannot be vouched for)", acceptedVersionsKey)
	case !r.keyable():
		return fmt.Sprintf(" (its version holds an \"@\", which %s's keys keep for the libraries, so it cannot be vouched for)", acceptedVersionsKey)
	}
	return fmt.Sprintf(" (only if this exact build carries the fixes the floor's releases carry, %s, may you vouch for it: set %s to %q)",
		floorFixes, acceptedVersionsKey, key)
}
