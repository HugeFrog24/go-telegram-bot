package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gateVersionStubbed is whether a test stands in for the gate's version runs
// (stubVersions): videoGateBot then accepts none of the real tools' versions.
var gateVersionStubbed bool

// versionOutput is a tool's -version output as a stand-in prints it: its
// version line with token, a build line, and its library lines, libs, or,
// with none given, two whose versions match.
func versionOutput(tool, token string, libs ...string) string {
	if len(libs) == 0 {
		libs = []string{"libavutil      60.  8.100 / 60.  8.100", "libavformat    62.  3.100 / 62.  3.100"}
	}
	lines := append([]string{tool + " version " + token + " Copyright (c) 2000-2026 the FFmpeg developers", "built with gcc 15.2.0"}, libs...)
	return strings.Join(lines, "\n") + "\n"
}

// stubVersions stands in for the gate's version runs for one test: run gives
// each tool's output or error. It counts the runs.
func stubVersions(t *testing.T, run func(tool string) (string, error)) *atomic.Int32 {
	t.Helper()
	prev, prevStubbed := gateVersion, gateVersionStubbed
	t.Cleanup(func() { gateVersion, gateVersionStubbed = prev, prevStubbed })
	var runs atomic.Int32
	gateVersion = func(_ context.Context, tool string) (string, error) {
		runs.Add(1)
		return run(tool)
	}
	gateVersionStubbed = true
	return &runs
}

// tokens is a stand-in for both tools printing ffmpeg's and ffprobe's tokens.
func tokens(ffmpeg, ffprobe string) func(string) (string, error) {
	return func(tool string) (string, error) {
		if tool == "ffmpeg" {
			return versionOutput(tool, ffmpeg), nil
		}
		return versionOutput(tool, ffprobe), nil
	}
}

// testAcceptedTools is what the test's video block accepts for the real
// ffmpeg and ffprobe on PATH (videoGateBot): the key of each that the gate
// cannot judge (a distribution's package, as Ubuntu's in CI and in
// gtb-test-ubuntu; with its libraries, should they differ from its build's:
// acceptKey), read by running it directly; nil where the gate judges both,
// or where they are not there to run.
func testAcceptedTools(t *testing.T) acceptedVersions {
	t.Helper()
	var accept acceptedVersions
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		bin, err := exec.LookPath(tool)
		if err != nil {
			return nil
		}
		out, err := exec.Command(bin, "-hide_banner", "-version").Output() // #nosec G204 -- the test host's own tool
		if err != nil {
			continue
		}
		r := judgeToolVersion(tool, string(out))
		if key := r.acceptKey(); (r.verdict == versionDistro || r.verdict == versionUnread) && r.token != "" && !slices.Contains(accept, key) {
			accept = append(accept, key)
		}
	}
	return accept
}

// videoLines are the lines of a test's log that the video gate wrote.
func videoLines(logged string) []string {
	var lines []string
	for line := range strings.SplitSeq(logged, "\n") {
		if strings.Contains(line, "] video: ") {
			lines = append(lines, line)
		}
	}
	return lines
}

// linesWith are the lines of logged that hold part.
func linesWith(logged, part string) []string {
	var lines []string
	for line := range strings.SplitSeq(logged, "\n") {
		if strings.Contains(line, part) {
			lines = append(lines, line)
		}
	}
	return lines
}

// The verdicts of a version's token (Task 8 rounds 2 and 3, "Judge builds,
// opt-in for distros"): a release's own number, and a builder's suffix after
// it, judged against its branch's floor; each distribution's form, not
// judged; no upstream number, a pre-release or snapshot, or an unreadable
// token, not judged. The blind r2 review's token battery is among them.
func TestJudgeToolVersion(t *testing.T) {
	const (
		pass, below, distro, unread = versionPasses, versionBelow, versionDistro, versionUnread
	)
	const pre = "a pre-release or snapshot"
	for _, tc := range []struct {
		token   string
		verdict versionVerdict
		why     string
	}{
		// Releases, and builders' suffixes, judged by the upstream number
		// against their branch's floor (branchFloors).
		{"8.1.3", pass, ""},
		{"n8.1.3", pass, ""},
		{"8.1.4", pass, ""},
		{"8.1.10", pass, ""},
		{"9.0.2", pass, ""},
		{"9.0.3", pass, ""},
		{"9.1", pass, ""},
		{"9.2", pass, ""},
		{"10.0.1", pass, ""},
		{"9999.0", pass, ""},
		{"8.1.2", below, ""},
		{"8.1", below, ""},
		{"9.0", below, ""},
		{"9.0.1", below, ""},
		{"n9.0.1", below, ""},
		{"9.0.1-static", below, ""},
		{"8.0.4", below, ""},
		{"8.0.3", below, ""},
		{"n8.0.1", below, ""},
		{"7.1.6", below, ""},
		{"7.1", below, ""},
		{"8.2", below, ""},
		{"8.10.0", below, ""},
		{"9.0.2-essentials_build-www.gyan.dev", pass, ""},
		{"9.1-full_build-www.gyan.dev", pass, ""},
		{"8.1.3-static", pass, ""},
		{"n8.1.3-12-gabcdef0123", pass, ""},
		{"8.1.3_custom", pass, ""},
		{"8.1.3-", pass, ""},
		{"8.1.3_", pass, ""},
		{"8.1.3+", pass, ""},
		{"8.1.3-2.1", pass, ""},
		{"8.1.3-0.1", pass, ""},
		{"8.1.3-1build1", pass, ""},
		{"8.1.3-1.1", pass, ""},
		{"8.1.3-lp160.1.1", pass, ""},
		{"8.1.3-150600.1.1", pass, ""},
		{"7.0.2-static", below, ""},
		{"n7.1.1-56-gc2184b65d2-20250501", below, ""},
		{"7.1.1-Jellyfin", below, ""},
		{"n8.1.2-7-gdeadbeef", below, ""},
		{"8.1.2-dirty", below, ""},
		{"8.0.1-tessus", below, ""},
		{"7.1.1-1.1", below, ""},
		// Distributions' packages: one per form of distroSuffixes.
		{"6.1.1-3ubuntu5", distro, "an Ubuntu"},
		{"6.1.1-3ubuntu5+esm10", distro, "an Ubuntu"},
		{"6.1.1-3ubuntu5+esm1", distro, "an Ubuntu"},
		{"4.4.2-0ubuntu0.22.04.1", distro, "an Ubuntu"},
		{"8.1.3-1ubuntu1", distro, "an Ubuntu"},
		{"8.1.3-1ubuntu0.1~ppa1", distro, "an Ubuntu"},
		{"5.1.6-0+deb12u1", distro, debianName},
		{"5.1.9-0+deb12u1", distro, debianName},
		{"7.1.2-0+deb13u1", distro, debianName},
		{"7.1.2+deb13u1", distro, debianName},
		{"5.1.6-0.1+deb12u1", distro, debianName},
		// A revision of Debian's own characters before +debNuM (letters,
		// digits, "+", "." and "~"; no digit needed first): Raspberry Pi
		// OS's +rpt rebuilds and deb-multimedia's -dmo, below and at the
		// floor, a revision of a letter alone, and one with "~" and one in
		// capitals.
		{"5.1.4-0+rpt3+deb12u1", distro, debianName},
		{"5.1.6-0+rpt1+deb12u1", distro, debianName},
		{"7.1.1-dmo1+deb12u1", distro, debianName},
		{"8.1.3-0+rpt1+deb13u1", distro, debianName},
		{"8.1.3-dmo1+deb12u1", distro, debianName},
		{"8.1.2-x+deb12u1", distro, debianName},
		{"7.1.1-1~exp1+deb13u1", distro, debianName},
		{"7.1.1-0RPT1+deb12u1", distro, debianName},
		{"5.1.6~deb12u1", distro, debianName},
		{"7.1.1-1+b2", distro, debianName},
		{"7.1.1+dfsg", distro, debianName},
		{"7.1.1+dfsg-1+deb13u1", distro, debianName},
		{"8.1.3+really8.0.2-1", distro, debianName},
		{"8.1.3-1", distro, debianName},
		{"7.1.1.el9", distro, "a Fedora or RHEL"},
		{"7.1.1-1.el9_4", distro, "a Fedora or RHEL"},
		{"7.1.1.fc41", distro, "a Fedora or RHEL"},
		{"8.1.3-1.fc43", distro, "a Fedora or RHEL"},
		{"9.0.3-1.fc46", distro, "a Fedora or RHEL"},
		{"8.1.4-1.fc44", distro, "a Fedora or RHEL"},
		{"7.1.5-3.el9", distro, "a Fedora or RHEL"},
		{"7.1.5-2.el10_3", distro, "a Fedora or RHEL"},
		// An RPM release of RPM's own characters before the tag: a
		// snapshot's letters (at a passing number too), "_", "~", "+" and
		// "^", and capitals.
		{"8.1.3-0.1.20250101git.fc43", distro, "a Fedora or RHEL"},
		{"7.1.1-3.20241010git.fc41", distro, "a Fedora or RHEL"},
		{"8.1.3-1_1.el9", distro, "a Fedora or RHEL"},
		{"7.1.1-1_x.fc41", distro, "a Fedora or RHEL"},
		{"7.1.1-1~x.fc41", distro, "a Fedora or RHEL"},
		{"7.1.1-1+x.fc41", distro, "a Fedora or RHEL"},
		{"7.1.1-1^x.el9", distro, "a Fedora or RHEL"},
		{"8.1.3-1X.fc41", distro, "a Fedora or RHEL"},
		{"8.1.3-0.1.RC1.fc44", distro, "a Fedora or RHEL"},
		{"8.1.3-r0", distro, "an Alpine"},
		{"8.1.3-r1", distro, "an Alpine"},
		// Pre-releases and snapshots of a number that would pass: their
		// number overstates their code, so they are not judged.
		{"8.1.3~rc1", unread, pre},
		{"8.1.3~git20261101.abcdef", unread, pre},
		{"8.1.3~", unread, pre},
		{"9.1-dev", unread, pre},
		{"n9.1-dev-3-gabcdef0", unread, pre},
		{"n9.1-dev-123-gabcdef0123", unread, pre},
		{"9.1-rc1", unread, pre},
		{"8.1.3.rc1", unread, pre},
		{"8.1.3-RC2", unread, pre},
		{"9.1_beta1", unread, pre},
		{"8.1.3-alpha", unread, pre},
		{"8.1.3-pre1", unread, pre},
		{"8.1.3-git", unread, pre},
		{"9.1-git20261101", unread, pre},
		{"8.1.3-snapshot", unread, pre},
		{"8.1.3+git20261101", unread, pre},
		{"8.1.3-1~bpo13+1", unread, pre},
		{"8.1.3-1~24.04.sav0", unread, pre},
		{"9.0.2-rc1", unread, pre},
		// A marker after a number below its branch's floor changes nothing:
		// below, as the release is (the blind's 8.2 forms among them).
		{"8.2-dev", below, ""},
		{"n8.2-dev-12-gabcdef0", below, ""},
		{"8.2-rc1", below, ""},
		{"8.2_beta1", below, ""},
		{"8.2-git20261101", below, ""},
		{"8.1.2~rc1", below, ""},
		{"8.1.2.rc1", below, ""},
		{"9.0.1-rc1", below, ""},
		{"n9.0-dev-5-gabcdef0", below, ""},
		{"7.1.1-1~bpo12+1", below, ""},
		{"7.1.1-1~22.04.sav1", below, ""},
		// A suffix the gate cannot read after a number below its branch's
		// floor changes nothing either (scoped r3 F1, blind r3 #1): below.
		// The blind's forms, then the scoped reviewer's.
		{"8.1.2rc1", below, ""},
		{"7.1.1x", below, ""},
		{"9.0.1a", below, ""},
		{"8.1.2.1", below, ""},
		{"8.0.4.1", below, ""},
		{"8.1.02", below, ""}, // read as 8.1.0, then "2"
		{"8.1.2.4", below, ""},
		{"8.1.2x", below, ""},
		// Debian's forms after anything but the number (or, for +debNuM,
		// a revision), and Fedora's and RHEL's after anything but the
		// number or an RPM release (which holds no "-"), or with no "."
		// before them: a suffix the gate cannot read, judged by the number.
		{"8.1.2x+deb12u1", below, ""},
		{"8.1.2.4+dfsg", below, ""},
		{"8.1.2x+really8.0.2-1", below, ""},
		{"8.1.2x.el9", below, ""},
		{"8.1.2.4.el9", below, ""},
		{"8.1.2x-1.fc41", below, ""},
		{"8.1.2-x-1.fc41", below, ""},
		{"7.1.1-el9", below, ""},
		// The edges: an empty revision or release, a revision holding "-"
		// or "_", a "~" after the tag's digits, and another distribution's
		// tag: judged by the number.
		{"8.1.2-+deb12u1", below, ""},
		{"8.1.2--deb12u1", below, ""},
		{"8.1.2-~deb12u1", below, ""},
		{"8.1.2-1-1+deb12u1", below, ""},
		{"8.1.2-_x+deb12u1", below, ""},
		{"8.1.2-.el9", below, ""},
		{"8.1.2-1.el9~x", below, ""},
		{"7.1.1-3.mga10", below, ""},
		{"7.0.2a", below, ""},
		{"9.0.1.1", below, ""},
		{"6.1.1.1", below, ""},
		// Moved from unread (an unreadable suffix) to below: the strict
		// pattern reads 8.0, and 8.1.0.
		{"8.01.3", below, ""},
		{"8.1.03", below, ""},
		// A token the strict pattern refuses, whose number a loose read
		// (looseVersion) finds below its branch's floor: below too. The
		// blind's forms, and 7:6.1.1-3ubuntu5, moved from unread.
		{"v8.1.2", below, ""},
		{"N7.1.1", below, ""},
		{"7:8.1.2", below, ""},
		{"V7.1", below, ""},
		{"n08.1.2", below, ""},
		{"007.1.1-static", below, ""},
		{"7:6.1.1-3ubuntu5", below, ""},
		{"08.1.2", below, ""},
		// Any prefix that holds no digit (blind t9 #2): the blind's five, and
		// more. Below, moved from unread.
		{"release-8.1.2", below, ""},
		{"ffmpeg-8.1.2", below, ""},
		{"FFmpeg-n8.1.2", below, ""},
		{"x8.1.2", below, ""},
		{"nv8.1.2", below, ""},
		{"-8.1.2", below, ""},
		{"_v8.1.2-static", below, ""},
		{"7:release-8.1.2", below, ""},
		{"ffmpeg-n9.0.1-12-gabcdef0", below, ""},
		{"é8.1.2", below, ""},
		// A part too large for an int reads as the largest int, so the read
		// never fails on a number's size (blind t9r2 #4): a readable major
		// below the floor's branches is below, moved from unread. 8.x for an
		// x above 1 is no branch the table names, and older than 9.1.
		{"v7.99999999999999999999.1", below, ""},
		{"release-8.99999999999999999999", below, ""},
		// No upstream number, or a token the gate cannot read, whose number
		// a loose read finds none of, or none below.
		{"N-119000-g0123456789-20250501", unread, "no upstream version number"},
		{"N-121000-gabcdef0123-20261120", unread, "no upstream version number"},
		{"git-2026-11-01-abcdef", unread, "no upstream version number"},
		{"v8.1.3", unread, "no upstream version number"},
		{"release-8.1.3", unread, "no upstream version number"},
		{"FFmpeg-n9.1", unread, "no upstream version number"},
		{"x8.1.3", unread, "no upstream version number"},
		{"ffmpeg-9.0.2-static", unread, "no upstream version number"},
		// A prefix that holds a digit, in any script, hides the number: the
		// loose read gives none, and the token stays unread (R2-2).
		{"x264-8.1.2", unread, "no upstream version number"},
		{"h265-7.1", unread, "no upstream version number"},
		{"2026-8.1.2", unread, "no upstream version number"},
		{"N-119000-g8.1.2", unread, "no upstream version number"},
		{"٨.1.2", unread, "no upstream version number"},
		{"N8.1.3", unread, "no upstream version number"},
		{"7:8.1.3-1ubuntu1", unread, "no upstream version number"},
		{"８.1.3", unread, "no upstream version number"},
		{"08.1.3", unread, "no upstream version number"},
		{"0008.0001.0003", unread, "no upstream version number"},
		{"8", unread, "no upstream version number"},
		{"99999.0", unread, "no upstream version number"},
		// More than an int holds, read as the largest int: a number that
		// would pass, so unread.
		{"v99999999999999999999.1", unread, "no upstream version number"},
		{"v9.99999999999999999999", unread, "no upstream version number"},
		{"8.1.3.4", unread, "an unreadable version"},
		{"8.1.3.0", unread, "an unreadable version"},
		{"8.1.3x", unread, "an unreadable version"},
		{"8.1.3x+deb12u1", unread, "an unreadable version"},
		{"8.1.3.4+dfsg", unread, "an unreadable version"},
		{"8.1.3x.el9", unread, "an unreadable version"},
		{"9.1a", unread, "an unreadable version"},
	} {
		r := judgeToolVersion("ffmpeg", versionOutput("ffmpeg", tc.token))
		assert.Equal(t, tc.verdict, r.verdict, tc.token)
		assert.Equal(t, tc.token, r.token, tc.token)
		if tc.why != "" {
			assert.Equal(t, tc.why, r.why, tc.token)
		}
		probe := judgeToolVersion("ffprobe", versionOutput("ffprobe", tc.token))
		assert.Equal(t, tc.verdict, probe.verdict, "ffprobe %s", tc.token)
	}

	t.Run("the line's shape", func(t *testing.T) {
		r := judgeToolVersion("ffmpeg", "ffmpeg version 8.1.3\tCopyright\n")
		assert.Equal(t, versionPasses, r.verdict, "a tab ends the token")
		r = judgeToolVersion("ffmpeg", "ffmpeg version 8.1.3")
		assert.Equal(t, versionPasses, r.verdict, "nothing after the token")
		r = judgeToolVersion("ffmpeg", "ffmpeg version 8.1.3 x\n")
		assert.Equal(t, "8.1.3", r.token, "a space ends the token")
		for _, out := range []string{"", "\n", "ffmpeg version", "ffmpeg version \n", "ffprobe version 8.1.3 Copyright", "garbage",
			"\nffmpeg version 8.1.3 Copyright\n", "ffmpeg  version 8.1.3 Copyright\n"} {
			r := judgeToolVersion("ffmpeg", out)
			assert.Equal(t, versionUnread, r.verdict, "%q", out)
			assert.Equal(t, "no version line", r.why, "%q", out)
			assert.Empty(t, r.token, "%q", out)
		}
		// A token is kept whole, and compared whole (blind r2 #3); the log
		// cuts it.
		token := "8.1.3-" + strings.Repeat("x", 300)
		long := judgeToolVersion("ffmpeg", "ffmpeg version "+token+" Copyright")
		assert.Equal(t, token, long.token, "the whole token")
		assert.LessOrEqual(t, len(long.line), maxVersionLine)
		assert.Equal(t, token[:maxAcceptedVersionLen]+"…", logToken(long.token))
	})

	// The number is judged first (blind r2 #2): a release below its branch's
	// floor stays below whatever its libraries; one that would pass, with
	// libraries other than its build's, is not judged, and its key names
	// them as they run.
	t.Run("libraries", func(t *testing.T) {
		r := judgeToolVersion("ffprobe", versionOutput("ffprobe", "8.1.3", "libavutil      60.  8.100 / 60.  8.100", "libavformat    62.  3.100 / 61.  7.100"))
		assert.Equal(t, versionUnread, r.verdict)
		assert.Equal(t, "a release whose libraries are not those it was built with", r.why)
		assert.Equal(t, []libraryVersion{{"libavformat", "62.3.100", "61.7.100"}}, r.libs)
		assert.Equal(t, "8.1.3@libavformat=61.7.100", r.acceptKey())
		r = judgeToolVersion("ffprobe", versionOutput("ffprobe", "8.1.3", "libavformat    62.  3.100 / 62.  3.101", "libavcodec     62. 11.100 / 62. 12.100"))
		assert.Equal(t, versionUnread, r.verdict, "a micro version alone differs (scoped r2 P7)")
		assert.Equal(t, "8.1.3@libavformat=62.3.101,libavcodec=62.12.100", r.acceptKey(), "each, in the order printed")
		r = judgeToolVersion("ffprobe", versionOutput("ffprobe", "7.1", "libavformat    61.  7.100 / 61.  9.100"))
		assert.Equal(t, versionBelow, r.verdict, "below its floor, whatever its libraries")
		r = judgeToolVersion("ffprobe", versionOutput("ffprobe", "6.1.1-3ubuntu5", "libavformat    60. 16.100 / 60. 17.100"))
		assert.Equal(t, versionDistro, r.verdict)
		assert.Equal(t, "6.1.1-3ubuntu5@libavformat=60.17.100", r.acceptKey(), "a package's key names its libraries too")
		r = judgeToolVersion("ffprobe", versionOutput("ffprobe", "8.1.3", "libswresample   6.  1.100 /  6.  1.100", "libpostproc    59.  1.100 / 59.  1.100"))
		assert.Equal(t, versionPasses, r.verdict, "matching, with the widths ffmpeg prints")
		assert.Equal(t, "8.1.3", r.acceptKey())
		r = judgeToolVersion("ffprobe", "ffprobe version 8.1.3 Copyright\nconfiguration: --enable-gpl\n")
		assert.Equal(t, versionPasses, r.verdict, "no library lines: nothing to compare")
		r = judgeToolVersion("ffmpeg", "ffmpeg version 8.1.3 Copyright\r\nlibavutil      60.  8.100 / 60.  8.100\r\n")
		assert.Equal(t, versionPasses, r.verdict, "CRLF")
		r = judgeToolVersion("ffmpeg", "ffmpeg version 8.1.3 Copyright\n  libavutil      60.  8.100 / 59.  8.100\n")
		assert.Equal(t, versionUnread, r.verdict, "an indented library line")
	})

	// A build with the LCEVC decoder (blind r3 #2, the controller's ruling):
	// off whatever its version, its libraries not read; a configuration line
	// without the option, or none at all, changes nothing.
	t.Run("the LCEVC decoder", func(t *testing.T) {
		const with = "configuration: --prefix=/usr --enable-gpl --enable-liblcevc-dec --enable-libdav1d"
		for _, token := range []string{"8.1.3", "9.1", "10.0", "6.1.1-3ubuntu5", "N-121000-gabcdef0123", "9.1-rc1", "8.1.2"} {
			for _, tool := range []string{"ffmpeg", "ffprobe"} {
				r := judgeToolVersion(tool, versionOutput(tool, token, with, "libavformat    62.  3.100 / 61.  7.100"))
				assert.Equal(t, versionLCEVC, r.verdict, "%s %s", tool, token)
				assert.Equal(t, token, r.token, token)
				assert.Empty(t, r.libs, "%s: its libraries are not read", token)
			}
		}
		for _, conf := range []string{"configuration: --prefix=/usr --enable-gpl --disable-liblcevc-dec", "configuration:", "configuration: --enable-liblcevc"} {
			r := judgeToolVersion("ffprobe", versionOutput("ffprobe", "8.1.3", conf, "libavutil      60.  8.100 / 60.  8.100"))
			assert.Equal(t, versionPasses, r.verdict, conf)
		}
		r := judgeToolVersion("ffprobe", "ffprobe version 9.1 Copyright\n  configuration: --enable-liblcevc-dec\r\n")
		assert.Equal(t, versionLCEVC, r.verdict, "indented, CRLF")
		r = judgeToolVersion("ffprobe", "ffprobe version 9.1 Copyright\nbuilt with gcc --enable-liblcevc-dec\n")
		assert.Equal(t, versionPasses, r.verdict, "named on a line other than the configuration's")
		r = judgeToolVersion("ffprobe", "garbage\nconfiguration: --enable-liblcevc-dec\n")
		assert.Equal(t, versionUnread, r.verdict, "no version line: no key either way")
		assert.Empty(t, r.token)
	})

	// The configuration line read as configure reads its options (blind t9
	// #1, scoped t9 F1): "-" and "_" alike in the option's name; the last of
	// an enable and a disable wins; an enable counts anywhere, a disable
	// only as a bare field.
	t.Run("the LCEVC decoder's spellings", func(t *testing.T) {
		for _, tc := range []struct {
			conf, option string // option: the enable the line is off by; "" for on
		}{
			{"configuration: --enable-liblcevc-dec", "--enable-liblcevc-dec"},
			{"configuration: --enable-liblcevc_dec", "--enable-liblcevc_dec"},
			{"configuration: --enable-gpl --enable-liblcevc_dec --enable-libdav1d", "--enable-liblcevc_dec"},
			{"configuration: --enable-liblcevc-dec --enable-liblcevc_dec", "--enable-liblcevc_dec"},
			// The last wins.
			{"configuration: --enable-liblcevc-dec --disable-liblcevc-dec", ""},
			{"configuration: --enable-liblcevc_dec --disable-liblcevc-dec", ""},
			{"configuration: --enable-liblcevc-dec --disable-liblcevc_dec", ""},
			{"configuration: --enable-liblcevc-dec --enable-gpl --disable-liblcevc_dec --enable-libdav1d", ""},
			{"configuration: --disable-liblcevc-dec --enable-liblcevc-dec", "--enable-liblcevc-dec"},
			{"configuration: --disable-liblcevc_dec --enable-liblcevc_dec", "--enable-liblcevc_dec"},
			{"configuration: --enable-liblcevc-dec --disable-liblcevc-dec --enable-liblcevc_dec", "--enable-liblcevc_dec"},
			// The last disable counts, not the first (scoped t9r2 F1, s1).
			{"configuration: --disable-liblcevc-dec --enable-liblcevc-dec --disable-liblcevc_dec", ""},
			// A disable inside a quoted value, or with anything after "dec",
			// is not one.
			{"configuration: --enable-liblcevc-dec --extra-cflags='-O2 --disable-liblcevc-dec'", "--enable-liblcevc-dec"},
			{"configuration: --enable-liblcevc-dec --extra-cflags='-O2 --disable-liblcevc-dec -g'", "--enable-liblcevc-dec"},
			{`configuration: --enable-liblcevc-dec --extra-cflags="-O2 --disable-liblcevc-dec -g"`, "--enable-liblcevc-dec"},
			{`configuration: --enable-liblcevc-dec --extra-cflags='-O2 '\'' --disable-liblcevc-dec -g'`, "--enable-liblcevc-dec"},
			{`configuration: --enable-liblcevc-dec --extra-cflags=-O2\ --disable-liblcevc-dec`, "--enable-liblcevc-dec"},
			{"configuration: --enable-liblcevc-dec --extra-cflags='-O2 --disable-liblcevc-dec", "--enable-liblcevc-dec"},
			{"configuration: --enable-liblcevc-dec --disable-liblcevc-decx", "--enable-liblcevc-dec"},
			{"configuration: --enable-liblcevc-dec --disable-liblcevc-dec=1", "--enable-liblcevc-dec"},
			{"configuration: --enable-liblcevc-dec x--disable-liblcevc-dec", "--enable-liblcevc-dec"},
			{"configuration: --enable-liblcevc-dec '--disable-liblcevc-dec'", "--enable-liblcevc-dec"},
			// Inside single quotes a backslash escapes nothing (scoped t9r2
			// F1, s2), and a double quote is a character, not a close (s7):
			// the disable stays inside a quoted value. Were a double quote
			// to close them, the second row's quotes would pair up again,
			// but the third's disable would come out bare.
			{`configuration: --enable-liblcevc-dec --extra-cflags='-IC:\' --extra-ldflags='-L --disable-liblcevc-dec x'`, "--enable-liblcevc-dec"},
			{`configuration: --enable-liblcevc-dec --extra-cflags='"' --extra-libs=' --disable-liblcevc-dec'`, "--enable-liblcevc-dec"},
			{`configuration: --enable-liblcevc-dec --extra-cflags='" --disable-liblcevc-dec x'`, "--enable-liblcevc-dec"},
			// An enable counts anywhere, quoted or inside another option's
			// value, after a disable too.
			{"configuration: '--enable-liblcevc-dec'", "--enable-liblcevc-dec"},
			{"configuration: --extra-cflags='-O2 --enable-liblcevc_dec'", "--enable-liblcevc_dec"},
			{"configuration: --disable-liblcevc-dec --extra-cflags='--enable-liblcevc-dec'", "--enable-liblcevc-dec"},
			{"configuration: --enable-liblcevc-decx", "--enable-liblcevc-dec"},
			// Indented, tab-separated, CRLF.
			{"  configuration: --enable-liblcevc_dec\r", "--enable-liblcevc_dec"},
			{"configuration:\t--enable-liblcevc-dec\t--disable-liblcevc_dec", ""},
			{"configuration:\t--disable-liblcevc_dec\t--enable-liblcevc-dec\r", "--enable-liblcevc-dec"},
			{"\tconfiguration: --enable-liblcevc-dec --disable-liblcevc-dec\r", ""},
			// Not the option: on.
			{"configuration: --enable-liblcevc", ""},
			{"configuration: --enable-liblcevcdec", ""},
			{"configuration: --enable_liblcevc_dec", ""},
			{"configuration: --enable-LIBLCEVC-DEC", ""},
			{"configuration: --disable-liblcevc_dec", ""},
		} {
			for _, token := range []string{"8.1.3", "9.1"} {
				r := judgeToolVersion("ffmpeg", versionOutput("ffmpeg", token, tc.conf, "libavutil      60.  8.100 / 60.  8.100"))
				if tc.option == "" {
					assert.Equal(t, versionPasses, r.verdict, "%s %q", token, tc.conf)
					continue
				}
				assert.Equal(t, versionLCEVC, r.verdict, "%s %q", token, tc.conf)
				assert.Equal(t, tc.option, r.why, "%q", tc.conf)
			}
		}
	})
}

// bareFields splits a line as a shell would and keeps the fields that hold
// no quote and no backslash: the options configure printed unquoted.
func TestBareFields(t *testing.T) {
	fields := func(s string) []string {
		var out []string
		for _, f := range bareFields(s) {
			out = append(out, s[f[0]:f[1]])
		}
		return out
	}
	assert.Equal(t, []string{"--a", "--b"}, fields(" --a\t--b  "))
	assert.Equal(t, []string{"--a", "--d"}, fields(`--a --b='x y' --c="p q" --d`))
	assert.Equal(t, []string{"--a", "--c"}, fields(`--a --b='it'\''s z' --c`))
	assert.Equal(t, []string{"--c"}, fields(`--a\ --b --c`))
	assert.Equal(t, []string{"--a", "--c"}, fields(`--a --b="x \" y" --c`))
	assert.Equal(t, []string{"--a"}, fields(`--a --b='x --c`), "an unclosed quote runs to the end")
	assert.Empty(t, fields(""))
	assert.Empty(t, fields(" \t "))
}

// The floor by branch (branchFloors, the controller's round 3 ruling): 8.1
// from 8.1.3, 9.0 from 9.0.2, every release from 9.1 on; never 8.0, 7.x and
// older (minFFmpegMajor's old rule, taken in), nor a branch before 9.1 the
// table does not name.
func TestBelowFFmpegFloor(t *testing.T) {
	for version, below := range map[string]bool{
		"6.1.1": true, "7.1": true, "7.1.6": true, "7.99.99": true, "8.0": true, "8.0.2": true, "8.0.4": true, "8.0.10": true,
		"8.1": true, "8.1.1": true, "8.1.2": true, "8.1.3": false, "8.1.4": false, "8.1.10": false,
		"8.2": true, "8.10": true,
		"9.0": true, "9.0.1": true, "9.0.2": false, "9.0.3": false, "9.1": false, "9.1.1": false, "9.2": false, "10.0": false, "11.0": false,
	} {
		r := judgeToolVersion("ffmpeg", versionOutput("ffmpeg", version))
		require.Contains(t, []versionVerdict{versionPasses, versionBelow}, r.verdict, version)
		assert.Equal(t, below, belowFFmpegFloor(r), version)
	}
}

// The floor table's bound: each entry of branchFloors is a branch below
// the open one (openBranchMajor.openBranchMinor), which belowFFmpegFloor
// passes before it reads the table, and no branch has two, as it reads a
// branch's first entry alone: an entry at or above the open branch, or a
// second for a branch, would be named by floorText and never read. So
// each entry's own release passes, and the release before it is below.
func TestBranchFloors_BelowTheOpenBranchOnePerBranch(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	branches := map[[2]int]bool{}
	for _, f := range branchFloors {
		release := strconv.Itoa(f.major) + "." + strconv.Itoa(f.minor) + "." + strconv.Itoa(f.patch)
		assert.True(t, f.major < openBranchMajor || f.major == openBranchMajor && f.minor < openBranchMinor,
			"%s: a branch below the open one, %d.%d", release, openBranchMajor, openBranchMinor)
		branch := [2]int{f.major, f.minor}
		assert.False(t, branches[branch], "%s: a second entry for %d.%d", release, f.major, f.minor)
		branches[branch] = true
		at := toolRelease{major: f.major, minor: f.minor, patch: f.patch}
		assert.False(t, belowFFmpegFloor(at), "%s: its own release passes", release)
		if f.patch > 0 {
			before := at
			before.patch--
			assert.True(t, belowFFmpegFloor(before), "%s: the release before it is below", release)
		}
	}
}

// video.accept_tool_version: a string or a list, each a version token as
// -version prints it, at most one for each tool.
func TestVideoConfig_AcceptToolVersion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	parse := func(t *testing.T, raw string) (VideoConfig, error) {
		t.Helper()
		var c VideoConfig
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			return c, err
		}
		return c, c.validate()
	}
	c, err := parse(t, `{"accept_tool_version": "6.1.1-3ubuntu5"}`)
	require.NoError(t, err)
	assert.Equal(t, acceptedVersions{"6.1.1-3ubuntu5"}, c.AcceptToolVersion)
	c, err = parse(t, `{"accept_tool_version": ["6.1.1-3ubuntu5", "6.1.1-3ubuntu5.1"]}`)
	require.NoError(t, err)
	assert.Equal(t, acceptedVersions{"6.1.1-3ubuntu5", "6.1.1-3ubuntu5.1"}, c.AcceptToolVersion)
	c, err = parse(t, `{}`)
	require.NoError(t, err)
	assert.Nil(t, c.AcceptToolVersion)
	c, err = parse(t, `{"accept_tool_version": null}`)
	require.NoError(t, err, "null is unset (scoped r2 F4)")
	assert.Nil(t, c.AcceptToolVersion)
	c, err = parse(t, `{"accept_tool_version": "8.1.3@libavformat=61.7.100"}`)
	require.NoError(t, err, "a key that names libraries")
	assert.Equal(t, acceptedVersions{"8.1.3@libavformat=61.7.100"}, c.AcceptToolVersion)

	_, err = parse(t, `{"accept_tool_version": 6}`)
	assert.ErrorContains(t, err, "must be a string or a list of strings")
	_, err = parse(t, `{"accept_tool_version": ["a", "b", "c"]}`)
	assert.ErrorContains(t, err, "names 3 versions: at most 2")
	for _, bad := range []string{``, `6.1.1 3ubuntu5`, strings.Repeat("x", maxAcceptedVersionLen+1), "6.1.1é", "6.1.1\t", "6.1.1\x00", "6.1.1\x7f"} {
		raw, _ := json.Marshal(map[string]string{"accept_tool_version": bad})
		_, err := parse(t, string(raw))
		assert.ErrorContains(t, err, "is not a version as -version prints it", "%q", bad)
	}
	_, err = parse(t, `{"accept_tool_version": "`+strings.Repeat("x", maxAcceptedVersionLen)+`"}`)
	assert.NoError(t, err, "the longest allowed")
}

// The gate's version check (Task 8 and its rounds 2 and 3): both tools,
// each judged on its own, video on only when both pass; a release below its
// branch's floor, a build the gate cannot judge that video.accept_tool_version
// does not name exactly (with its libraries, should they differ from its
// build's), and a version run that fails each turn video off, with a line
// naming the tool and, where vouching would help, what it vouches for and
// the key to set; an accepted build logs that the operator vouches for it;
// a key, or an entry, that accepts nothing warns; a missing ffprobe is off
// before any of it. The reviewers' r2 probes (scoped P2–P4, P7; the blind's
// long token and its mismatches) are among the cases.
func TestNewBot_VideoGateFFmpegFloor(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var logged, warned bytes.Buffer
	prev, prevErr := InfoLogger, ErrorLogger
	InfoLogger, ErrorLogger = log.New(&logged, "", 0), log.New(&warned, "", 0)
	t.Cleanup(func() { InfoLogger, ErrorLogger = prev, prevErr })
	const (
		floor = "8.1.3 or later of 8.1, 9.0.2 or later of 9.0, or 9.1 or later"
		fixes = "CVE-2026-40962, CVE-2026-52297, CVE-2026-96611 and others"
	)
	below := func(tool, token string) string {
		return "[video_gate_bot] video: " + tool + " " + token + " is below the floor (" + floor + "), whose releases carry the fixes for " +
			fixes + "; video watching is off"
	}
	unjudgedOff := func(tool, token, cause, key string) string {
		return "[video_gate_bot] video: " + tool + " \"" + token + "\", " + cause + ", cannot be judged against the floor (" + floor + "); " +
			"video watching is off (only if this exact build carries the fixes the floor's releases carry, " + fixes +
			", may you vouch for it: set video.accept_tool_version to \"" + key + "\")"
	}
	const ubuntu = "an Ubuntu package, whose version does not show the fixes it carries"
	const debian = "a Debian package, whose version does not show the fixes it carries"
	vouched := func(tool, key, cause string) string {
		return "[video_gate_bot] Warning: video: " + tool + " " + key + ", " + cause + ", is accepted by video.accept_tool_version: " +
			"the bot cannot judge it, so you vouch that it carries the fixes the floor's releases carry (" + fixes + ")"
	}
	const needless = "[video_gate_bot] Warning: video: video.accept_tool_version is set, but ffmpeg and ffprobe pass the floor without it; it accepts nothing"
	stale := func(entry string) string {
		return "[video_gate_bot] Warning: video: video.accept_tool_version's entry \"" + entry + "\" is neither ffmpeg's nor ffprobe's build as the log names it: it accepts nothing"
	}
	const mismatch = "a release whose libraries are not those it was built with, its libavformat 61.7.100, not the 62.3.100 it was built with"
	libs := func(token string, lines ...string) func(string) (string, error) {
		return func(tool string) (string, error) { return versionOutput(tool, token, lines...), nil }
	}
	const otherLib = "libavformat    62.  3.100 / 61.  7.100"
	atLineOf := func(tool, token, cause string) string {
		return "[video_gate_bot] video: " + tool + " \"" + token + "\", " + cause + ", cannot be judged against the floor (" + floor + "); " +
			"video watching is off (its version holds an \"@\", which video.accept_tool_version's keys keep for the libraries, so it cannot be vouched for)"
	}
	atLine := func(tool, token string) string { return atLineOf(tool, token, "an unreadable version") }
	const neverBelow = " (video.accept_tool_version vouches only for a build the bot cannot judge, never for a release below its branch's floor)"
	passing := func(entry, tool string) string {
		return "[video_gate_bot] Warning: video: video.accept_tool_version's entry \"" + entry + "\" is " + tool + "'s build, which passes the floor without it: it accepts nothing"
	}
	long := "6.1.1-3ubuntu5+custom-" + strings.Repeat("x", 60) // 82 bytes: within the key's 256
	tooLong := "N-119000-g" + strings.Repeat("a", 250)         // 260 bytes: over them
	atLimit := "N-" + strings.Repeat("a", 254)                 // 256 bytes: the longest key
	overLimit := atLimit + "a"                                 // 257
	overLine := func(tool, token, cause, what string, n int) string {
		return "[video_gate_bot] video: " + tool + " \"" + logToken(token) + "\", " + cause + ", cannot be judged against the floor (" + floor + "); " +
			"video watching is off (its key, " + what + ", is " + strconv.Itoa(n) + " bytes, more than the 256 video.accept_tool_version takes, " +
			"so it cannot be vouched for)"
	}
	// A whole shared-library swap (scoped r3 F2): Ubuntu 24.04's eight
	// libraries, each running at another version, after a 100-byte package
	// version, so that the key naming the first seven fits the 256 bytes and
	// the one naming all eight does not, while the version alone is far
	// within them.
	swapped := []string{
		"libavutil      58. 29.100 / 58. 36.100", "libavcodec     60. 31.102 / 60. 40.100", "libavformat    60. 16.100 / 60. 23.100",
		"libavdevice    60.  3.100 / 60.  4.100", "libavfilter     9. 12.100 /  9. 20.100", "libswscale      7.  5.100 /  7.  6.100",
		"libswresample   4. 12.100 /  4. 13.100", "libpostproc    57.  3.100 / 57.  4.100",
	}
	pkg := "6.1.1-3ubuntu5+local" + strings.Repeat("x", 80)
	swappedKey := func(n int) (string, string) {
		r := judgeToolVersion("ffmpeg", versionOutput("ffmpeg", pkg, swapped[:n]...))
		return r.acceptKey(), unjudged(r)
	}
	key7, cause7 := swappedKey(7)
	key8, cause8 := swappedKey(8)
	require.Len(t, pkg, 100)
	require.LessOrEqual(t, len(key7), maxAcceptedVersionLen, "seven libraries fit")
	require.Greater(t, len(key8), maxAcceptedVersionLen, "eight do not")
	// A build with the LCEVC decoder (blind r3 #2).
	const withLCEVC = "configuration: --prefix=/usr --enable-gpl --enable-liblcevc-dec"
	lcevc := func(tool, token string) string {
		return versionOutput(tool, token, withLCEVC, "libavutil      60.  8.100 / 60.  8.100")
	}
	lcevcLineOf := func(tool, token, option string) string {
		return "[video_gate_bot] video: " + tool + " " + token + " is built with the LCEVC decoder (" + option + "): CVE-2026-125262, " +
			"a heap overflow in it, is reachable through H.264 and HEVC videos, past the decoder allowlist, and the bot does not track " +
			"which builds carry its fix (upstream's 8.1 branch has it from 8.1.4); video watching is off: use a build without the LCEVC decoder"
	}
	lcevcLine := func(tool, token string) string { return lcevcLineOf(tool, token, "--enable-liblcevc-dec") }
	const neverLCEVC = " (video.accept_tool_version vouches only for a build the bot cannot judge, never for a build with the LCEVC decoder)"
	built := func(lcevcTool, token, other string) func(string) (string, error) {
		return func(tool string) (string, error) {
			if tool == lcevcTool {
				return lcevc(tool, token), nil
			}
			return versionOutput(tool, other), nil
		}
	}
	failed := errors.New("simulated: exit status 1")
	// An "@" build on none of the libraries it was built with, its key
	// (the version and its libraries) over the 256 bytes.
	longAt := "N-1-g0@" + strings.Repeat("b", 143)
	atRead := judgeToolVersion("ffprobe", versionOutput("ffprobe", longAt, swapped...))
	longAtKey, longAtCause := atRead.acceptKey(), unjudged(atRead)
	require.Greater(t, len(longAtKey), maxAcceptedVersionLen, "its key is over the limit")
	for _, tc := range []struct {
		name   string
		run    func(string) (string, error)
		accept acceptedVersions
		on     bool
		off    []string // the lines that turn video off
		warns  []string // every warning
	}{
		// The floor by branch, on ffmpeg's number (ffprobe passing).
		{"7.1: off", tokens("7.1", "8.1.3"), nil, false, []string{below("ffmpeg", "7.1")}, nil},
		{"7.1.6: off", tokens("7.1.6", "8.1.3"), nil, false, []string{below("ffmpeg", "7.1.6")}, nil},
		{"8.0.4: off", tokens("8.0.4", "8.1.3"), nil, false, []string{below("ffmpeg", "8.0.4")}, nil},
		{"8.1, no patch number: off", tokens("8.1", "8.1.3"), nil, false, []string{below("ffmpeg", "8.1")}, nil},
		{"8.1.2: off", tokens("8.1.2", "8.1.3"), nil, false, []string{below("ffmpeg", "8.1.2")}, nil},
		{"a tag build of 8.1.2: off", tokens("n8.1.2", "8.1.3"), nil, false, []string{below("ffmpeg", "n8.1.2")}, nil},
		{"8.1.3: on", tokens("8.1.3", "8.1.3"), nil, true, nil, nil},
		{"8.1.4: on", tokens("8.1.4", "8.1.4"), nil, true, nil, nil},
		{"8.2, no such branch: off", tokens("8.2", "8.1.3"), nil, false, []string{below("ffmpeg", "8.2")}, nil},
		{"9.0: off", tokens("9.0", "8.1.3"), nil, false, []string{below("ffmpeg", "9.0")}, nil},
		{"9.0.1: off", tokens("9.0.1", "8.1.3"), nil, false, []string{below("ffmpeg", "9.0.1")}, nil},
		{"a static 9.0.1: off", tokens("9.0.1-static", "8.1.3"), nil, false, []string{below("ffmpeg", "9.0.1-static")}, nil},
		{"9.0.2: on", tokens("9.0.2", "9.0.2"), nil, true, nil, nil},
		{"9.1: on", tokens("9.1", "9.1"), nil, true, nil, nil},
		{"9.2: on", tokens("9.2", "9.2"), nil, true, nil, nil},
		// ffprobe is judged too.
		{"ffprobe 8.1.2 beside ffmpeg 8.1.3: off", tokens("8.1.3", "8.1.2"), nil, false, []string{below("ffprobe", "8.1.2")}, nil},
		{"ffprobe 7.1.1, a distribution's ffmpeg accepted: off", tokens("6.1.1-3ubuntu5", "7.1.1"), acceptedVersions{"6.1.1-3ubuntu5"}, false,
			[]string{below("ffprobe", "7.1.1")}, []string{vouched("ffmpeg", "6.1.1-3ubuntu5", ubuntu)}},
		{"both 7.1: off, a line each", tokens("7.1", "7.1"), nil, false, []string{below("ffmpeg", "7.1"), below("ffprobe", "7.1")}, nil},
		// Builders' suffixes: judged by the upstream number.
		{"gyan.dev's 9.1: on", tokens("9.1-essentials_build-www.gyan.dev", "9.1-essentials_build-www.gyan.dev"), nil, true, nil, nil},
		{"a static 8.1.3: on", tokens("8.1.3-static", "8.1.3-static"), nil, true, nil, nil},
		{"a static 7.0.2: off", tokens("7.0.2-static", "8.1.3"), nil, false, []string{below("ffmpeg", "7.0.2-static")}, nil},
		{"a git describe of 8.1.2: off", tokens("n8.1.2-7-gdeadbeef", "8.1.3"), nil, false, []string{below("ffmpeg", "n8.1.2-7-gdeadbeef")}, nil},
		// Pre-releases: not judged; off unless accepted.
		{"a dev build of 9.1: off", tokens("n9.1-dev-3-gabcdef0", "8.1.3"), nil, false,
			[]string{unjudgedOff("ffmpeg", "n9.1-dev-3-gabcdef0", "a pre-release or snapshot", "n9.1-dev-3-gabcdef0")}, nil},
		{"8.1.3~rc1: off", tokens("8.1.3~rc1", "8.1.3"), nil, false,
			[]string{unjudgedOff("ffmpeg", "8.1.3~rc1", "a pre-release or snapshot", "8.1.3~rc1")}, nil},
		{"a pre-release of 8.1.2, named: off", tokens("8.1.2~rc1", "8.1.3"), acceptedVersions{"8.1.2~rc1"}, false,
			[]string{below("ffmpeg", "8.1.2~rc1") + " (video.accept_tool_version vouches only for a build the bot cannot judge, never for a release below its branch's floor)"}, nil},
		{"a pre-release of 9.1, accepted: on, vouched", tokens("9.1-rc1", "9.1-rc1"), acceptedVersions{"9.1-rc1"}, true, nil,
			[]string{vouched("ffmpeg", "9.1-rc1", "a pre-release or snapshot"), vouched("ffprobe", "9.1-rc1", "a pre-release or snapshot")}},
		// A distribution's package: off unless accepted exactly.
		{"Ubuntu's 6.1.1: off", tokens("6.1.1-3ubuntu5", "6.1.1-3ubuntu5"), nil, false,
			[]string{unjudgedOff("ffmpeg", "6.1.1-3ubuntu5", ubuntu, "6.1.1-3ubuntu5"), unjudgedOff("ffprobe", "6.1.1-3ubuntu5", ubuntu, "6.1.1-3ubuntu5")}, nil},
		{"Ubuntu's 6.1.1, accepted: on, vouched", tokens("6.1.1-3ubuntu5", "6.1.1-3ubuntu5"), acceptedVersions{"6.1.1-3ubuntu5"}, true, nil,
			[]string{vouched("ffmpeg", "6.1.1-3ubuntu5", ubuntu), vouched("ffprobe", "6.1.1-3ubuntu5", ubuntu)}},
		{"two builds, each accepted: on", tokens("6.1.1-3ubuntu5", "6.1.1-3ubuntu5.1"), acceptedVersions{"6.1.1-3ubuntu5", "6.1.1-3ubuntu5.1"}, true, nil,
			[]string{vouched("ffmpeg", "6.1.1-3ubuntu5", ubuntu), vouched("ffprobe", "6.1.1-3ubuntu5.1", ubuntu)}},
		{"accepted by a prefix: off", tokens("6.1.1-3ubuntu5", "6.1.1-3ubuntu5"), acceptedVersions{"6.1.1"}, false,
			[]string{unjudgedOff("ffmpeg", "6.1.1-3ubuntu5", ubuntu, "6.1.1-3ubuntu5"), unjudgedOff("ffprobe", "6.1.1-3ubuntu5", ubuntu, "6.1.1-3ubuntu5")}, nil},
		{"scoped P2, accepted in another case: off", tokens("6.1.1-3ubuntu5", "6.1.1-3ubuntu5"), acceptedVersions{"6.1.1-3UBUNTU5"}, false,
			[]string{unjudgedOff("ffmpeg", "6.1.1-3ubuntu5", ubuntu, "6.1.1-3ubuntu5"), unjudgedOff("ffprobe", "6.1.1-3ubuntu5", ubuntu, "6.1.1-3ubuntu5")}, nil},
		{"scoped P3, an entry the token is a prefix of: off", tokens("6.1.1-3ubuntu5", "6.1.1-3ubuntu5"), acceptedVersions{"6.1.1-3ubuntu5.1"}, false,
			[]string{unjudgedOff("ffmpeg", "6.1.1-3ubuntu5", ubuntu, "6.1.1-3ubuntu5"), unjudgedOff("ffprobe", "6.1.1-3ubuntu5", ubuntu, "6.1.1-3ubuntu5")}, nil},
		{"accepted for one tool alone: off", tokens("6.1.1-3ubuntu5", "6.1.1-3ubuntu5.1"), acceptedVersions{"6.1.1-3ubuntu5"}, false,
			[]string{unjudgedOff("ffprobe", "6.1.1-3ubuntu5.1", ubuntu, "6.1.1-3ubuntu5.1")}, []string{vouched("ffmpeg", "6.1.1-3ubuntu5", ubuntu)}},
		{"scoped P8, a stale second entry: on, warned", tokens("6.1.1-3ubuntu5", "6.1.1-3ubuntu5"), acceptedVersions{"6.1.1-3ubuntu5", "9.9.9-junk"}, true, nil,
			[]string{vouched("ffmpeg", "6.1.1-3ubuntu5", ubuntu), vouched("ffprobe", "6.1.1-3ubuntu5", ubuntu), stale("9.9.9-junk")}},
		{"Debian bookworm's 5.1.6: off", tokens("5.1.6-0+deb12u1", "5.1.6-0+deb12u1"), nil, false,
			[]string{unjudgedOff("ffmpeg", "5.1.6-0+deb12u1", debian, "5.1.6-0+deb12u1"), unjudgedOff("ffprobe", "5.1.6-0+deb12u1", debian, "5.1.6-0+deb12u1")}, nil},
		// Tokens are compared whole (blind r2 #3, scoped r2 P1).
		{"a long token, accepted whole: on", tokens(long, long), acceptedVersions{long}, true, nil,
			[]string{vouched("ffmpeg", long, ubuntu), vouched("ffprobe", long, ubuntu)}},
		{"a long token, accepted by its first 64 bytes: off", tokens(long, long), acceptedVersions{long[:64]}, false,
			[]string{unjudgedOff("ffmpeg", long, ubuntu, long), unjudgedOff("ffprobe", long, ubuntu, long)}, nil},
		{"a token over the key's limit: off, no key to set", tokens(tooLong, "8.1.3"), nil, false,
			[]string{overLine("ffmpeg", tooLong, "no upstream version number", "the version", 260)}, nil},
		// The key's length (scoped r3 F2, k1 and k2): 256 bytes at most, the
		// libraries counted; the line names the key and its length.
		{"a key of exactly the limit: off, the key given", tokens(atLimit, "8.1.3"), nil, false,
			[]string{unjudgedOff("ffmpeg", atLimit, "no upstream version number", atLimit)}, nil},
		{"a key of exactly the limit, accepted: on", tokens(atLimit, atLimit), acceptedVersions{atLimit}, true, nil,
			[]string{vouched("ffmpeg", atLimit, "no upstream version number"), vouched("ffprobe", atLimit, "no upstream version number")}},
		{"a key one byte over the limit: off, no key to set", tokens(overLimit, "8.1.3"), nil, false,
			[]string{overLine("ffmpeg", overLimit, "no upstream version number", "the version", 257)}, nil},
		{"seven libraries swapped: off, the key given", libs(pkg, swapped[:7]...), nil, false, []string{
			unjudgedOff("ffmpeg", pkg, cause7, key7), unjudgedOff("ffprobe", pkg, cause7, key7)}, nil},
		{"seven libraries swapped, accepted: on", libs(pkg, swapped[:7]...), acceptedVersions{key7}, true, nil,
			[]string{vouched("ffmpeg", key7, cause7), vouched("ffprobe", key7, cause7)}},
		{"eight libraries swapped: off, no key to set, the key's length named", libs(pkg, swapped...), nil, false, []string{
			overLine("ffmpeg", pkg, cause8, "the version and its libraries", len(key8)),
			overLine("ffprobe", pkg, cause8, "the version and its libraries", len(key8))}, nil},
		// The key's characters (scoped r3 I2): the hint offers no key that
		// validate would refuse, and says why.
		{"a version holding a non-ASCII character: off, no key to set", tokens("N-119000-gé", "8.1.3"), nil, false, []string{
			"[video_gate_bot] video: ffmpeg \"N-119000-gé\", no upstream version number, cannot be judged against the floor (" + floor + "); " +
				"video watching is off (its version holds characters other than the printable ASCII video.accept_tool_version takes, so it cannot be vouched for)"}, nil},
		{"a version holding a control character: off, no key to set", tokens("8.1.3", "N-1-g0\x01x"), nil, false, []string{
			"[video_gate_bot] video: ffprobe \"N-1-g0\\x01x\", no upstream version number, cannot be judged against the floor (" + floor + "); " +
				"video watching is off (its version holds characters other than the printable ASCII video.accept_tool_version takes, so it cannot be vouched for)"}, nil},
		{"a version holding DEL: off, no key to set", tokens("8.1.3", "N-1-g0\x7fx"), nil, false, []string{
			"[video_gate_bot] video: ffprobe \"N-1-g0\\x7fx\", no upstream version number, cannot be judged against the floor (" + floor + "); " +
				"video watching is off (its version holds characters other than the printable ASCII video.accept_tool_version takes, so it cannot be vouched for)"}, nil},
		// A token holding "@" has no key: its key would be another build's.
		{"a version holding an @, the key of a build on other libraries: off, that build accepted", func(tool string) (string, error) {
			if tool == "ffmpeg" {
				return versionOutput(tool, "8.1.3", otherLib), nil
			}
			return versionOutput(tool, "8.1.3@libavformat=61.7.100"), nil
		}, acceptedVersions{"8.1.3@libavformat=61.7.100"}, false, []string{atLine("ffprobe", "8.1.3@libavformat=61.7.100")},
			[]string{vouched("ffmpeg", "8.1.3@libavformat=61.7.100", mismatch)}},
		{"a version holding an @: off, no key to set", tokens("N-1-g0@x", "8.1.3"), nil, false, []string{
			"[video_gate_bot] video: ffmpeg \"N-1-g0@x\", no upstream version number, cannot be judged against the floor (" + floor + "); " +
				"video watching is off (its version holds an \"@\", which video.accept_tool_version's keys keep for the libraries, so it cannot be vouched for)"}, nil},
		// An entry naming such a version is explained by its off line, as one
		// naming a release below the floor is: no warning that it names
		// neither tool's build, beside an entry another build marks seen or
		// alone.
		{"a version holding an @ named beside an accepted build: off, no stale warning", tokens("6.1.1-3ubuntu5", "N-1-g0@x"),
			acceptedVersions{"6.1.1-3ubuntu5", "N-1-g0@x"}, false, []string{atLineOf("ffprobe", "N-1-g0@x", "no upstream version number")},
			[]string{vouched("ffmpeg", "6.1.1-3ubuntu5", ubuntu)}},
		{"a version holding an @ named beside a release below the floor, named: off, no stale warning", tokens("8.1.2", "N-1-g0@x"),
			acceptedVersions{"8.1.2", "N-1-g0@x"}, false, []string{below("ffmpeg", "8.1.2") + neverBelow,
				atLineOf("ffprobe", "N-1-g0@x", "no upstream version number")}, nil},
		{"ffmpeg's version holding an @ named beside ffprobe's release below the floor, named: off, no stale warning",
			tokens("8.1.3@libavformat=61.7.100", "8.1.2"), acceptedVersions{"8.1.3@libavformat=61.7.100", "8.1.2"}, false,
			[]string{atLine("ffmpeg", "8.1.3@libavformat=61.7.100"), below("ffprobe", "8.1.2") + neverBelow}, nil},
		{"a version holding an @ named alone: off, no warning", tokens("8.1.3", "N-1-g0@x"), acceptedVersions{"N-1-g0@x"}, false,
			[]string{atLineOf("ffprobe", "N-1-g0@x", "no upstream version number")}, nil},
		{"a version holding an @ named beside a stale entry: off, the stale one warned", tokens("8.1.3", "N-1-g0@x"),
			acceptedVersions{"N-1-g0@x", "9.9.9-junk"}, false, []string{atLineOf("ffprobe", "N-1-g0@x", "no upstream version number")},
			[]string{stale("9.9.9-junk")}},
		// An entry names a build whole: one the version is a prefix of, with
		// no "@" right after it, names another build and is warned of.
		{"8.1.2 named, and an entry it is a prefix of: off, the note, that entry warned", tokens("8.1.2", "8.1.2"),
			acceptedVersions{"8.1.2", "8.1.2-1"}, false, []string{below("ffmpeg", "8.1.2") + neverBelow, below("ffprobe", "8.1.2") + neverBelow},
			[]string{stale("8.1.2-1")}},
		{"an entry 8.1.2 is a prefix of, beside an accepted build: off, no note, that entry warned", tokens("6.1.1-3ubuntu5", "8.1.2"),
			acceptedVersions{"6.1.1-3ubuntu5", "8.1.2-1"}, false, []string{below("ffprobe", "8.1.2")},
			[]string{vouched("ffmpeg", "6.1.1-3ubuntu5", ubuntu), stale("8.1.2-1")}},
		{"an entry a version holding an @ is a prefix of, beside an accepted build: off, that entry warned", tokens("6.1.1-3ubuntu5", "N-1-g0@x"),
			acceptedVersions{"6.1.1-3ubuntu5", "N-1-g0@xz"}, false, []string{atLineOf("ffprobe", "N-1-g0@x", "no upstream version number")},
			[]string{vouched("ffmpeg", "6.1.1-3ubuntu5", ubuntu), stale("N-1-g0@xz")}},
		// The "@" build's marks: an entry naming its version is marked when
		// it runs on other libraries than its build's, its key too long; and
		// one no entry names marks nothing.
		{"an @ build on other libraries, its long key's version named, beside an accepted build: off, no stale warning", func(tool string) (string, error) {
			if tool == "ffmpeg" {
				return versionOutput(tool, "6.1.1-3ubuntu5"), nil
			}
			return versionOutput(tool, longAt, swapped...), nil
		}, acceptedVersions{"6.1.1-3ubuntu5", longAt}, false,
			[]string{overLine("ffprobe", longAt, longAtCause, "the version and its libraries", len(longAtKey))},
			[]string{vouched("ffmpeg", "6.1.1-3ubuntu5", ubuntu)}},
		{"an @ build no entry names, beside an entry naming a passing build: off, no warning", tokens("8.1.3", "N-1-g0@x"),
			acceptedVersions{"8.1.3"}, false, []string{atLineOf("ffprobe", "N-1-g0@x", "no upstream version number")}, nil},
		// A build with the LCEVC decoder (blind r3 #2): off whatever its
		// version, and no key accepts it.
		{"ffmpeg with the LCEVC decoder: off", built("ffmpeg", "8.1.3", "8.1.3"), nil, false, []string{lcevcLine("ffmpeg", "8.1.3")}, nil},
		{"ffprobe with the LCEVC decoder: off", built("ffprobe", "9.1", "9.1"), nil, false, []string{lcevcLine("ffprobe", "9.1")}, nil},
		{"the LCEVC decoder disabled: on", libs("8.1.3", "configuration: --prefix=/usr --disable-liblcevc-dec"), nil, true, nil, nil},
		// Configure's spellings, and the last of an enable and a disable
		// (blind t9 #1, scoped t9 F1).
		{"the LCEVC decoder spelled with an underscore, named exactly: off", libs("8.1.3", "configuration: --enable-liblcevc_dec"),
			acceptedVersions{"8.1.3"}, false, []string{lcevcLineOf("ffmpeg", "8.1.3", "--enable-liblcevc_dec") + neverLCEVC,
				lcevcLineOf("ffprobe", "8.1.3", "--enable-liblcevc_dec") + neverLCEVC}, nil},
		{"the LCEVC decoder enabled, then disabled: on", libs("8.1.3", "configuration: --enable-liblcevc-dec --disable-liblcevc_dec"), nil, true, nil, nil},
		{"the LCEVC decoder disabled, then enabled: off", libs("9.1", "configuration: --disable-liblcevc-dec --enable-liblcevc_dec"), nil, false,
			[]string{lcevcLineOf("ffmpeg", "9.1", "--enable-liblcevc_dec"), lcevcLineOf("ffprobe", "9.1", "--enable-liblcevc_dec")}, nil},
		{"a disable inside a quoted value after the LCEVC decoder: off",
			libs("8.1.3", "configuration: --enable-liblcevc-dec --extra-cflags='-O2 --disable-liblcevc-dec -g'"), nil, false,
			[]string{lcevcLine("ffmpeg", "8.1.3"), lcevcLine("ffprobe", "8.1.3")}, nil},
		{"a distribution's package with the LCEVC decoder, named exactly: off", built("ffmpeg", "6.1.1-3ubuntu5", "8.1.3"),
			acceptedVersions{"6.1.1-3ubuntu5"}, false, []string{lcevcLine("ffmpeg", "6.1.1-3ubuntu5") + neverLCEVC}, nil},
		{"a build with the LCEVC decoder named beside an accepted one: off, no stale warning", func(tool string) (string, error) {
			if tool == "ffmpeg" {
				return versionOutput(tool, "6.1.1-3ubuntu5"), nil
			}
			return lcevc(tool, "N-121000-gabcdef0123"), nil
		}, acceptedVersions{"6.1.1-3ubuntu5", "N-121000-gabcdef0123"}, false,
			[]string{lcevcLine("ffprobe", "N-121000-gabcdef0123") + neverLCEVC}, []string{vouched("ffmpeg", "6.1.1-3ubuntu5", ubuntu)}},
		// No upstream number: off unless accepted (scoped P4, P4b).
		{"a master build: off", tokens("N-119000-g0123456789-20250501", "8.1.3"), nil, false,
			[]string{unjudgedOff("ffmpeg", "N-119000-g0123456789-20250501", "no upstream version number", "N-119000-g0123456789-20250501")}, nil},
		{"scoped P4, a master build accepted exactly: on", tokens("N-119000-g0123456789", "N-119000-g0123456789"), acceptedVersions{"N-119000-g0123456789"}, true, nil,
			[]string{vouched("ffmpeg", "N-119000-g0123456789", "no upstream version number"), vouched("ffprobe", "N-119000-g0123456789", "no upstream version number")}},
		{"scoped P4b, an unreadable 8.1.3.4 accepted exactly: on", tokens("8.1.3.4", "8.1.3.4"), acceptedVersions{"8.1.3.4"}, true, nil,
			[]string{vouched("ffmpeg", "8.1.3.4", "an unreadable version"), vouched("ffprobe", "8.1.3.4", "an unreadable version")}},
		// Libraries other than the build's (blind r2 #2): a passing number is
		// demoted, and accepted only with its libraries named; a number below
		// its floor stays off.
		{"mismatched libraries: off, the key naming them", libs("8.1.3", otherLib), nil, false, []string{
			unjudgedOff("ffmpeg", "8.1.3", mismatch, "8.1.3@libavformat=61.7.100"),
			unjudgedOff("ffprobe", "8.1.3", mismatch, "8.1.3@libavformat=61.7.100")}, nil},
		{"mismatched libraries, accepted with them: on", libs("8.1.3", otherLib), acceptedVersions{"8.1.3@libavformat=61.7.100"}, true, nil,
			[]string{vouched("ffmpeg", "8.1.3@libavformat=61.7.100", mismatch), vouched("ffprobe", "8.1.3@libavformat=61.7.100", mismatch)}},
		{"mismatched libraries, accepted by the token alone: off", libs("8.1.3", otherLib), acceptedVersions{"8.1.3"}, false, []string{
			unjudgedOff("ffmpeg", "8.1.3", mismatch, "8.1.3@libavformat=61.7.100"),
			unjudgedOff("ffprobe", "8.1.3", mismatch, "8.1.3@libavformat=61.7.100")}, nil},
		{"blind r2: other libraries than the vouched ones: off", libs("8.1.3", "libavformat    62.  3.100 / 58. 76.100"), acceptedVersions{"8.1.3@libavformat=61.7.100"}, false,
			[]string{unjudgedOff("ffmpeg", "8.1.3", "a release whose libraries are not those it was built with, its libavformat 58.76.100, not the 62.3.100 it was built with", "8.1.3@libavformat=58.76.100"),
				unjudgedOff("ffprobe", "8.1.3", "a release whose libraries are not those it was built with, its libavformat 58.76.100, not the 62.3.100 it was built with", "8.1.3@libavformat=58.76.100")}, nil},
		{"scoped P7, a micro version alone: off", libs("8.1.3", "libavformat    62.  3.100 / 62.  3.101"), nil, false, []string{
			unjudgedOff("ffmpeg", "8.1.3", "a release whose libraries are not those it was built with, its libavformat 62.3.101, not the 62.3.100 it was built with", "8.1.3@libavformat=62.3.101"),
			unjudgedOff("ffprobe", "8.1.3", "a release whose libraries are not those it was built with, its libavformat 62.3.101, not the 62.3.100 it was built with", "8.1.3@libavformat=62.3.101")}, nil},
		{"blind r2, 7.1 with mismatched libraries, named: off", libs("7.1", "libavformat    61.  7.100 / 61.  9.100"), acceptedVersions{"7.1"}, false, []string{
			below("ffmpeg", "7.1") + " (video.accept_tool_version vouches only for a build the bot cannot judge, never for a release below its branch's floor)",
			below("ffprobe", "7.1") + " (video.accept_tool_version vouches only for a build the bot cannot judge, never for a release below its branch's floor)"}, nil},
		{"no version line: off", func(string) (string, error) { return "garbage\n", nil }, nil, false, []string{
			"[video_gate_bot] video: ffmpeg, no version line, cannot be judged against the floor (" + floor + "); video watching is off",
			"[video_gate_bot] video: ffprobe, no version line, cannot be judged against the floor (" + floor + "); video watching is off"}, nil},
		// A failed version run is off; the other tool is still read.
		{"ffmpeg's run fails: off", func(tool string) (string, error) {
			if tool == "ffmpeg" {
				return "", failed
			}
			return versionOutput(tool, "8.1.3"), nil
		}, nil, false, []string{"[video_gate_bot] video: could not read the ffmpeg version (simulated: exit status 1); video watching is off"}, nil},
		{"ffprobe's run fails: off", func(tool string) (string, error) {
			if tool == "ffprobe" {
				return "", failed
			}
			return versionOutput(tool, "8.1.3"), nil
		}, nil, false, []string{"[video_gate_bot] video: could not read the ffprobe version (simulated: exit status 1); video watching is off"}, nil},
		// The key never lets a release below its floor run, and warns when it
		// accepts nothing.
		{"a release below the floor, named: off", tokens("8.1.2", "8.1.3"), acceptedVersions{"8.1.2"}, false,
			[]string{below("ffmpeg", "8.1.2") + " (video.accept_tool_version vouches only for a build the bot cannot judge, never for a release below its branch's floor)"}, nil},
		{"a release below the floor named with its libraries: off", libs("7.1", "libavformat    61.  7.100 / 61.  9.100"), acceptedVersions{"7.1@libavformat=61.9.100"}, false, []string{
			below("ffmpeg", "7.1") + " (video.accept_tool_version vouches only for a build the bot cannot judge, never for a release below its branch's floor)",
			below("ffprobe", "7.1") + " (video.accept_tool_version vouches only for a build the bot cannot judge, never for a release below its branch's floor)"}, nil},
		{"a release below the floor named beside an accepted build: off, no stale warning", tokens("6.1.1-3ubuntu5", "8.1.2"), acceptedVersions{"6.1.1-3ubuntu5", "8.1.2"}, false,
			[]string{below("ffprobe", "8.1.2") + " (video.accept_tool_version vouches only for a build the bot cannot judge, never for a release below its branch's floor)"},
			[]string{vouched("ffmpeg", "6.1.1-3ubuntu5", ubuntu)}},
		{"mismatched libraries named by the token alone beside an accepted build: off, warned", func(tool string) (string, error) {
			if tool == "ffmpeg" {
				return versionOutput(tool, "6.1.1-3ubuntu5"), nil
			}
			return versionOutput(tool, "8.1.3", otherLib), nil
		}, acceptedVersions{"6.1.1-3ubuntu5", "8.1.3"}, false,
			[]string{unjudgedOff("ffprobe", "8.1.3", mismatch, "8.1.3@libavformat=61.7.100")},
			[]string{vouched("ffmpeg", "6.1.1-3ubuntu5", ubuntu), stale("8.1.3")}},
		{"the key set, both at the floor: on, warned", tokens("8.1.3", "8.1.3"), acceptedVersions{"6.1.1-3ubuntu5"}, true, nil, []string{needless}},
		{"a passing build named beside a release below the floor: off, warned it passes", tokens("8.1.3", "8.1.2"), acceptedVersions{"8.1.3", "8.1.2"}, false,
			[]string{below("ffprobe", "8.1.2") + " (video.accept_tool_version vouches only for a build the bot cannot judge, never for a release below its branch's floor)"},
			[]string{passing("8.1.3", "ffmpeg")}},
		{"a passing build named beside an accepted one: on, warned it passes", tokens("6.1.1-3ubuntu5", "9.1"), acceptedVersions{"9.1", "6.1.1-3ubuntu5"}, true, nil,
			[]string{vouched("ffmpeg", "6.1.1-3ubuntu5", ubuntu), passing("9.1", "ffprobe")}},
		{"a passing build's version named, the other tool's LCEVC build of it noted: off, no warning", built("ffprobe", "9.1", "9.1"),
			acceptedVersions{"9.1"}, false, []string{lcevcLine("ffprobe", "9.1") + neverLCEVC}, nil},
		// A below number behind any prefix without a digit (blind t9 #2): off,
		// and no key accepts it; one behind a prefix that holds a digit is
		// not judged, and a key accepts it, as any unread token.
		{"blind t9 #2, release-8.1.2 named: off", tokens("release-8.1.2", "8.1.3"), acceptedVersions{"release-8.1.2"}, false,
			[]string{below("ffmpeg", "release-8.1.2") + " (video.accept_tool_version vouches only for a build the bot cannot judge, never for a release below its branch's floor)"}, nil},
		{"blind t9 #2, ffmpeg-8.1.2 named: off", tokens("8.1.3", "ffmpeg-8.1.2"), acceptedVersions{"ffmpeg-8.1.2"}, false,
			[]string{below("ffprobe", "ffmpeg-8.1.2") + " (video.accept_tool_version vouches only for a build the bot cannot judge, never for a release below its branch's floor)"}, nil},
		{"blind t9 #2, FFmpeg-n8.1.2 named: off", tokens("FFmpeg-n8.1.2", "FFmpeg-n8.1.2"), acceptedVersions{"FFmpeg-n8.1.2"}, false, []string{
			below("ffmpeg", "FFmpeg-n8.1.2") + " (video.accept_tool_version vouches only for a build the bot cannot judge, never for a release below its branch's floor)",
			below("ffprobe", "FFmpeg-n8.1.2") + " (video.accept_tool_version vouches only for a build the bot cannot judge, never for a release below its branch's floor)"}, nil},
		{"blind t9 #2, x8.1.2 named: off", tokens("x8.1.2", "8.1.3"), acceptedVersions{"x8.1.2"}, false,
			[]string{below("ffmpeg", "x8.1.2") + " (video.accept_tool_version vouches only for a build the bot cannot judge, never for a release below its branch's floor)"}, nil},
		{"blind t9 #2, nv8.1.2 named: off", tokens("nv8.1.2", "8.1.3"), acceptedVersions{"nv8.1.2"}, false,
			[]string{below("ffmpeg", "nv8.1.2") + " (video.accept_tool_version vouches only for a build the bot cannot judge, never for a release below its branch's floor)"}, nil},
		{"release-8.1.3, not judged: off, the key offered", tokens("release-8.1.3", "8.1.3"), nil, false,
			[]string{unjudgedOff("ffmpeg", "release-8.1.3", "no upstream version number", "release-8.1.3")}, nil},
		{"release-8.1.3 named: on", tokens("release-8.1.3", "8.1.3"), acceptedVersions{"release-8.1.3"}, true, nil,
			[]string{vouched("ffmpeg", "release-8.1.3", "no upstream version number")}},
		{"x264-8.1.2, its prefix holding a digit, named: on", tokens("x264-8.1.2", "8.1.3"), acceptedVersions{"x264-8.1.2"}, true, nil,
			[]string{vouched("ffmpeg", "x264-8.1.2", "no upstream version number")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onPath(t)
			stubGate(t, func() (int, error) { return 7, nil }, reporting(sandboxReport{ABI: 7, Seccomp: true, TaskCap: true}))
			runs := stubVersions(t, tc.run)
			logged.Reset()
			warned.Reset()
			b := videoGateBotExact(t, setupTestDB(t), &VideoConfig{AcceptToolVersion: tc.accept})
			assert.Equal(t, int32(2), runs.Load(), "one version run for each tool")
			assert.Equal(t, tc.on, b.videoOn())
			assert.Equal(t, tc.off, linesWith(logged.String(), "video watching is off"), "the lines that turn video off")
			assert.Equal(t, tc.warns, linesWith(warned.String(), "Warning"), "the warnings")
			if !tc.on {
				assert.Nil(t, b.video)
				assert.NotContains(t, logged.String(), "sandbox on", "nothing of the sandbox's")
				return
			}
			require.NotNil(t, b.video)
			assertSandboxLines(t, logged.String(), "[video_gate_bot] video: ffmpeg sandbox on (Landlock ABI 7, seccomp filter")
			for _, tool := range []string{"ffmpeg", "ffprobe"} {
				out, _ := tc.run(tool)
				first, _, _ := strings.Cut(out, "\n")
				first = first[:min(len(first), maxVersionLine)] // the log keeps that much of it
				assert.Contains(t, videoLines(logged.String()), "[video_gate_bot] video: "+strconv.Quote(first), "%s's version line", tool)
			}
		})
	}

	// The floor the log names is the table's (branchFloors), whatever it
	// holds: a floor changed there is the floor the off lines give.
	t.Run("a floor changed in the table: the lines name it", func(t *testing.T) {
		onPath(t)
		stubGate(t, func() (int, error) { return 7, nil }, reporting(sandboxReport{ABI: 7, Seccomp: true, TaskCap: true}))
		stubVersions(t, tokens("8.1.3", "9.0.2"))
		prevFloors := branchFloors
		t.Cleanup(func() { branchFloors = prevFloors })
		type floors = []struct{ major, minor, patch int }
		for _, f := range []struct {
			table floors
			text  string
			off   []string
		}{
			{floors{{8, 1, 4}, {9, 0, 3}}, "8.1.4 or later of 8.1, 9.0.3 or later of 9.0, or 9.1 or later", []string{"ffmpeg 8.1.3", "ffprobe 9.0.2"}},
			{floors{{9, 0, 2}}, "9.0.2 or later of 9.0, or 9.1 or later", []string{"ffmpeg 8.1.3"}},
			{nil, "9.1 or later", []string{"ffmpeg 8.1.3", "ffprobe 9.0.2"}},
		} {
			branchFloors = f.table
			logged.Reset()
			warned.Reset()
			b := videoGateBotExact(t, setupTestDB(t), &VideoConfig{})
			assert.False(t, b.videoOn(), "%v", f.table)
			var want []string
			for _, release := range f.off {
				want = append(want, "[video_gate_bot] video: "+release+" is below the floor ("+f.text+"), whose releases carry the fixes for "+fixes+"; video watching is off")
			}
			assert.Equal(t, want, linesWith(logged.String(), "video watching is off"), "%v", f.table)
			assert.Empty(t, warned.String())
		}
	})

	// Under the opt-out, a gate the floor turns off takes back its grant, and
	// never warns that ffmpeg runs without a sandbox.
	t.Run("below the floor under allow_unsandboxed: off, no grant kept", func(t *testing.T) {
		onPath(t)
		stubGate(t, func() (int, error) { return 0, errors.New("simulated: no Landlock") }, reporting(sandboxReport{Seccomp: true, TaskCap: true}))
		stubVersions(t, tokens("8.1.2", "8.1.3"))
		before := unsandboxedGrants.Load()
		logged.Reset()
		warned.Reset()
		b := videoGateBotExact(t, setupTestDB(t), &VideoConfig{AllowUnsandboxed: true})
		assert.False(t, b.videoOn())
		assert.Equal(t, before, unsandboxedGrants.Load(), "the grant goes with the gate")
		assert.Contains(t, logged.String(), below("ffmpeg", "8.1.2"))
		assert.Empty(t, warned.String())
	})

	// The real version runs with every tool slot held: each run's wait runs
	// out within its deadline, and video is off, failing closed (V4).
	t.Run("every tool slot held: off", func(t *testing.T) {
		onPath(t)
		stubGate(t, func() (int, error) { return 0, errors.New("simulated: no Landlock") }, reporting(sandboxReport{Seccomp: true, TaskCap: true}))
		prevTimeout := versionTimeout
		versionTimeout = 300 * time.Millisecond
		t.Cleanup(func() { versionTimeout = prevTimeout })
		for range cap(toolSlots) {
			toolSlots <- struct{}{}
		}
		t.Cleanup(func() {
			for range cap(toolSlots) {
				<-toolSlots
			}
		})
		before := unsandboxedGrants.Load()
		logged.Reset()
		warned.Reset()
		start := time.Now()
		b := videoGateBotExact(t, setupTestDB(t), &VideoConfig{AllowUnsandboxed: true})
		assert.False(t, b.videoOn())
		assert.Less(t, time.Since(start), 10*time.Second, "bounded by the two runs' deadlines")
		assert.Equal(t, []string{
			"[video_gate_bot] video: could not read the ffmpeg version (ffmpeg: waiting for a slot: context deadline exceeded); video watching is off",
			"[video_gate_bot] video: could not read the ffprobe version (ffprobe: waiting for a slot: context deadline exceeded); video watching is off",
		}, linesWith(logged.String(), "video watching is off"))
		assert.Equal(t, before, unsandboxedGrants.Load(), "the grant goes with the gate")
	})

	// ffmpeg alone on PATH: off for the missing ffprobe, before the version
	// is ever asked.
	t.Run("ffprobe missing: off, no version run", func(t *testing.T) {
		dir := t.TempDir()
		name := "ffmpeg"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 0\n"), 0o700)) // #nosec G306 -- an executable stand-in
		t.Setenv("PATH", dir)
		unpinTools(t)
		runs := stubVersions(t, tokens("8.1.3", "8.1.3"))
		logged.Reset()
		warned.Reset()
		b := videoGateBotExact(t, setupTestDB(t), &VideoConfig{})
		assert.False(t, b.videoOn())
		assert.Nil(t, b.video)
		assert.Equal(t, []string{"[video_gate_bot] video: ffmpeg/ffprobe not found on PATH; video watching is off"}, videoLines(logged.String()))
		assert.Zero(t, runs.Load())
	})
}
