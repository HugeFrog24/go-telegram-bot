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
// ffmpeg and ffprobe on PATH (videoGateBot): the version of each that the
// gate cannot judge (a distribution's package, as Ubuntu's in CI and in
// gtb-test-ubuntu), read by running it directly; nil where the gate judges
// both, or where they are not there to run.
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
		if (r.verdict == versionDistro || r.verdict == versionUnread) && r.token != "" && !slices.Contains(accept, r.token) {
			accept = append(accept, r.token)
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

// The verdicts of a version's token (Task 8 round 2, "Judge builds, opt-in
// for distros"): a release's own number, and a builder's suffix after it,
// judged against the floor; each distribution's form, not judged; no
// upstream number, an unreadable token, mismatched libraries or no version
// line, not judged. The blind review's list is among them.
func TestJudgeToolVersion(t *testing.T) {
	const (
		pass, below, distro, unread = versionPasses, versionBelow, versionDistro, versionUnread
	)
	for _, tc := range []struct {
		token   string
		verdict versionVerdict
		why     string
	}{
		// Releases, and builders' suffixes, judged by the upstream number.
		{"8.1.3", pass, ""},
		{"n8.1.3", pass, ""},
		{"8.1.4", pass, ""},
		{"8.2", pass, ""},
		{"9.0", pass, ""},
		{"9.1", pass, ""},
		{"10.0.1", pass, ""},
		{"8.1.2", below, ""},
		{"8.1", below, ""},
		{"8.0.3", below, ""},
		{"n8.0.1", below, ""},
		{"8.0.2", below, ""},
		{"7.1", below, ""},
		{"9.0.2-essentials_build-www.gyan.dev", pass, ""},
		{"9.1-full_build-www.gyan.dev", pass, ""},
		{"8.1.3-static", pass, ""},
		{"n8.1.3-12-gabcdef0123", pass, ""},
		{"8.1.3_custom", pass, ""},
		{"7.0.2-static", below, ""},
		{"n7.1.1-56-gc2184b65d2-20250501", below, ""},
		{"7.1.1-Jellyfin", below, ""},
		{"n8.1.2-7-gdeadbeef", below, ""},
		{"8.1.2-dirty", below, ""},
		{"8.0.1-tessus", below, ""},
		// Distributions' packages: one per form of distroSuffixes.
		{"6.1.1-3ubuntu5", distro, "an Ubuntu"},
		{"4.4.2-0ubuntu0.22.04.1", distro, "an Ubuntu"},
		{"8.1.3-1ubuntu1", distro, "an Ubuntu"},
		{"5.1.6-0+deb12u1", distro, "a Debian"},
		{"7.1.2-0+deb13u1", distro, "a Debian"},
		{"7.1.2+deb13u1", distro, "a Debian"},
		{"5.1.6~deb12u1", distro, "a Debian"},
		{"7.1.1-1+b2", distro, "a Debian"},
		{"7.1.1+dfsg", distro, "a Debian"},
		{"8.1.3-1", distro, "a Debian"},
		{"7.1.1.el9", distro, "a Fedora or RHEL"},
		{"7.1.1-1.el9_4", distro, "a Fedora or RHEL"},
		{"7.1.1.fc41", distro, "a Fedora or RHEL"},
		{"8.1.3-r0", distro, "an Alpine"},
		// No upstream number, or a token the gate cannot read.
		{"N-119000-g0123456789-20250501", unread, "no upstream version number"},
		{"git-2026-11-01-abcdef", unread, "no upstream version number"},
		{"08.1.3", unread, "no upstream version number"},
		{"8.01.3", unread, "an unreadable version"},
		{"0008.0001.0003", unread, "no upstream version number"},
		{"8", unread, "no upstream version number"},
		{"8.1.3.4", unread, "an unreadable version"},
		{"8.1.3x", unread, "an unreadable version"},
		{"99999.0", unread, "no upstream version number"},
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
		for _, out := range []string{"", "\n", "ffmpeg version", "ffmpeg version \n", "ffprobe version 8.1.3 Copyright", "garbage"} {
			r := judgeToolVersion("ffmpeg", out)
			assert.Equal(t, versionUnread, r.verdict, "%q", out)
			assert.Equal(t, "no version line", r.why, "%q", out)
			assert.Empty(t, r.token, "%q", out)
		}
		long := judgeToolVersion("ffmpeg", "ffmpeg version 8.1.3-"+strings.Repeat("x", 300)+" Copyright")
		assert.Len(t, long.token, maxAcceptedVersionLen, "a token is cut for the log")
		assert.LessOrEqual(t, len(long.line), maxVersionLine)
	})

	// A shared-library build that prints one release and loads another's
	// libraries says nothing of the code that runs: unread.
	t.Run("libraries", func(t *testing.T) {
		r := judgeToolVersion("ffprobe", versionOutput("ffprobe", "8.1.3", "libavutil      60.  8.100 / 60.  8.100", "libavformat    62.  3.100 / 61.  7.100"))
		assert.Equal(t, versionUnread, r.verdict)
		assert.Equal(t, "its libavformat is 61.7.100, not the 62.3.100 it was built with", r.why)
		assert.Equal(t, "8.1.3", r.token)
		r = judgeToolVersion("ffprobe", versionOutput("ffprobe", "8.1.3", "libswresample   6.  1.100 /  6.  1.100", "libpostproc    59.  1.100 / 59.  1.100"))
		assert.Equal(t, versionPasses, r.verdict, "matching, with the widths ffmpeg prints")
		r = judgeToolVersion("ffprobe", "ffprobe version 8.1.3 Copyright\nconfiguration: --enable-gpl\n")
		assert.Equal(t, versionPasses, r.verdict, "no library lines: nothing to compare")
	})
}

// The floor, 8.1.3 (the corrected ruling): every release below it is below
// the floor, all of 8.0 and every one before 8 among them (minFFmpegMajor's
// old rule, taken in); 8.1.3 and later of 8.1, and every release from 8.2
// on, pass.
func TestBelowFFmpegFloor(t *testing.T) {
	for version, below := range map[string]bool{
		"6.1.1": true, "7.1": true, "7.1.3": true, "7.99.99": true, "8.0": true, "8.0.2": true, "8.0.3": true, "8.0.10": true,
		"8.1": true, "8.1.1": true, "8.1.2": true, "8.1.3": false, "8.1.4": false, "8.1.10": false, "8.2": false, "8.2.0": false, "8.10": false,
		"9.0": false, "9.0.2": false, "10.0": false,
	} {
		r := judgeToolVersion("ffmpeg", versionOutput("ffmpeg", version))
		require.NotEqual(t, versionUnread, r.verdict, version)
		assert.Equal(t, below, belowFFmpegFloor(r), version)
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

	_, err = parse(t, `{"accept_tool_version": 6}`)
	assert.ErrorContains(t, err, "must be a string or a list of strings")
	_, err = parse(t, `{"accept_tool_version": ["a", "b", "c"]}`)
	assert.ErrorContains(t, err, "names 3 versions: at most 2")
	for _, bad := range []string{``, `6.1.1 3ubuntu5`, strings.Repeat("x", maxAcceptedVersionLen+1), "6.1.1é", "6.1.1\t", "6.1.1\x00"} {
		raw, _ := json.Marshal(map[string]string{"accept_tool_version": bad})
		_, err := parse(t, string(raw))
		assert.ErrorContains(t, err, "is not a version as -version prints it", "%q", bad)
	}
	_, err = parse(t, `{"accept_tool_version": "`+strings.Repeat("x", maxAcceptedVersionLen)+`"}`)
	assert.NoError(t, err, "the longest allowed")
}

// The gate's version check (Task 8 and its round 2): both tools, each
// judged on its own, video on only when both pass; a release below 8.1.3,
// a build the gate cannot judge that video.accept_tool_version does not
// name exactly, and a version run that fails each turn video off, with a
// line naming the tool; an accepted build logs that the operator vouches
// for it; a key that accepts nothing warns; a missing ffprobe is off before
// any of it.
func TestNewBot_VideoGateFFmpegFloor(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var logged, warned bytes.Buffer
	prev, prevErr := InfoLogger, ErrorLogger
	InfoLogger, ErrorLogger = log.New(&logged, "", 0), log.New(&warned, "", 0)
	t.Cleanup(func() { InfoLogger, ErrorLogger = prev, prevErr })
	const why = "which carries the fixes for CVE-2026-40962, CVE-2026-30999 and others; video watching is off"
	below := func(tool, token string) string {
		return "[video_gate_bot] video: " + tool + " " + token + " is below 8.1.3, " + why
	}
	unjudgedOff := func(tool, token, cause string) string {
		return "[video_gate_bot] video: " + tool + " \"" + token + "\", " + cause + ", cannot be judged against 8.1.3; video watching is off " +
			"(to vouch for this exact build, set video.accept_tool_version to \"" + token + "\")"
	}
	const ubuntu = "an Ubuntu package, whose version does not show the fixes it carries"
	vouched := func(tool, token, cause string) string {
		return "[video_gate_bot] Warning: video: " + tool + " " + token + ", " + cause + ", is accepted by video.accept_tool_version: " +
			"the bot cannot judge it, so you vouch that it carries its distribution's or builder's security fixes (those of 8.1.3 and later)"
	}
	const needless = "[video_gate_bot] Warning: video: video.accept_tool_version is set, but ffmpeg and ffprobe pass the floor without it; it accepts nothing"
	failed := errors.New("simulated: exit status 1")
	for _, tc := range []struct {
		name   string
		run    func(string) (string, error)
		accept acceptedVersions
		on     bool
		off    []string // the lines that turn video off
		warns  []string // every warning
	}{
		// The floor, on ffmpeg's number (ffprobe at it).
		{"7.1: off", tokens("7.1", "8.1.3"), nil, false, []string{below("ffmpeg", "7.1")}, nil},
		{"8.0.3: off", tokens("8.0.3", "8.1.3"), nil, false, []string{below("ffmpeg", "8.0.3")}, nil},
		{"8.0.10: off", tokens("8.0.10", "8.1.3"), nil, false, []string{below("ffmpeg", "8.0.10")}, nil},
		{"8.1, no patch number: off", tokens("8.1", "8.1.3"), nil, false, []string{below("ffmpeg", "8.1")}, nil},
		{"8.1.2: off", tokens("8.1.2", "8.1.3"), nil, false, []string{below("ffmpeg", "8.1.2")}, nil},
		{"a tag build of 8.1.2: off", tokens("n8.1.2", "8.1.3"), nil, false, []string{below("ffmpeg", "n8.1.2")}, nil},
		{"8.1.3: on", tokens("8.1.3", "8.1.3"), nil, true, nil, nil},
		{"8.1.4: on", tokens("8.1.4", "8.1.4"), nil, true, nil, nil},
		{"8.2: on", tokens("8.2", "8.2"), nil, true, nil, nil},
		{"9.0: on", tokens("9.0", "9.0"), nil, true, nil, nil},
		{"9.1: on", tokens("9.1", "9.1"), nil, true, nil, nil},
		// ffprobe is judged too (blind #1).
		{"ffprobe 8.1.2 beside ffmpeg 8.1.3: off", tokens("8.1.3", "8.1.2"), nil, false, []string{below("ffprobe", "8.1.2")}, nil},
		{"ffprobe 7.1.1, a distribution's ffmpeg accepted: off", tokens("6.1.1-3ubuntu5", "7.1.1"), acceptedVersions{"6.1.1-3ubuntu5"}, false,
			[]string{below("ffprobe", "7.1.1")}, []string{vouched("ffmpeg", "6.1.1-3ubuntu5", ubuntu)}},
		{"both 7.1: off, a line each", tokens("7.1", "7.1"), nil, false, []string{below("ffmpeg", "7.1"), below("ffprobe", "7.1")}, nil},
		// Builders' suffixes: judged by the upstream number (blind #2).
		{"gyan.dev's 9.1: on", tokens("9.1-essentials_build-www.gyan.dev", "9.1-essentials_build-www.gyan.dev"), nil, true, nil, nil},
		{"a static 8.1.3: on", tokens("8.1.3-static", "8.1.3-static"), nil, true, nil, nil},
		{"a static 7.0.2: off", tokens("7.0.2-static", "8.1.3"), nil, false, []string{below("ffmpeg", "7.0.2-static")}, nil},
		{"8.1.2-dirty: off", tokens("8.1.2-dirty", "8.1.3"), nil, false, []string{below("ffmpeg", "8.1.2-dirty")}, nil},
		{"a git describe of 8.1.2: off", tokens("n8.1.2-7-gdeadbeef", "8.1.3"), nil, false, []string{below("ffmpeg", "n8.1.2-7-gdeadbeef")}, nil},
		{"Jellyfin's 7.1.1: off", tokens("7.1.1-Jellyfin", "7.1.1-Jellyfin"), nil, false,
			[]string{below("ffmpeg", "7.1.1-Jellyfin"), below("ffprobe", "7.1.1-Jellyfin")}, nil},
		// A distribution's package: off unless accepted exactly.
		{"Ubuntu's 6.1.1: off", tokens("6.1.1-3ubuntu5", "6.1.1-3ubuntu5"), nil, false,
			[]string{unjudgedOff("ffmpeg", "6.1.1-3ubuntu5", ubuntu), unjudgedOff("ffprobe", "6.1.1-3ubuntu5", ubuntu)}, nil},
		{"Ubuntu's 6.1.1, accepted: on, vouched", tokens("6.1.1-3ubuntu5", "6.1.1-3ubuntu5"), acceptedVersions{"6.1.1-3ubuntu5"}, true, nil,
			[]string{vouched("ffmpeg", "6.1.1-3ubuntu5", ubuntu), vouched("ffprobe", "6.1.1-3ubuntu5", ubuntu)}},
		{"two builds, each accepted: on", tokens("6.1.1-3ubuntu5", "6.1.1-3ubuntu5.1"), acceptedVersions{"6.1.1-3ubuntu5", "6.1.1-3ubuntu5.1"}, true, nil,
			[]string{vouched("ffmpeg", "6.1.1-3ubuntu5", ubuntu), vouched("ffprobe", "6.1.1-3ubuntu5.1", ubuntu)}},
		{"accepted by a prefix: off", tokens("6.1.1-3ubuntu5", "6.1.1-3ubuntu5"), acceptedVersions{"6.1.1"}, false,
			[]string{unjudgedOff("ffmpeg", "6.1.1-3ubuntu5", ubuntu), unjudgedOff("ffprobe", "6.1.1-3ubuntu5", ubuntu)}, nil},
		{"accepted for one tool alone: off", tokens("6.1.1-3ubuntu5", "6.1.1-3ubuntu5.1"), acceptedVersions{"6.1.1-3ubuntu5"}, false,
			[]string{unjudgedOff("ffprobe", "6.1.1-3ubuntu5.1", ubuntu)}, []string{vouched("ffmpeg", "6.1.1-3ubuntu5", ubuntu)}},
		{"Debian's 5.1.6: off", tokens("5.1.6-0+deb12u1", "5.1.6-0+deb12u1"), nil, false,
			[]string{unjudgedOff("ffmpeg", "5.1.6-0+deb12u1", "a Debian package, whose version does not show the fixes it carries"),
				unjudgedOff("ffprobe", "5.1.6-0+deb12u1", "a Debian package, whose version does not show the fixes it carries")}, nil},
		// No upstream number, mismatched libraries: off unless accepted.
		{"a master build: off", tokens("N-119000-g0123456789-20250501", "8.1.3"), nil, false,
			[]string{unjudgedOff("ffmpeg", "N-119000-g0123456789-20250501", "no upstream version number")}, nil},
		{"mismatched libraries: off", func(tool string) (string, error) {
			return versionOutput(tool, "8.1.3", "libavformat    62.  3.100 / 61.  7.100"), nil
		}, nil, false, []string{
			unjudgedOff("ffmpeg", "8.1.3", "its libavformat is 61.7.100, not the 62.3.100 it was built with"),
			unjudgedOff("ffprobe", "8.1.3", "its libavformat is 61.7.100, not the 62.3.100 it was built with")}, nil},
		{"no version line: off", func(string) (string, error) { return "garbage\n", nil }, nil, false, []string{
			"[video_gate_bot] video: ffmpeg, no version line, cannot be judged against 8.1.3; video watching is off",
			"[video_gate_bot] video: ffprobe, no version line, cannot be judged against 8.1.3; video watching is off"}, nil},
		// A failed version run is off (V4); the other tool is still read.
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
		// The key never lets a release below the floor run, and warns when it
		// accepts nothing.
		{"a release below the floor, named: off", tokens("8.1.2", "8.1.3"), acceptedVersions{"8.1.2"}, false,
			[]string{below("ffmpeg", "8.1.2") + " (video.accept_tool_version vouches only for a build the bot cannot judge, never for a release below the floor)"}, nil},
		{"the key set, both at the floor: on, warned", tokens("8.1.3", "8.1.3"), acceptedVersions{"6.1.1-3ubuntu5"}, true, nil, []string{needless}},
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
				assert.Contains(t, videoLines(logged.String()), "[video_gate_bot] video: "+strconv.Quote(first), "%s's version line", tool)
			}
		})
	}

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
