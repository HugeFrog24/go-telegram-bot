package main

import (
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Ruling 17, on any OS: the guard's decision of where a run's input
// directory may lie among the bot's places, on synthetic Linux paths and
// links (sandbox_linux_test.go runs the same against a real filesystem).

// fakeLinks resolves a slash path as a filesystem with links would: each
// prefix that is a link is replaced by where it points, until none is.
func fakeLinks(links map[string]string) func(string) string {
	return func(p string) string {
		for range 16 {
			changed := false
			for from, to := range links {
				if rest, ok := strings.CutPrefix(p, from); ok && (rest == "" || rest[0] == '/') {
					p, changed = to+rest, true
				}
			}
			if !changed {
				break
			}
		}
		return p
	}
}

// appPlaces is a bot run in /app.
var appPlaces = botPaths{wd: "/app", config: "/app/config", data: "/app/data", videos: "/app/data/videos",
	configFiles: []string{"/app/config/bot.json", "/secrets/bot.json"}}

func TestInputDirRefusal(t *testing.T) {
	links := map[string]string{
		"/repo":                      "/app",            // a link to the working directory
		"/app/data/videos/1/44_0/v1": "/app/data/other", // a link in the store to beneath data/
		"/app/data/videos/1/45_0/v1": "/tmp/out",        // and to outside it
		"/app/config/linked.json":    "/secrets/bot.json",
	}
	refuse := func(t *testing.T, p botPaths, real func(string) string, dir, what string) {
		t.Helper()
		err := inputDirRefusal(dir, real(dir), p, real)
		assert.ErrorContains(t, err, "the input directory", what)
		assert.ErrorIs(t, err, errInputDirRefused, what) // HC2-10: every refusal is the sentinel
	}
	allow := func(t *testing.T, p botPaths, real func(string) string, dir, what string) {
		t.Helper()
		assert.NoError(t, inputDirRefusal(dir, real(dir), p, real), what)
	}
	real := fakeLinks(links)
	for dir, what := range map[string]string{
		"/app":                         "the working directory",
		"/repo":                        "a link to it",
		"/app/config":                  "config/",
		"/app/config/sub":              "beneath config/",
		"/app/data":                    "data/",
		"/app/data/other":              "beneath data/, outside the store",
		"/app/src":                     "beneath the working directory, outside data/",
		"/app/data/videos":             "the store's root",
		"/repo/data/videos":            "the store's root through a link",
		"/app/data/videos/1":           "a bot's directory in the store",
		"/app/data/videos/1/42_0":      "a conversation's directory",
		"/app/data/videos/1/42_0/v1/x": "beneath a video's directory",
		"/app/data/videos/1/44_0/v1":   "a link in the store to beneath data/",
		"/app/data/videos/1/45_0/v1":   "a link in the store to outside it",
		"/":                            "above everything",
		"/secrets":                     "one holding a config file's target",
	} {
		refuse(t, appPlaces, real, dir, what)
	}
	allow(t, appPlaces, real, "/app/data/videos/1/42_0/v1", "a video's own directory")
	// Round 1 named this one's Business digest "ab": no conversation's
	// directory is named so (videoConvDir), so E7 refuses it (below).
	allow(t, appPlaces, real, "/app/data/videos/2/-100500_7_"+strings.Repeat("ab", 32)+"/v123", "another bot's, another conversation's")
	allow(t, appPlaces, real, "/repo/data/videos/1/42_0/v1", "through a link to the working directory")
	allow(t, appPlaces, real, "/tmp/out", "the outside directory named as itself")
	allow(t, appPlaces, real, "/tmp/job123", "a job's own temp directory")

	t.Run("a store linked elsewhere", func(t *testing.T) {
		real := fakeLinks(map[string]string{"/app/data/videos": "/mnt/videos"})
		allow(t, appPlaces, real, "/app/data/videos/1/42_0/v1", "named beneath data/")
		allow(t, appPlaces, real, "/mnt/videos/1/42_0/v1", "named where it lies")
		refuse(t, appPlaces, real, "/mnt/videos", "its root")
		refuse(t, appPlaces, real, "/mnt", "one holding it")
		refuse(t, appPlaces, real, "/mnt/videos/1/42_0", "a conversation's directory")
		// E8 (scoped m3, MS8): a link in that store, at a video's place, to
		// outside every place of the bot's, named beneath data/: only its
		// name tells it is the store's.
		real = fakeLinks(map[string]string{"/app/data/videos": "/mnt/videos", "/mnt/videos/1/45_0/v1": "/tmp/out"})
		refuse(t, appPlaces, real, "/app/data/videos/1/45_0/v1", "a link in it to outside, named beneath data/")
		allow(t, appPlaces, real, "/tmp/out", "where it points, named as itself")
	})
	t.Run("a store linked into config/", func(t *testing.T) {
		real := fakeLinks(map[string]string{"/app/data/videos": "/app/config/videos"})
		refuse(t, appPlaces, real, "/app/data/videos/1/42_0/v1", "config/ stays refused")
	})
	t.Run("a bot in /", func(t *testing.T) {
		p := botPaths{wd: "/", config: "/config", data: "/data", videos: "/data/videos"}
		real := fakeLinks(nil)
		allow(t, p, real, "/tmp/job123", "/ itself counts as no place")
		allow(t, p, real, "/data/videos/1/42_0/v1", "a video's own directory")
		refuse(t, p, real, "/data/x", "beneath data/")
		refuse(t, p, real, "/config/x", "beneath config/")
	})

	// E7 (scoped m2/SG1, SG2; blind #4/P5): Ruling 17's hardening.
	t.Run("within the resolved store, only a video's own directory", func(t *testing.T) {
		real := fakeLinks(map[string]string{"/app/data/videos": "/mnt/videos", "/tmp/conv": "/mnt/videos/1/42_0", "/tmp/bot": "/mnt/videos/1",
			"/tmp/video": "/mnt/videos/1/42_0/v1"})
		refuse(t, appPlaces, real, "/tmp/conv", "a conversation's directory of a store linked elsewhere, named through a link outside it")
		refuse(t, appPlaces, real, "/tmp/bot", "a bot's directory, so named")
		refuse(t, appPlaces, real, "/tmp/video", "a video's own directory, named through a link outside the store")
		allow(t, appPlaces, real, "/mnt/videos/1/42_0/v1", "named where it lies")
	})
	t.Run("a store that holds the working directory or data/ is none", func(t *testing.T) {
		p := botPaths{wd: "/srv/app", config: "/srv/app/config", data: "/srv/app/data", videos: "/srv/app/data/videos"}
		for _, target := range []string{"/srv", "/srv/app", "/srv/app/data", "/"} {
			real := fakeLinks(map[string]string{"/srv/app/data/videos": target})
			refuse(t, p, real, "/srv/app/data/x", "beneath data/, the store linked to "+target)
			refuse(t, p, real, "/srv/app/src/y", "beneath the working directory, the store linked to "+target)
			refuse(t, p, real, "/srv/app/x/y/z", "three levels below the working directory, the store linked to "+target)
		}
		// Each alone, with a working directory and a data/ named as a bot's
		// directory in the store would be: what lies beneath them, named as
		// a video's own directory there, stays refused.
		wd := botPaths{wd: "/srv/7", config: "/srv/7/config", data: "/data7", videos: "/srv/7/store"}
		refuse(t, wd, fakeLinks(map[string]string{"/srv/7/store": "/srv"}), "/srv/7/42_0/v1", "beneath the working directory, which the store holds")
		data := botPaths{wd: "/app", config: "/app/config", data: "/app/data", videos: "/app/store"}
		refuse(t, data, fakeLinks(map[string]string{"/app/data": "/var/5", "/app/store": "/var"}), "/var/5/42_0/v1",
			"beneath data/, which the store holds")
	})
	// Scoped r2 I-1 (SG3), blind r2 #2 (P4): a store that counts as none
	// allows nothing, and still refuses whatever lies in it or is named in
	// it, as d371ea5 did: a bot's directory, a conversation's (every video
	// of it), a video's own, and anything else of it, however named. With
	// the store linked to /srv, a proper ancestor of the working directory,
	// these lie outside the working directory and data/.
	t.Run("a store that counts as none still refuses what lies in it", func(t *testing.T) {
		p := botPaths{wd: "/srv/app", config: "/srv/app/config", data: "/srv/app/data", videos: "/srv/app/data/videos",
			configFiles: []string{"/srv/app/config/bot.json"}}
		real := fakeLinks(map[string]string{"/srv/app/data/videos": "/srv"})
		for dir, what := range map[string]string{
			"/srv/app/data/videos/other":     "a directory of the store's that is no video's",
			"/srv/app/data/videos/other/x/y": "three levels of nothing",
			"/srv/app/data/videos/1":         "a bot's directory",
			"/srv/app/data/videos/1/42_0":    "a conversation's directory",
			"/srv/app/data/videos/1/42_0/v1": "a video's own directory",
			"/srv/1":                         "a bot's directory, named where it lies",
			"/srv/1/42_0":                    "a conversation's directory, named where it lies",
			"/srv/1/42_0/v1":                 "a video's own directory, named where it lies",
		} {
			refuse(t, p, real, dir, what+", the store linked to /srv")
		}
		for _, target := range []string{"/srv/app", "/srv/app/data"} {
			real := fakeLinks(map[string]string{"/srv/app/data/videos": target})
			for _, dir := range []string{"/srv/app/data/videos/1", "/srv/app/data/videos/1/42_0", "/srv/app/data/videos/1/42_0/v1"} {
				refuse(t, p, real, dir, dir+", the store linked to "+target)
			}
		}
	})
	// Scoped r3 Minor 1 (SJ2b), blind r3 #2 (P3): a store that resolves to
	// / is none of the bot's own, and refuses what lies in it as any store
	// does: every input directory. From d371ea5 to 3ed20d1 it was mapped to
	// no store (/ counts as no place for the bot's other places), so its
	// refusals were skipped, and a conversation's or a bot's directory named
	// in it was allowed. Links resolve to clean paths, as on Linux.
	t.Run("a store at / refuses every input directory", func(t *testing.T) {
		clean := func(links map[string]string) func(string) string {
			real := fakeLinks(links)
			return func(p string) string { return path.Clean(real(p)) }
		}
		p := botPaths{wd: "/srv/app", config: "/srv/app/config", data: "/srv/app/data", videos: "/srv/app/data/videos",
			configFiles: []string{"/srv/app/config/bot.json"}}
		real := clean(map[string]string{"/srv/app/data/videos": "/"})
		for dir, what := range map[string]string{
			"/srv/app/data/videos/1":         "a bot's directory, named in the store",
			"/srv/app/data/videos/1/42_0":    "a conversation's directory, named in the store",
			"/srv/app/data/videos/1/42_0/v1": "a video's own directory, named in the store",
			"/1":                             "a bot's directory, named where it lies",
			"/1/42_0":                        "a conversation's directory, named where it lies",
			"/1/42_0/v1":                     "a video's own directory, named where it lies",
			"/tmp/job123":                    "a job's own temp directory",
			"/mnt/videos/1/42_0/v1":          "a directory elsewhere",
		} {
			refuse(t, p, real, dir, what+", the store at /")
		}
		root := botPaths{wd: "/", config: "/config", data: "/data", videos: "/data/videos"}
		real = clean(map[string]string{"/data/videos": "/"})
		for _, dir := range []string{"/tmp/job123", "/data/videos/1/42_0/v1", "/1/42_0/v1"} {
			refuse(t, root, real, dir, dir+", a bot in / with its store at /")
		}
		allow(t, root, clean(nil), "/tmp/job123", "a bot in / with its store in place still runs")
	})
	t.Run("each component named as the store names it", func(t *testing.T) {
		real := fakeLinks(nil)
		for _, dir := range []string{
			"/app/data/videos/x/y/z",
			"/app/data/videos/1/42_0/notaref",
			"/app/data/videos/1/notaconv/v1",
			"/app/data/videos/1/42/v1",
			"/app/data/videos/1/42_0_ab/v1",
			"/app/data/videos/1/42_0_" + strings.Repeat("AB", 32) + "/v1",
			"/app/data/videos/1/042_0/v1",
			"/app/data/videos/1/42_00/v1",
			"/app/data/videos/01/42_0/v1",
			"/app/data/videos/0/42_0/v1",
			"/app/data/videos/-1/42_0/v1",
			"/app/data/videos/1/42_0/v01",
			"/app/data/videos/1/42_0/v0",
		} {
			refuse(t, appPlaces, real, dir, dir)
		}
		allow(t, appPlaces, real, "/app/data/videos/12/-1001234567890_0/v999999999", "a group's, the largest ref")
	})
	t.Run("the name and where it resolves agree", func(t *testing.T) {
		real := fakeLinks(map[string]string{"/app/data/videos/1/42_0/v1": "/app/data/videos/2/77_0/v9"})
		refuse(t, appPlaces, real, "/app/data/videos/1/42_0/v1", "a link in the store from one video's directory to another's")
		allow(t, appPlaces, real, "/app/data/videos/2/77_0/v9", "that one, named as itself")
	})
}
