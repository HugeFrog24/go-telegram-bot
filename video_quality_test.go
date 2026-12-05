package main

// HC2-22: a video over Telegram's 20 MB download limit is watched from a
// smaller quality of it, when Telegram offers one (Video.qualities, Bot API
// 9.4): only a video whose own size Telegram gives and is over the limit,
// from the largest of its qualities whose size is given and within it, a
// quality with no size skipped; with none, today's note. Everything after is
// as for any video, and the smaller file's: the capped download, the probe,
// the sheet, the kept copy and its lookups; but a note on it gives the
// video's own size, as Telegram gives it (batch C2 round 2, R2-2). The
// duration rule is judged before any download, as today; one quality at
// most is tried. A video within the limit is fetched as today, whatever
// qualities it carries.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// qualityClip is what a stand-in smaller quality's download brings: bytes
// of its own, so a kept copy tells it from the video's own file.
var qualityClip = []byte("\x00\x00\x00\x18ftypisom stand-in smaller quality bytes")

// quality is a quality of file id whose size Telegram gives as size (0:
// none given).
func quality(id string, size int64) models.VideoQuality {
	return models.VideoQuality{FileID: id, FileUniqueID: "u" + id, Width: 640, Height: 360, Codec: "h264", FileSize: size}
}

// videoOverTheLimit is a 5-second video Telegram gives as 60 MB, with qualities.
func videoOverTheLimit(qualities ...models.VideoQuality) models.Video {
	return models.Video{Duration: 5, FileSize: 60 << 20, Qualities: qualities}
}

// qualityBot is videoTurnBot with stand-in tools, its info log, and each of
// qualities served as qualityClip, getFile giving its size as Telegram's.
func qualityBot(t *testing.T, qualities ...models.VideoQuality) (*Bot, *anthropicStub, *videoFiles, *standInTools, *lockedBuffer) {
	t.Helper()
	b, stub, _, files := videoTurnBot(t)
	logged := captureInfoLocked(t)
	_ = captureErrors(t)
	tools := standInVideoTools(t)
	for _, q := range qualities {
		files.put(q.FileID, qualityClip)
		files.size[q.FileID] = max(q.FileSize, 1)
	}
	return b, stub, files, tools, logged
}

// requireFetchedAlone requires that of ids, only want (none: "") was asked
// for, once.
func requireFetchedAlone(t *testing.T, files *videoFiles, want string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		n := 0
		if id == want {
			n = 1
		}
		require.Equal(t, n, files.gotten(id), "file %s", id)
	}
}

// The pick (smallerQuality), on its own: only a video Telegram gives as
// over the limit has one; of its qualities, the largest whose size is given
// and within the limit, the limit itself included.
func TestVideoQuality_ThePick(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name string
		v    models.Video
		want string // "": none
	}{
		{"one within the limit", videoOverTheLimit(quality("q12", 12<<20)), "q12"},
		{"the largest within the limit", videoOverTheLimit(quality("q5", 5<<20), quality("q18", 18<<20), quality("q30", 30<<20), quality("q12", 12<<20)), "q18"},
		{"the limit itself", videoOverTheLimit(quality("q12", 12<<20), quality("qlim", maxVideoDownloadBytes)), "qlim"},
		{"a byte over the limit", videoOverTheLimit(quality("q12", 12<<20), quality("qover", maxVideoDownloadBytes+1)), "q12"},
		{"a quality with no size skipped", videoOverTheLimit(quality("qn", 0), quality("q8", 8<<20)), "q8"},
		{"only qualities with no size", videoOverTheLimit(quality("qn", 0), quality("qm", 0)), ""},
		{"none within the limit", videoOverTheLimit(quality("q25", 25<<20), quality("q40", 40<<20)), ""},
		{"no qualities", videoOverTheLimit(), ""},
		{"the video within the limit", models.Video{Duration: 5, FileSize: 15 << 20, Qualities: []models.VideoQuality{quality("q8", 8<<20)}}, ""},
		{"the video's size not given", models.Video{Duration: 5, Qualities: []models.VideoQuality{quality("q8", 8<<20)}}, ""},
		{"the video a byte over the limit", models.Video{Duration: 5, FileSize: maxVideoDownloadBytes + 1, Qualities: []models.VideoQuality{quality("q8", 8<<20)}}, "q8"},
		{"the video at the limit", models.Video{Duration: 5, FileSize: maxVideoDownloadBytes, Qualities: []models.VideoQuality{quality("q8", 8<<20)}}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := c.v
			v.FileID = "v1"
			q, ok := smallerQuality(&v)
			assert.Equal(t, c.want != "", ok)
			assert.Equal(t, c.want, q.FileID)
			w, _ := watchableMedia(&models.Message{Video: &v})
			if c.want == "" {
				assert.Equal(t, watchable{Kind: "video", FileID: "v1", FileSize: v.FileSize, Duration: 5}, w, "the video as it is")
				return
			}
			assert.Equal(t, watchable{Kind: "video", FileID: q.FileID, FileSize: q.FileSize, Duration: 5, Original: v.FileSize}, w,
				"the quality's file and size, the video's duration")
		})
	}
}

// The brief's first test, in a private chat and a Business chat: a 60 MB
// video with a 12 MB quality is fetched by the quality's file, never by its
// own, watched and kept: its kept copy is the quality's bytes, and a lookup
// reads them. Its log line gives both sizes alone.
func TestVideoQuality_AVideoOverTheLimitIsWatchedFromItsSmallerQuality(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range videoChats {
		t.Run(c.name, func(t *testing.T) {
			b, stub, files, _, logged := qualityBot(t, quality("q12", 12<<20))
			files.put("v60", standInClip)
			b.getOrCreateChatMemory(c.k)

			b.handleUpdate(context.Background(), nil, c.update(60, "what happens?", videoOverTheLimit(quality("q12", 12<<20))))
			waitAllIdle(t, b)

			requireFetchedAlone(t, files, "q12", "q12", "v60")
			row := rowOf(t, b, c.k, 60)
			assert.Nil(t, row.MediaNotes, "no note: it is watched")
			videos := liveVideos(t, b, c.k)
			require.Len(t, videos, 1, "and kept")
			v := videos[0]
			assert.Equal(t, []string{standInLabel(b, v.Ref)}, row.ImageLabels)
			assert.EqualValues(t, len(qualityClip), v.SizeBytes, "the kept copy is the quality's")
			kept, err := os.ReadFile(v.Path)
			require.NoError(t, err)
			assert.Equal(t, qualityClip, kept)
			require.Len(t, stub.requestBetas(), 1)
			assert.True(t, requestHas(t, stub, 0, "what happens?"))

			var mu sync.Mutex
			var looked []byte
			watchSheet := videoSheet
			videoSheet = func(ctx context.Context, path string, probe mediaProbe, spec sheetSpec) ([]byte, []float64, error) {
				data, _ := os.ReadFile(path)
				mu.Lock()
				looked = data
				mu.Unlock()
				return watchSheet(ctx, path, probe, spec)
			}
			t.Cleanup(func() { videoSheet = watchSheet })
			_, jpeg, isErr := b.viewFrames(inTurnReadingAll(t.Context(), t, b), c.k, viewFramesInput{Video: v.Ref, Start: 1, End: 1, Count: 1}, b.newLookupBudget())
			require.False(t, isErr, "a lookup of it is made")
			assert.NotEmpty(t, jpeg)
			mu.Lock()
			assert.Equal(t, qualityClip, looked, "its lookup reads the quality's bytes")
			mu.Unlock()

			assert.Contains(t, logged.String(), fmt.Sprintf("is watched from a smaller quality of it, of %d bytes: the video itself, of %d bytes, is over the download limit", 12<<20, 60<<20))
			assert.NotContains(t, logged.String(), "q12", "no file id is logged")
			requireJobsFree(t, b)
		})
	}
}

// Which file is fetched, by the qualities a 60 MB video carries: the largest
// within the limit; a quality with no size skipped; with only such, or none
// within the limit, today's note on the video, and nothing fetched.
func TestVideoQuality_WhichFileIsFetched(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const tooLarge = "[Video 0:05, 60 MB: not watched — over the 20 MB limit]"
	for _, c := range []struct {
		name      string
		qualities []models.VideoQuality
		fetched   string // "": none, and the note
	}{
		{"several: the largest within the limit", []models.VideoQuality{quality("q5", 5<<20), quality("q18", 18<<20), quality("q30", 30<<20), quality("q12", 12<<20)}, "q18"},
		{"a quality with no size skipped", []models.VideoQuality{quality("qn", 0), quality("q8", 8<<20)}, "q8"},
		{"only qualities with no size", []models.VideoQuality{quality("qn", 0)}, ""},
		{"none within the limit", []models.VideoQuality{quality("q25", 25<<20), quality("q40", 40<<20)}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, _, files, tools, _ := qualityBot(t, c.qualities...)
			files.put("v61", standInClip)

			b.handleUpdate(context.Background(), nil, privateVideo(61, "", videoOverTheLimit(c.qualities...)))
			waitAllIdle(t, b)

			ids := []string{"v61"}
			for _, q := range c.qualities {
				ids = append(ids, q.FileID)
			}
			requireFetchedAlone(t, files, c.fetched, ids...)
			row := rowOf(t, b, chatKey(ownerChat), 61)
			if c.fetched == "" {
				assert.Equal(t, []MediaNote{{TelegramMessageID: 61, Note: tooLarge}}, row.MediaNotes, "today's note")
				assert.Zero(t, tools.probes.Load())
				assert.Empty(t, liveVideos(t, b, chatKey(ownerChat)))
				return
			}
			assert.Nil(t, row.MediaNotes)
			require.Len(t, liveVideos(t, b, chatKey(ownerChat)), 1, "watched from the quality")
		})
	}
}

// A video within the limit, or whose size Telegram does not give, is
// fetched by its own file, whatever qualities it carries.
func TestVideoQuality_AVideoWithinTheLimitIsItsOwnFile(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, size := range map[string]int64{"within the limit": 15 << 20, "its size not given": 0} {
		t.Run(name, func(t *testing.T) {
			b, _, files, _, _ := qualityBot(t, quality("q8", 8<<20))
			files.put("v62", standInClip)

			b.handleUpdate(context.Background(), nil, privateVideo(62, "", models.Video{Duration: 5, FileSize: size, Qualities: []models.VideoQuality{quality("q8", 8<<20)}}))
			waitAllIdle(t, b)

			requireFetchedAlone(t, files, "v62", "v62", "q8")
			require.Len(t, liveVideos(t, b, chatKey(ownerChat)), 1)
		})
	}
}

// A video over max_duration_seconds by Telegram's duration is not asked
// for, as today, whatever its qualities: nothing is fetched, and its note
// says so, with the video's own size, as Telegram gave it (R2-2: at
// 76744bf, the size of the quality it would have been watched from).
func TestVideoQuality_AVideoTooLongIsNotAskedFor(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, files, tools, _ := qualityBot(t, quality("q12", 12<<20))
	b.video.MaxDurationSeconds = 3
	files.put("v63", standInClip)

	b.handleUpdate(context.Background(), nil, privateVideo(63, "", videoOverTheLimit(quality("q12", 12<<20))))
	waitAllIdle(t, b)

	requireFetchedAlone(t, files, "", "v63", "q12")
	assert.Equal(t, []MediaNote{{TelegramMessageID: 63, Note: "[Video 0:05, 60 MB: not watched — longer than the 0:03 limit]"}},
		rowOf(t, b, chatKey(ownerChat), 63).MediaNotes)
	assert.Zero(t, tools.probes.Load())
}

// A quality whose bytes pass the cap, though Telegram gives it as within
// it, fails as any download past the cap does ("over the 20 MB limit"), and
// no other quality is tried: one download per video. Its note gives the
// video's own size (R2-2: at 76744bf, the quality's).
func TestVideoQuality_AQualityPastTheCapFailsAsAnyDownload(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, files, tools, _ := qualityBot(t, quality("q12", 12<<20), quality("q8", 8<<20))
	files.put("q12", bytes.Repeat([]byte{'v'}, maxVideoDownloadBytes+1))
	files.put("v64", standInClip)

	b.handleUpdate(context.Background(), nil, privateVideo(64, "", videoOverTheLimit(quality("q12", 12<<20), quality("q8", 8<<20))))
	waitAllIdle(t, b)

	requireFetchedAlone(t, files, "q12", "v64", "q12", "q8")
	assert.Equal(t, []MediaNote{{TelegramMessageID: 64, Note: "[Video 0:05, 60 MB: not watched — over the 20 MB limit]"}},
		rowOf(t, b, chatKey(ownerChat), 64).MediaNotes)
	assert.Zero(t, tools.probes.Load(), "never probed")
	assert.Empty(t, liveVideos(t, b, chatKey(ownerChat)))
}

// Batch C2 round 2, R2-2 (the scoped review's finding 4): a note on a video
// a smaller quality stood in for gives the video's own size, as Telegram
// gave it, in each class of note: before the download (too long), at it
// (the quality's bytes pass the cap), after it (the probe refuses it), and
// when its sheet fails. A video with no quality keeps the size it has
// today in each: Telegram's before the download and at it, the bytes
// downloaded after it. (At 76744bf, a quality's notes gave its size.)
func TestVideoQuality_ANoteGivesTheVideosOwnSize(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	downloaded := videoSizeMB(int64(len(standInClip))) // the stand-in clip's bytes, as a note gives them
	for _, c := range []struct {
		class   string
		set     func(b *Bot, files *videoFiles, tools *standInTools, file string)
		reason  string
		without string // the size a video of 15 MB with no quality is noted with
	}{
		{"before the download: too long", func(b *Bot, _ *videoFiles, _ *standInTools, _ string) {
			b.video.MaxDurationSeconds = 3
		}, "longer than the 0:03 limit", "15"},
		{"at the download: its bytes pass the cap", func(_ *Bot, files *videoFiles, _ *standInTools, file string) {
			files.put(file, bytes.Repeat([]byte{'v'}, maxVideoDownloadBytes+1))
		}, "over the 20 MB limit", "15"},
		{"after the download: the probe refuses it", func(_ *Bot, _ *videoFiles, tools *standInTools, _ string) {
			tools.probeErr = fmt.Errorf("%w: codec %q", errUnsupportedMedia, "x")
		}, "could not be decoded", downloaded},
		{"its sheet fails", func(_ *Bot, _ *videoFiles, tools *standInTools, _ string) {
			tools.sheetErr = fmt.Errorf("render: exit status 1")
		}, "could not be processed", downloaded},
	} {
		for _, withQuality := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, a quality %v", c.class, withQuality), func(t *testing.T) {
				b, _, files, tools, logged := qualityBot(t, quality("q12", 12<<20))
				files.put("q12", standInClip)
				files.put("v66", standInClip)
				v, file, want := videoOverTheLimit(quality("q12", 12<<20)), "q12", "[Video 0:05, 60 MB: not watched — "+c.reason+"]"
				if !withQuality {
					v, file, want = models.Video{Duration: 5, FileSize: 15 << 20}, "v66", "[Video 0:05, "+c.without+" MB: not watched — "+c.reason+"]"
				}
				c.set(b, files, tools, file)

				b.handleUpdate(context.Background(), nil, privateVideo(66, "", v))
				waitAllIdle(t, b)

				assert.Equal(t, []MediaNote{{TelegramMessageID: 66, Note: want}}, rowOf(t, b, chatKey(ownerChat), 66).MediaNotes)
				assert.Empty(t, liveVideos(t, b, chatKey(ownerChat)), "nothing kept")
				if withQuality && c.class != "before the download: too long" {
					assert.Equal(t, 1, files.gotten("q12"), "watched from the quality")
					assert.Zero(t, files.gotten("v66"))
					assert.Contains(t, logged.String(), fmt.Sprintf("of %d bytes: the video itself, of %d bytes, is over the download limit", 12<<20, 60<<20),
						"the log line gives both sizes, as before")
				}
				requireJobsFree(t, b)
			})
		}
	}
}

// The same as an album's item: a 60 MB video beside a photo is watched from
// its 12 MB quality, its sheet labelled as any; with no quality within the
// limit, its picture is labelled with today's note, and nothing of it is
// fetched.
func TestVideoQuality_AnAlbumsVideoOverTheLimit(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name    string
		quality models.VideoQuality
		watched bool
	}{
		{"with a quality within the limit", quality("q12", 12<<20), true},
		{"with none within it", quality("q25", 25<<20), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, stub, _, files, _ := albumBot(t, 30)
			files.put(c.quality.FileID, qualityClip)
			files.size[c.quality.FileID] = c.quality.FileSize
			files.put("v31", standInClip)

			sendAlbum(t, b, stub, albumOf(false, 30, photoMedia(30, "and this one?")),
				albumOf(false, 31, videoMedia(31, "", videoOverTheLimit(c.quality))))

			row := albumRowOf(t, b, chatKey(ownerChat), 31)
			assert.Equal(t, []int{30, 31}, row.TelegramMessageIDs)
			require.Len(t, row.ImageFileIDs, 2)
			assert.Zero(t, files.gotten("v31"), "its own file is never asked for")
			videos := liveVideos(t, b, chatKey(ownerChat))
			if !c.watched {
				assert.Zero(t, files.gotten(c.quality.FileID))
				assert.Equal(t, []string{"", "[Video 0:05, 60 MB: not watched — over the 20 MB limit]"}, row.ImageLabels, "today's label")
				assert.Empty(t, videos)
				return
			}
			assert.Equal(t, 1, files.gotten("q12"))
			assert.Equal(t, []string{"", standInLabel(b, "v1")}, row.ImageLabels)
			require.Len(t, videos, 1)
			assert.EqualValues(t, len(qualityClip), videos[0].SizeBytes, "the kept copy is the quality's")
			requireJobsFree(t, b)
		})
	}
}
