package main

// Video Task 5: watching a single video, GIF, round video or video file.
// With the bot's video feature on, a user's video sent on its own reaches
// the model as a timestamped sheet with a label, or, when the bot cannot
// watch it, a factual note on its message, from which the model answers in
// its own words; with it off, nothing changes. Tests that run the real
// ffmpeg skip without it (requireFFmpeg); the others stand in for the probe
// and the render (videoProbe, videoSheet), so the steps of a job can be
// held and raced.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWatchableMedia: what the bot can watch, with its kind, file, size and
// duration; an animation's message carries its file as a document too, and
// is an animation.
func TestWatchableMedia(t *testing.T) {
	for name, c := range map[string]struct {
		msg  models.Message
		want watchable
		ok   bool
	}{
		"a video": {models.Message{Video: &models.Video{FileID: "v", FileSize: 10, Duration: 5}},
			watchable{Kind: "video", FileID: "v", FileSize: 10, Duration: 5}, true},
		"an animation, its document too": {models.Message{Animation: &models.Animation{FileID: "a", FileSize: 7, Duration: 2},
			Document: &models.Document{FileID: "a", MimeType: "video/mp4"}}, watchable{Kind: "animation", FileID: "a", FileSize: 7, Duration: 2}, true},
		"a round video": {models.Message{VideoNote: &models.VideoNote{FileID: "n", FileSize: 9, Duration: 3}},
			watchable{Kind: "video_note", FileID: "n", FileSize: 9, Duration: 3}, true},
		"a video file":            {models.Message{Document: &models.Document{FileID: "d", MimeType: "video/mp4", FileSize: 4}}, watchable{Kind: "document", FileID: "d", FileSize: 4}, true},
		"a GIF file":              {models.Message{Document: &models.Document{FileID: "g", MimeType: "image/gif"}}, watchable{Kind: "document", FileID: "g", GIF: true}, true},
		"a video file, its case":  {models.Message{Document: &models.Document{FileID: "d", MimeType: " Video/WebM; codecs=vp9"}}, watchable{Kind: "document", FileID: "d"}, true},
		"a PDF":                   {models.Message{Document: &models.Document{FileID: "p", MimeType: "application/pdf"}}, watchable{}, false},
		"a document of no type":   {models.Message{Document: &models.Document{FileID: "p"}}, watchable{}, false},
		"a photo":                 {models.Message{Photo: []models.PhotoSize{{FileID: "p"}}}, watchable{}, false},
		"a voice note":            {models.Message{Voice: &models.Voice{FileID: "o"}}, watchable{}, false},
		"a sticker":               {models.Message{Sticker: &models.Sticker{FileID: "s"}}, watchable{}, false},
		"an animated sticker":     {models.Message{Sticker: &models.Sticker{FileID: "s", IsAnimated: true}}, watchable{}, false},
		"a video sticker":         {models.Message{Sticker: &models.Sticker{FileID: "s", IsVideo: true, FileSize: 3}}, watchable{Kind: "sticker", FileID: "s", FileSize: 3}, true},
		"text":                    {models.Message{Text: "hi"}, watchable{}, false},
		"a document of image/png": {models.Message{Document: &models.Document{FileID: "p", MimeType: "image/png"}}, watchable{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := watchableMedia(&c.msg)
			assert.Equal(t, c.ok, ok)
			if c.ok {
				assert.Equal(t, c.want, got)
			}
		})
	}
}

// V1: the bot watches as a single video only a watchable video, GIF, round
// video or video file outside any album, and only with its video feature on;
// never a video sticker (Task 6), nor a video in an album (Task 6).
func TestWatchesVideo_ASingleVideoWithVideoOn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	video := &models.Message{Video: &models.Video{FileID: "v"}}
	_, ok := b.watchesVideo(video)
	assert.False(t, ok, "video off")
	cfg := VideoConfig{}.withDefaults()
	b.video = &cfg
	_, ok = b.watchesVideo(video)
	assert.True(t, ok, "video on")
	_, ok = b.watchesVideo(&models.Message{Video: &models.Video{FileID: "v"}, MediaGroupID: "g"})
	assert.False(t, ok, "in an album")
	_, ok = b.watchesVideo(&models.Message{Sticker: &models.Sticker{FileID: "s", IsVideo: true}})
	assert.False(t, ok, "a video sticker")
}

// The labels and notes are the plan's formats, from Go-formatted numbers
// and the kind's name alone. A label names lookups only for a bot that
// offers them (E3): one whose video feature is on, as its requests carry
// the lookup tool (R7-9); its ref is there either way.
func TestVideoLabelsAndNotes_AreThePlansFormats(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	until := time.Date(2026, 11, 26, 9, 7, 0, 0, time.FixedZone("CET", 3600))
	v := Video{Kind: "video", Ref: "v1", Duration: 5, Width: 720, Height: 1280, ExpiresAt: until}
	assert.Equal(t, "Video v1 (0:05, 720×1280, 12 frames every 0.4 s; lookups until 2026-11-26 08:07 UTC)", videoLabel(v, 12, true))
	assert.Equal(t, "Video v1 (0:05, 720×1280, 12 frames every 0.4 s)", videoLabel(v, 12, false))
	v.Kind, v.Ref, v.Duration = "animation", "v12", 3725.4
	assert.Equal(t, "GIF v12 (1:02:05, 720×1280, 4 frames every 931.4 s; lookups until 2026-11-26 08:07 UTC)", videoLabel(v, 4, true))
	assert.Equal(t, "GIF v12 (1:02:05, 720×1280, 4 frames every 931.4 s)", videoLabel(v, 4, false))
	v.Kind, v.Duration = "video_note", 0
	assert.Equal(t, "Round video v12 (0:00, 720×1280, 12 frames every 0.0 s; lookups until 2026-11-26 08:07 UTC)", videoLabel(v, 12, true))
	assert.Equal(t, "Round video v12 (0:00, 720×1280, 12 frames every 0.0 s)", videoLabel(v, 12, false))
	b, _ := setupBotForTest(t, 123)
	assert.False(t, b.offersVideoLookups(), "video off: no lookups offered")
	cfg := VideoConfig{}.withDefaults()
	b.video = &cfg
	assert.True(t, b.offersVideoLookups(), "video on: the lookup tool is on its requests")

	assert.Equal(t, "[Video 2:13, 25 MB: not watched — over the 20 MB limit]", videoNote("video", 133, 25<<20, videoTooLarge))
	assert.Equal(t, "[Round video 0:05, 0.1 MB: not watched — could not be decoded]", videoNote("video_note", 5, 4, videoUndecodable))
	assert.Equal(t, "[Video file 20.1 MB: not watched — over the 20 MB limit]", videoNote("document", 0, 20<<20+1, videoTooLarge),
		"unknown parts are left out; a size over the limit never reads as at it")
	assert.Equal(t, "[GIF: not watched — could not be processed]", videoNote("animation", 0, 0, videoFailed))
	assert.Equal(t, "[Video 1:00:00: not watched — longer than the 10:00 limit]", videoNote("video", 3600, 0, videoTooLong(600)))
	assert.Equal(t, "longer than the 0:03 limit", videoTooLong(3))
}

// videoFiles stands in for Telegram's file downloads of a test: getFile
// names each file with its size, and the download serves its bytes. hold,
// for a file, holds its getFile until it is closed (or its context ends),
// telling entered first.
type videoFiles struct {
	mu      sync.Mutex
	data    map[string][]byte
	size    map[string]int64 // what getFile says, when not the data's length
	gets    map[string]int
	hold    map[string]chan struct{}
	entered chan string
	fail    map[string]error
}

// serveVideoFiles makes tg's downloads videoFiles'.
func serveVideoFiles(t *testing.T, tg *MockTelegramClient) *videoFiles {
	t.Helper()
	f := &videoFiles{data: map[string][]byte{}, size: map[string]int64{}, gets: map[string]int{}, hold: map[string]chan struct{}{},
		entered: make(chan string, 16), fail: map[string]error{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		data := f.data[strings.TrimPrefix(r.URL.Path, "/")]
		f.mu.Unlock()
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	tg.GetFileFunc = func(ctx context.Context, p *bot.GetFileParams) (*models.File, error) {
		f.mu.Lock()
		f.gets[p.FileID]++
		gate, size, err := f.hold[p.FileID], f.size[p.FileID], f.fail[p.FileID]
		if size == 0 {
			size = int64(len(f.data[p.FileID]))
		}
		f.mu.Unlock()
		if gate != nil {
			f.entered <- p.FileID
			select {
			case <-gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if err != nil {
			return nil, err
		}
		return &models.File{FileID: p.FileID, FilePath: p.FileID, FileSize: size}, nil
	}
	tg.FileDownloadLinkFunc = func(file *models.File) string { return srv.URL + "/" + file.FilePath }
	return f
}

// put serves data as file id.
func (f *videoFiles) put(id string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.data[id] = data
}

// holdFile holds file id's getFile until the returned release.
func (f *videoFiles) holdFile(t *testing.T, id string) (release func()) {
	t.Helper()
	gate := make(chan struct{})
	f.mu.Lock()
	f.hold[id] = gate
	f.mu.Unlock()
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	return release
}

// gotten is how often file id was asked for (getFile).
func (f *videoFiles) gotten(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gets[id]
}

// videoTurnBot is a bot with video on whose model is stub (numbering its
// uploads, file_stub_1, ...), whose Telegram sends and chat actions are
// recorded, and whose downloads come from files. Its video jobs make their
// temp directories in a directory of the test's own (videoTempRoot).
func videoTurnBot(t *testing.T) (*Bot, *anthropicStub, telegramRecord, *videoFiles) {
	t.Helper()
	stub := newAnthropicStub(t, candleFarmStream())
	stub.numberFiles = true
	b, tg := historyTestBot(t, stub)
	cfg := VideoConfig{}.withDefaults()
	b.video = &cfg
	liftFilesPace(b)
	useVideoTempRoot(t)
	return b, stub, tg, serveVideoFiles(t, b.tgBot.(*MockTelegramClient))
}

// useVideoTempRoot points the video jobs' temp directories at a directory
// of the test's own, and returns it.
func useVideoTempRoot(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	prev := videoTempRoot
	videoTempRoot = dir
	t.Cleanup(func() { videoTempRoot = prev })
	return dir
}

// privateVideo is a video id the owner sends in their private chat with the
// bot, with caption, of the file "v<id>".
func privateVideo(id int, caption string, v models.Video) *models.Update {
	v.FileID = fmt.Sprintf("v%d", id)
	return &models.Update{Message: &models.Message{ID: id, Chat: models.Chat{ID: ownerChat, Type: models.ChatTypePrivate},
		From: owner, Caption: caption, Video: &v}}
}

// shopVideo is a video id the customer sends in the Business chat, with
// caption, of the file "v<id>".
func shopVideo(id int, caption string, v models.Video) *models.Update {
	v.FileID = fmt.Sprintf("v%d", id)
	return &models.Update{BusinessMessage: &models.Message{ID: id, Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate},
		From: customer, BusinessConnectionID: "bc1", Caption: caption, Video: &v}}
}

// videoChats are the two chats a single video is watched in: the owner's
// private chat with the bot and the customer's Business chat.
var videoChats = []struct {
	name   string
	k      convKey
	update func(id int, caption string, v models.Video) *models.Update
}{
	{"a private chat", chatKey(ownerChat), privateVideo},
	{"a Business chat", shopChat, shopVideo},
}

// videoClip is a self-made seconds-long MP4 (H.264, 320×240, 10 fps), the
// bytes a Telegram download of it would bring.
func videoClip(t *testing.T, seconds int) []byte {
	t.Helper()
	path := ffmpegFixture(t, "-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=320x240:rate=10:duration=%d", seconds),
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-f", "mp4")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

// lastBlocks is the content of the last message of request i of stub, each
// block as "text:<text>" or "image:<file id>".
func lastBlocks(t *testing.T, stub *anthropicStub, i int) []string {
	t.Helper()
	var req struct {
		Messages []struct {
			Content []struct {
				Type   string `json:"type"`
				Text   string `json:"text"`
				Source struct {
					FileID string `json:"file_id"`
				} `json:"source"`
			} `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(stub.body(t, i), &req))
	require.NotEmpty(t, req.Messages)
	var blocks []string
	for _, c := range req.Messages[len(req.Messages)-1].Content {
		switch {
		case c.Type == "image":
			blocks = append(blocks, "image:"+c.Source.FileID)
		case strings.HasPrefix(c.Text, profileHeader):
			// the bot's profile block (withProfile), not the message's
		default:
			blocks = append(blocks, c.Type+":"+c.Text)
		}
	}
	return blocks
}

// rowOf is conversation k's row of Telegram message id, deleted or not;
// the zero row when there is none.
func rowOf(t *testing.T, b *Bot, k convKey, id int) Message {
	t.Helper()
	var rows []Message
	scope, args := b.convScope(k)
	require.NoError(t, b.db.Unscoped().Where(scope, args...).Where("telegram_message_id = ?", id).Limit(1).Find(&rows).Error)
	if len(rows) == 0 {
		return Message{}
	}
	return rows[0]
}

// liveVideos is conversation k's live video records.
func liveVideos(t *testing.T, b *Bot, k convKey) []Video {
	t.Helper()
	var videos []Video
	scope, args := b.videoScope(k)
	require.NoError(t, b.db.Where(scope, args...).Find(&videos).Error)
	return videos
}

// storedFiles is every file beneath dir.
func storedFiles(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, p)
		}
		return err
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	return files
}

// videoJobDirs is every video job's directory (video-job-*) beneath
// videoTempRoot. An entry that goes while it is walked is left out, so a
// test may poll it while a job removes its directory.
func videoJobDirs() []string {
	var dirs []string
	_ = filepath.WalkDir(videoTempRoot, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && strings.HasPrefix(d.Name(), "video-job-") {
			dirs = append(dirs, p)
		}
		return nil
	})
	return dirs
}

// videoTempFiles is every file beneath videoTempRoot, as storedFiles, an
// entry that goes while it is walked left out.
func videoTempFiles() []string {
	var files []string
	_ = filepath.WalkDir(videoTempRoot, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, p)
		}
		return nil
	})
	return files
}

// notedRows is how many rows of b's, deleted or not, hold any media note.
func notedRows(t *testing.T, b *Bot) int64 {
	t.Helper()
	var n int64
	require.NoError(t, b.db.Unscoped().Model(&Message{}).Where("media_notes IS NOT NULL").Count(&n).Error)
	return n
}

// heldVideoPlaces is how many places in the video line are held: the
// people's own and the sender chats' shared ones (videoPlaces).
func heldVideoPlaces() int {
	videoPlaces.mu.Lock()
	defer videoPlaces.mu.Unlock()
	return len(videoPlaces.people) + videoPlaces.shared
}

// heldSenderChatPlaces is how many of the sender chats' shared places in
// the video line are held (videoPlaces).
func heldSenderChatPlaces() int {
	videoPlaces.mu.Lock()
	defer videoPlaces.mu.Unlock()
	return videoPlaces.shared
}

// placeHeldBy reports whether person id holds a place of their own in the
// video line (videoPlaces).
func placeHeldBy(id int64) bool {
	return placeTakeOf(id) != 0
}

// placeTakeOf is the number of the take that holds person id's own place
// in the video line; 0 when none holds it.
func placeTakeOf(id int64) uint64 {
	videoPlaces.mu.Lock()
	defer videoPlaces.mu.Unlock()
	return videoPlaces.people[id]
}

// freePersonsPlaceAs is the video line's own free of person id's place, as
// the take numbered take would free it: what a take's free calls, once,
// called here with no guard before it.
func freePersonsPlaceAs(id int64, take uint64) { videoPlaces.freePerson(id, take) }

// strayFreeOfASharedPlace is the video line's own free of one of the sender
// chats' shared places, with no take behind it.
func strayFreeOfASharedPlace() { videoPlaces.freeShared() }

// sharedPlaceWaiters is how many sender chats' posts wait for a shared
// place in the video line (videoPlaces.waiting).
func sharedPlaceWaiters() int {
	videoPlaces.mu.Lock()
	defer videoPlaces.mu.Unlock()
	return len(videoPlaces.waiting)
}

// heldStickerPlaces is how many places in the video sticker line are held:
// the people's own and the sender chats' shared ones (stickerPlaces).
func heldStickerPlaces() int {
	stickerPlaces.mu.Lock()
	defer stickerPlaces.mu.Unlock()
	return len(stickerPlaces.people) + stickerPlaces.shared
}

// heldStickerSharedPlaces is how many of the sender chats' shared places in
// the video sticker line are held (stickerPlaces).
func heldStickerSharedPlaces() int {
	stickerPlaces.mu.Lock()
	defer stickerPlaces.mu.Unlock()
	return stickerPlaces.shared
}

// stickerPlaceWaiters is how many sender chats' stickers wait for a shared
// place in the video sticker line (stickerPlaces.waiting).
func stickerPlaceWaiters() int {
	stickerPlaces.mu.Lock()
	defer stickerPlaces.mu.Unlock()
	return len(stickerPlaces.waiting)
}

// takeSharedPlace takes one of the sender chats' shared places in the video
// line as a sender chat's post's job does (videoLine.take): at once when one
// is free, else waiting for it on ctx until deadline fires (nil: never). No
// job waits behind it: it gives way to none.
func takeSharedPlace(ctx context.Context, deadline <-chan time.Time) (free func(), err error) {
	return takeSharedPlaceAhead(ctx, deadline, nil)
}

// takeSharedPlaceAhead is takeSharedPlace for a post that is told by behind
// that a job waits behind its own for its conversation's video job (batch
// C1 round 2, R2-1): once behind is closed, or carries a value, it stops
// waiting and gives way. nil: no one tells it.
func takeSharedPlaceAhead(ctx context.Context, deadline <-chan time.Time, behind <-chan struct{}) (free func(), err error) {
	return takeSharedPlaceAsking(ctx, deadline, func() <-chan struct{} { return behind })
}

// takeSharedPlaceAsking is takeSharedPlaceAhead for a post whose asking who
// waits behind it is ask, called as the line calls it: once it found every
// shared place taken, and not before.
func takeSharedPlaceAsking(ctx context.Context, deadline <-chan time.Time, ask func() <-chan struct{}) (free func(), err error) {
	return videoPlaces.take(ctx, videoPerson{id: -1, senderChat: true}, deadline, ask)
}

// toldOfWaiters reports whether the job that holds conversation k's video
// job in b asked to be told of a job that comes to wait behind it, and none
// has come since (videoJobQueue.behind): a post asks once it would wait for
// the shared place.
func toldOfWaiters(b *Bot, k convKey) bool {
	b.videoJobsMu.Lock()
	defer b.videoJobsMu.Unlock()
	q := b.videoJobs[k]
	return q != nil && q.behind != nil
}

// lockVideoLine takes the video line's lock for the test, and
// unlockVideoLine lets it go: while the test holds it no place is taken,
// freed or handed on, and no waiter leaves the queue.
func lockVideoLine() { videoPlaces.mu.Lock() }

func unlockVideoLine() { videoPlaces.mu.Unlock() }

// handOnSharedPlaceLocked is a holder's free of a shared place in the video
// line, its part under the line's lock (videoLine.handOnShared), which the
// test holds (lockVideoLine). It reports whether a place was held.
func handOnSharedPlaceLocked() bool { return videoPlaces.handOnShared() }

// freshVideoPlaces gives the test a video line of its own, with no place
// held, and puts the process's back at the test's end: a test that frees a
// place wrongly on purpose leaves nothing to the tests after it.
func freshVideoPlaces(t *testing.T) {
	t.Helper()
	prev := videoPlaces
	videoPlaces = newVideoLine("video")
	t.Cleanup(func() { videoPlaces = prev })
}

// requireJobsFree checks that no video job, nor video sticker's, holds a
// slot, its person's place in its line (the video line, the video sticker
// line), a sender chats' shared place, or its conversation, nor waits for a
// shared place, nor counts as at work for a shutdown's wait
// (videoJobsAtWork), which a job's workDone leaves just after it frees its
// slot; that no frame lookup holds a slot of the lookups' pool
// (lookupSlots, R7-4); and that no upload holds one of b's sheet upload
// tokens (sheetUploadPool, HC2-23; the bot's own since batch D2), nor one
// of any other bot's that setupBotForTest made in the process, an earlier
// test's included (testSheetPools, I-13.5).
func requireJobsFree(t testing.TB, b *Bot) {
	t.Helper()
	assert.Zero(t, len(videoJobSlots), "no job slot is held")
	assert.Zero(t, len(stickerJobSlots), "no sticker job slot is held")
	assert.Zero(t, len(lookupSlots), "no lookup slot is held")
	assert.Zero(t, len(b.sheetUploadPool()), "no sheet upload token of the bot's is held")
	assert.Empty(t, heldSheetUploads(), "no sheet upload token of any bot of the process is held")
	assert.Zero(t, heldVideoPlaces(), "no place in the video line is held")
	assert.Zero(t, heldSenderChatPlaces(), "no sender chats' shared place is held")
	assert.Zero(t, sharedPlaceWaiters(), "no sender chat's post waits for a shared place")
	assert.Zero(t, heldStickerPlaces(), "no place in the video sticker line is held")
	assert.Zero(t, stickerPlaceWaiters(), "no sender chat's sticker waits for a shared place")
	assert.Eventually(t, func() bool { return b.videoJobsAtWork.open() == 0 }, 10*time.Second, time.Millisecond,
		"no job counts as at work")
	b.videoJobsMu.Lock()
	defer b.videoJobsMu.Unlock()
	assert.Empty(t, b.videoJobs, "no conversation's job runs")
}

// testSheetPools is the sheet upload pool of every bot setupBotForTest made
// in the process, with the name of the test that made it (I-13.5, D2's
// F10). A bot's pool is its own, made on its first use (sheetUploadPool),
// and the process keeps no list of its bots, nor a count of their tokens,
// so the tests keep this one, for the process's life: a token that a bot
// setupBotForTest made for an earlier test left held is seen by a later
// test's requireJobsFree, as the process's one pool's was before D2. A bot
// made otherwise is not in it (R2-6): one made by NewBot, or as a Bot
// literal, or from another's config (twoBotsOfAProcess's two).
var testSheetPools struct {
	sync.Mutex
	pools []testSheetPool
}

// testSheetPool is a bot's sheet upload pool, and the test that made the
// bot.
type testSheetPool struct {
	test string
	pool chan struct{}
}

// trackSheetPool adds b's sheet upload pool, made now if it was not yet, to
// testSheetPools, under t's name.
func trackSheetPool(t testing.TB, b *Bot) {
	testSheetPools.Lock()
	defer testSheetPools.Unlock()
	testSheetPools.pools = append(testSheetPools.pools, testSheetPool{test: t.Name(), pool: b.sheetUploadPool()})
}

// heldSheetUploads names each pool of testSheetPools that holds a token:
// by the test that made its bot, with how many it holds.
func heldSheetUploads() []string {
	testSheetPools.Lock()
	defer testSheetPools.Unlock()
	var held []string
	for _, p := range testSheetPools.pools {
		if n := len(p.pool); n > 0 {
			held = append(held, fmt.Sprintf("a bot of %s: %d", p.test, n))
		}
	}
	return held
}

// V2, V3, V4, V5 (the plan's test): a 5 s clip, with a caption, in a
// private chat and in a Business chat. Its row stands for its own message
// ([own], aligned with its one sheet), holds the sheet's upload and its
// label and the caption as its text; the video is saved and linked to the
// row; the request asks the model about [label, image, caption], in that
// order; memory's copy carries the label (M8); the job's temp directory is
// gone, and so are its slot and its hold on the conversation.
func TestHandleMediaMessage_VideoStoresSheetAndLabel(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	requireFFmpeg(t)
	clip := videoClip(t, 5)
	for _, c := range videoChats {
		t.Run(c.name, func(t *testing.T) {
			b, stub, tg, files := videoTurnBot(t)
			files.put("v40", clip)
			b.getOrCreateChatMemory(c.k)

			b.handleUpdate(context.Background(), nil, c.update(40, "what happens in it?", models.Video{Width: 320, Height: 240, Duration: 5}))
			waitAllIdle(t, b)

			row := rowOf(t, b, c.k, 40)
			videos := liveVideos(t, b, c.k)
			require.Len(t, videos, 1)
			v := videos[0]
			label := withLookups("Video v1 (0:05, 320×240, 12 frames every 0.4 s)", v.ExpiresAt) // its lookups' end (R7-9)
			assert.Equal(t, []string{"file_stub_1"}, row.ImageFileIDs)
			assert.Equal(t, []int{40}, row.TelegramMessageIDs, "the row stands for its own message, aligned with its sheet")
			assert.Equal(t, []string{label}, row.ImageLabels)
			assert.Nil(t, row.MediaNotes, "a sheet with a label, or a note: never both")
			assert.Equal(t, "what happens in it?", row.Text)
			assert.False(t, row.Aside, "it joined")
			assert.Equal(t, b.uploadsExpireAt(time.Now()) == nil, row.UploadsExpireAt == nil, "its upload's expiry, as a photo's")
			assert.Equal(t, row.ID, v.MessageID, "the video is linked to its row")
			assert.Equal(t, 40, v.TelegramMessageID)
			assert.Equal(t, "video", v.Kind)
			assert.True(t, v.ExpiresAt.Sub(b.clock.Now()) > 23*time.Hour, "it expires retention_hours on")
			found, err := b.findVideo(c.k, "v1")
			require.NoError(t, err, "a lookup finds it")
			assert.Equal(t, v.ID, found.ID)

			require.Len(t, stub.requestBetas(), 1)
			assert.Equal(t, []string{"text:" + label, "image:file_stub_1", "text:what happens in it?"}, lastBlocks(t, stub, 0))
			held, ok := heldIn(b, c.k, row.ID)
			require.True(t, ok)
			assert.Equal(t, []string{label}, held.ImageLabels, "memory's copy carries the label (M8)")
			assert.NotEmpty(t, tg.sent(), "the model's answer went out")
			assert.Empty(t, storedFiles(t, videoTempRoot), "the job's temp directory is gone")
			requireJobsFree(t, b)
		})
	}
}

// E3, R7-9 (C14): a bot whose video feature is on offers lookups (the
// lookup tool is on its requests), so a watched video's label says until
// when, its video's own expiry, in UTC: on its row, in memory's copy and in
// the request, "<Kind> v<N> (<dur>, <W>×<H>, <n> frames every <step> s;
// lookups until <YYYY-MM-DD HH:MM> UTC)", its ref the one the tool takes.
// A video sticker's label says it has none (TestHandleUpdate_AStickerTurnOffersLookups).
func TestHandleMediaMessage_ALabelNamesItsLookups(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	standInVideoTools(t)
	files.put("v39", standInClip)
	b.getOrCreateChatMemory(chatKey(ownerChat))

	b.handleUpdate(context.Background(), nil, privateVideo(39, "what is it?", models.Video{Duration: 5}))
	waitAllIdle(t, b)

	videos := liveVideos(t, b, chatKey(ownerChat))
	require.Len(t, videos, 1)
	until := videos[0].ExpiresAt.UTC().Format("2006-01-02 15:04")
	label := "Video v1 (0:05, 320×240, 12 frames every 0.4 s; lookups until " + until + " UTC)"
	assert.Equal(t, label, withLookups("Video v1 (0:05, 320×240, 12 frames every 0.4 s)", videos[0].ExpiresAt))
	row := rowOf(t, b, chatKey(ownerChat), 39)
	assert.Equal(t, []string{label}, row.ImageLabels)
	held, ok := heldIn(b, chatKey(ownerChat), row.ID)
	require.True(t, ok)
	assert.Equal(t, []string{label}, held.ImageLabels)
	require.Len(t, stub.requestBetas(), 1)
	assert.Equal(t, []string{"text:" + label, "image:file_stub_1", "text:what is it?"}, lastBlocks(t, stub, 0))
	assert.Contains(t, string(stub.body(t, 0)), `"name":"view_frames"`, "the request offers the lookups the label names")
}

// withLookups is label, a watched video's as a bot that offers no lookups
// writes it, with the part a bot that does adds (videoLabel, R7-9):
// "; lookups until <until, YYYY-MM-DD HH:MM> UTC" before its closing
// parenthesis.
func withLookups(label string, until time.Time) string {
	return strings.TrimSuffix(label, ")") + "; lookups until " + until.UTC().Format("2006-01-02 15:04") + " UTC)"
}

// savedNowExpiry is the expiry of a video b saves now (saveVideo):
// retention_hours on from the later of its clock and Telegram's (G1).
func savedNowExpiry(b *Bot) time.Time {
	now, _ := b.laterNow()
	return now.Add(time.Duration(b.video.RetentionHours) * time.Hour)
}

// V3 step 1 (the plan's test): a video Telegram says is over 20 MB is never
// asked for (no getFile); its row gets a note on its own message, which the
// model answers; the bot itself sends nothing but the model's answer.
func TestHandleMediaMessage_OverLimitNotDownloaded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range videoChats {
		t.Run(c.name, func(t *testing.T) {
			b, stub, tg, files := videoTurnBot(t)
			b.getOrCreateChatMemory(c.k)

			b.handleUpdate(context.Background(), nil, c.update(41, "can you see it?", models.Video{Duration: 133, FileSize: 25 << 20}))
			waitAllIdle(t, b)

			note := "[Video 2:13, 25 MB: not watched — over the 20 MB limit]"
			assert.Zero(t, files.gotten("v41"), "never asked for")
			row := rowOf(t, b, c.k, 41)
			assert.Equal(t, []MediaNote{{TelegramMessageID: 41, Note: note}}, row.MediaNotes)
			assert.Nil(t, row.ImageFileIDs)
			assert.Nil(t, row.TelegramMessageIDs, "a note alone: no list, its own message")
			assert.True(t, noteCounts(row, 41), "the note counts on its row (J1 for notes)")
			assert.Empty(t, liveVideos(t, b, c.k))
			require.Len(t, stub.requestBetas(), 1, "the model is asked")
			assert.Equal(t, []string{"text:" + note, "text:can you see it?"}, lastBlocks(t, stub, 0), "the note, then the caption")
			assert.Equal(t, []string{"Open the Farm tab."}, sentTexts(tg.sent), "the model's answer alone")
			held, ok := heldIn(b, c.k, row.ID)
			require.True(t, ok)
			assert.Equal(t, row.MediaNotes, held.MediaNotes, "memory's copy carries the note (M8)")
		})
	}
}

// V3 steps 1 and 5 (the plan's test): a video longer than
// max_duration_seconds by Telegram's duration is not asked for; one whose
// Telegram duration hides its length is downloaded and probed, and the
// probed duration refuses it, its saved copy never made.
func TestHandleMediaMessage_TooLong(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("by Telegram's duration", func(t *testing.T) {
		b, stub, _, files := videoTurnBot(t)
		b.video.MaxDurationSeconds = 3
		b.handleUpdate(context.Background(), nil, privateVideo(42, "", models.Video{Duration: 5, FileSize: 1000}))
		waitAllIdle(t, b)

		assert.Zero(t, files.gotten("v42"))
		assert.Equal(t, []MediaNote{{TelegramMessageID: 42, Note: "[Video 0:05, 0.1 MB: not watched — longer than the 0:03 limit]"}},
			rowOf(t, b, chatKey(ownerChat), 42).MediaNotes)
		assert.Len(t, stub.requestBetas(), 1)
	})
	t.Run("by the probe's", func(t *testing.T) {
		requireFFmpeg(t)
		clip := videoClip(t, 5)
		b, stub, _, files := videoTurnBot(t)
		b.video.MaxDurationSeconds = 3
		files.put("v43", clip)
		b.handleUpdate(context.Background(), nil, privateVideo(43, "how long?", models.Video{}))
		waitAllIdle(t, b)

		assert.Equal(t, 1, files.gotten("v43"))
		note := fmt.Sprintf("[Video 0:05, %s MB: not watched — longer than the 0:03 limit]", videoSizeMB(int64(len(clip))))
		assert.Equal(t, []MediaNote{{TelegramMessageID: 43, Note: note}}, rowOf(t, b, chatKey(ownerChat), 43).MediaNotes)
		assert.Empty(t, liveVideos(t, b, chatKey(ownerChat)), "never saved")
		assert.Empty(t, storedFiles(t, b.videoRoot))
		assert.Equal(t, []string{"text:" + note, "text:how long?"}, lastBlocks(t, stub, 0))
	})
}

// V3 step 4 (the plan's test): bytes that are no video the bot watches are
// "could not be decoded", and no video record is left. No tool runs for
// them: their first bytes name no container (probeDemuxer).
func TestHandleMediaMessage_Undecodable(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	files.put("v44", []byte("this is not a video, only text"))
	b.handleUpdate(context.Background(), nil, privateVideo(44, "and this?", models.Video{Duration: 4}))
	waitAllIdle(t, b)

	note := "[Video 0:04, 0.1 MB: not watched — could not be decoded]"
	assert.Equal(t, []MediaNote{{TelegramMessageID: 44, Note: note}}, rowOf(t, b, chatKey(ownerChat), 44).MediaNotes)
	var records int64
	require.NoError(t, b.db.Unscoped().Model(&Video{}).Count(&records).Error)
	assert.Zero(t, records, "no video record, not even a tombstone")
	assert.Equal(t, []string{"text:" + note, "text:and this?"}, lastBlocks(t, stub, 0))
	assert.Empty(t, storedFiles(t, videoTempRoot))
}

// standInTools stands in for the probe and the render of every video job of
// the test: the probe of a 5 s, 320×240 MP4 and a few bytes of JPEG, or the
// errors set; each step first runs its hook, when set.
type standInTools struct {
	mu                    sync.Mutex
	probeErr, sheetErr    error
	beforeProbe, inRender func()
	probes, renders       atomic.Int32
}

// standInVideoTools installs tools for the test.
func standInVideoTools(t *testing.T) *standInTools {
	t.Helper()
	tools := &standInTools{}
	prevProbe, prevSheet := videoProbe, videoSheet
	t.Cleanup(func() { videoProbe, videoSheet = prevProbe, prevSheet })
	videoProbe = func(ctx context.Context, path, kind string) (mediaProbe, error) {
		tools.probes.Add(1)
		tools.mu.Lock()
		hook, err := tools.beforeProbe, tools.probeErr
		tools.mu.Unlock()
		if hook != nil {
			hook()
		}
		if _, statErr := os.Stat(path); statErr != nil {
			return mediaProbe{}, statErr
		}
		if err != nil {
			return mediaProbe{}, err
		}
		return mediaProbe{Format: "mov,mp4,m4a,3gp,3g2,mj2", Codec: "h264", Duration: 5, Width: 320, Height: 240}, nil
	}
	videoSheet = func(ctx context.Context, path string, probe mediaProbe, spec sheetSpec) ([]byte, []float64, error) {
		tools.renders.Add(1)
		tools.mu.Lock()
		hook, err := tools.inRender, tools.sheetErr
		tools.mu.Unlock()
		if hook != nil {
			hook()
		}
		if err != nil {
			return nil, nil, err
		}
		return []byte{0xFF, 0xD8, 0xFF, 0xD9}, make([]float64, spec.Frames), nil
	}
	return tools
}

// standInClip is what a stand-in video's download brings.
var standInClip = []byte("\x00\x00\x00\x18ftypisom stand-in video bytes")

// V3 steps 4 and 7: every failure but a refusal of the media is "could not
// be processed", worded so as it may be transient; the sandbox's refusal
// among them, for that file alone (no video-off switch: the next video is
// watched). A render that finds nothing to show is "could not be decoded".
// A video saved and then not watched is deleted again: no live record, no
// file.
func TestHandleMediaMessage_FailuresAreNotes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, c := range map[string]struct {
		probeErr, sheetErr, getErr error
		reason                     string
	}{
		"the download fails":         {getErr: errors.New("telegram: Bad Request: file is temporarily unavailable"), reason: videoFailed},
		"the probe's tool fails":     {probeErr: fmt.Errorf("%w: ffprobe: exit status 1", errToolFailed), reason: videoFailed},
		"the probe times out":        {probeErr: context.DeadlineExceeded, reason: videoFailed},
		"the sandbox refuses":        {probeErr: fmt.Errorf("%w: ffprobe: exit status 125", errSandboxRefused), reason: videoFailed},
		"the probe refuses it":       {probeErr: fmt.Errorf("%w: codec %q", errUnsupportedMedia, "mpeg4"), reason: videoUndecodable},
		"the render fails":           {sheetErr: fmt.Errorf("%w: ffmpeg: exit status 234", errToolFailed), reason: videoFailed},
		"the render finds no frame":  {sheetErr: fmt.Errorf("%w (%w)", errNoFrame, errUnsupportedMedia), reason: videoUndecodable},
		"the render's own time ends": {sheetErr: context.DeadlineExceeded, reason: videoFailed},
	} {
		t.Run(name, func(t *testing.T) {
			b, stub, tg, files := videoTurnBot(t)
			logged := captureInfo(t)
			_ = captureErrors(t)
			tools := standInVideoTools(t)
			tools.probeErr, tools.sheetErr = c.probeErr, c.sheetErr
			files.put("v45", standInClip)
			if c.getErr != nil {
				files.fail["v45"] = c.getErr
			}

			b.handleUpdate(context.Background(), nil, privateVideo(45, "and now?", models.Video{Duration: 6}))
			waitAllIdle(t, b)

			size := ""
			if c.getErr == nil {
				size = ", " + videoSizeMB(int64(len(standInClip))) + " MB"
			}
			duration := "0:06"
			if c.sheetErr != nil {
				duration = "0:05" // the probe's
			}
			note := "[Video " + duration + size + ": not watched — " + c.reason + "]"
			assert.Equal(t, []MediaNote{{TelegramMessageID: 45, Note: note}}, rowOf(t, b, chatKey(ownerChat), 45).MediaNotes)
			assert.Empty(t, liveVideos(t, b, chatKey(ownerChat)), "none kept")
			assert.Empty(t, storedFiles(t, b.videoRoot))
			assert.Zero(t, stub.uploadCount(), "nothing uploaded")
			assert.Equal(t, []string{"text:" + note, "text:and now?"}, lastBlocks(t, stub, 0))
			assert.Equal(t, []string{"Open the Farm tab."}, sentTexts(tg.sent), "nothing new is said")
			assert.NotContains(t, logged.String(), "and now?", "no content in the log")
			assert.True(t, b.videoOn(), "video stays on")

			// The next video of the chat is watched as ever.
			tools.mu.Lock()
			tools.probeErr, tools.sheetErr = nil, nil
			tools.mu.Unlock()
			files.put("v46", standInClip)
			b.handleUpdate(context.Background(), nil, privateVideo(46, "", models.Video{Duration: 5}))
			waitAllIdle(t, b)
			assert.Len(t, rowOf(t, b, chatKey(ownerChat), 46).ImageLabels, 1)
		})
	}
}

// V3 step 3 (the decisions doc's download items): a download whose body
// runs past the limit is cut off there and refused, "over the 20 MB limit",
// as one getFile names as larger is; neither error, nor any log line,
// holds the download link or the bot's token.
func TestHandleMediaMessage_ADownloadPastTheLimitIsRefused(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, getFileSize := range map[string]int64{"by its body": 1000, "by getFile's size": 2 << 20} {
		t.Run(name, func(t *testing.T) {
			b, _, _, files := videoTurnBot(t)
			logged := captureInfo(t)
			errs := captureErrors(t)
			b.media.downloadBytes = 1 << 20 // a test's own limit, below the 20 MiB
			files.put("v47", bytes.Repeat([]byte{'v'}, 1<<20+1))
			files.size["v47"] = getFileSize // what getFile says: under the limit, or over it

			b.handleUpdate(context.Background(), nil, privateVideo(47, "", models.Video{Duration: 9, FileSize: 1000}))
			waitAllIdle(t, b)

			assert.Equal(t, []MediaNote{{TelegramMessageID: 47, Note: "[Video 0:09, 0.1 MB: not watched — over the 20 MB limit]"}},
				rowOf(t, b, chatKey(ownerChat), 47).MediaNotes)
			for _, log := range []string{logged.String(), errs.String()} {
				assert.NotContains(t, log, b.config.TelegramToken)
				assert.NotContains(t, log, "http://")
			}
		})
	}
}

// V3 step 3: a video's download is held to getFile's limit itself, 20 MiB
// (maxVideoDownloadBytes), below the 21 MiB every other download may bring
// (media.downloadBytes): a body one byte past it is refused, though getFile
// says less.
func TestHandleMediaMessage_ADownloadIsHeldToTwentyMiB(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	tools := standInVideoTools(t)
	require.Greater(t, b.media.downloadBytes, int64(maxVideoDownloadBytes), "the default budget is larger")
	files.put("v49", bytes.Repeat([]byte{'v'}, maxVideoDownloadBytes+1))
	files.size["v49"] = 1000

	b.handleUpdate(context.Background(), nil, privateVideo(49, "", models.Video{Duration: 9}))
	waitAllIdle(t, b)

	assert.Equal(t, []MediaNote{{TelegramMessageID: 49, Note: "[Video 0:09: not watched — over the 20 MB limit]"}},
		rowOf(t, b, chatKey(ownerChat), 49).MediaNotes)
	assert.Zero(t, tools.probes.Load(), "never probed")
	assert.Len(t, stub.requestBetas(), 1)
}

// V3 step 3, E2: the job's download goes to a temp directory of its own,
// in the process's video jobs' directory (named for the install, and
// random, in the OS's temp directory: here the test's), outside data/ and
// the video store, both of mode 0700, under an extensionless name; the
// job's directory is removed once its render returned, and the process's
// jobs' directory stays, empty.
func TestVideoJob_DownloadsIntoATempDirectoryOfItsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, files := videoTurnBot(t)
	tools := standInVideoTools(t)
	var parent, seen, name string
	var mode, parentMode fs.FileMode
	tools.beforeProbe = func() {
		top, err := os.ReadDir(videoTempRoot)
		require.NoError(t, err)
		require.Len(t, top, 1, "the process's video jobs' directory alone")
		parent = filepath.Join(videoTempRoot, top[0].Name())
		info, err := os.Lstat(parent)
		require.NoError(t, err)
		parentMode = info.Mode()
		entries, err := os.ReadDir(parent)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		name = entries[0].Name()
		dir := filepath.Join(parent, name)
		info, err = os.Stat(dir)
		require.NoError(t, err)
		mode = info.Mode().Perm()
		inside, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, inside, 1, "it holds the download alone")
		seen = inside[0].Name()
	}
	files.put("v48", standInClip)
	b.handleUpdate(context.Background(), nil, privateVideo(48, "", models.Video{Duration: 5}))
	waitAllIdle(t, b)

	assert.Equal(t, videoDownloadName, seen, "extensionless")
	assert.True(t, strings.HasPrefix(name, "video-job-"), name)
	assert.Equal(t, videoJobsParent(b.install), parent, "the process's own")
	assert.True(t, strings.HasPrefix(filepath.Base(parent), "tgbot-"+b.install+"-video-jobs-"), parent)
	assert.True(t, parentMode.IsDir(), "a real directory")
	if !onWindows() {
		assert.Equal(t, fs.FileMode(0o700), mode)
		assert.Equal(t, fs.ModeDir|0o700, parentMode)
	}
	assert.Empty(t, storedFiles(t, videoTempRoot), "removed with the job")
	entries, err := os.ReadDir(parent)
	require.NoError(t, err)
	assert.Empty(t, entries, "the install's video jobs' directory stays, empty")
}

// Scoped Task 5 r2 F4: a relative temp directory (a relative TMPDIR) is
// taken from the working directory: the process's video jobs' directory,
// and every job's in it, is absolute, as each job's guard takes the paths
// it is given (inputDirSafe), so the startup check sees what the guard
// does.
func TestVideoJobsParent_IsAbsoluteForARelativeTempDirectory(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Chdir(t.TempDir())
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Mkdir("tmp", 0o700))
	prev := videoTempRoot
	videoTempRoot = "tmp" // as a relative TMPDIR would have it
	t.Cleanup(func() { videoTempRoot = prev })

	dir, err := newVideoJobDir("0123456789abcdef")
	require.NoError(t, err)
	t.Cleanup(dir.close)
	parent := videoJobsParent("0123456789abcdef")
	assert.True(t, strings.HasPrefix(parent, filepath.Join(wd, "tmp", "tgbot-0123456789abcdef-video-jobs-")), parent)
	assert.True(t, filepath.IsAbs(dir.path), "a job's directory is absolute: %s", dir.path)
	assert.Equal(t, parent, filepath.Dir(dir.path))
}

// E2, HC2-26: the process's video jobs' directory lies in the OS's temp
// directory (videoTempRoot), named for the install and random
// (tgbot-<install>-video-jobs-<random>), is made mode 0700 by the first
// that needs it (a job, or the startup check), and is used as it is after;
// every job's directory lies in it, under a random name (video-job-<random>)
// and mode 0700, and another install's jobs have one of their own. The
// startup check's own job directory is removed again.
func TestVideoJobsDir_IsTheInstallsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	root := useVideoTempRoot(t)
	const install = "0123456789abcdef"
	parent, info, err := videoJobsDir(install)
	require.NoError(t, err)
	assert.Equal(t, root, filepath.Dir(parent))
	assert.True(t, strings.HasPrefix(filepath.Base(parent), "tgbot-"+install+"-video-jobs-"), parent)
	assert.NoError(t, ownVideoJobsDir(info), "a directory of the bot's own")
	if !onWindows() {
		assert.Equal(t, fs.ModeDir|0o700, info.Mode())
	}
	again, _, err := videoJobsDir(install)
	require.NoError(t, err)
	assert.Equal(t, parent, again, "used as it is")

	dir, err := newVideoJobDir(install)
	require.NoError(t, err)
	t.Cleanup(dir.close)
	assert.Equal(t, parent, filepath.Dir(dir.path))
	assert.Equal(t, filepath.Base(dir.path), dir.name)
	assert.True(t, strings.HasPrefix(dir.name, "video-job-"), dir.name)
	if !onWindows() {
		made, err := os.Lstat(dir.path)
		require.NoError(t, err)
		assert.Equal(t, fs.ModeDir|0o700, made.Mode())
	}
	other, err := newVideoJobDir("fedcba9876543210")
	require.NoError(t, err)
	t.Cleanup(other.close)
	assert.NotEqual(t, parent, filepath.Dir(other.path), "another install's jobs have their own")

	require.NoError(t, videoJobsReady(install))
	entries, err := os.ReadDir(parent)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "the startup check's job directory is removed again")
}

// dirLink makes link a link to the directory target, and reports whether
// it could: a symbolic link, or on Windows, where one may need a privilege,
// a junction.
func dirLink(t *testing.T, target, link string) bool {
	t.Helper()
	if err := os.Symlink(target, link); err == nil {
		return true
	}
	if onWindows() {
		out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
		if err == nil {
			return true
		}
		t.Logf("mklink /J: %v: %s", err, out)
	}
	return false
}

// makeDirLink is dirLink, the test skipped where no link can be made.
func makeDirLink(t *testing.T, target, link string) {
	t.Helper()
	if !dirLink(t, target, link) {
		t.Skip("no link to a directory can be made here")
	}
}

// E2, HC2-26: the process's video jobs' directory found no longer a
// directory of the bot's own (a file, a link to a directory, or on Unix
// one of another mode, in its place) is refused: the next video job makes
// a new one under a new random name, never by the name it had, and its
// video is watched; what took the old one's place is left as it is, and
// nothing is written through the link.
func TestVideoJobsDir_RefusesOneNotOfItsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	cases := []struct {
		name  string
		unix  bool
		setUp func(t *testing.T, parent, target string)
	}{
		{"a file", false, func(t *testing.T, parent, _ string) {
			require.NoError(t, os.WriteFile(parent, []byte("not a directory"), 0o600))
		}},
		{"a link to a directory", false, func(t *testing.T, parent, target string) { makeDirLink(t, target, parent) }},
		{"a directory of mode 0755", true, func(t *testing.T, parent, _ string) {
			require.NoError(t, os.Mkdir(parent, 0o755))
			require.NoError(t, os.Chmod(parent, 0o755)) // past the umask
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.unix && onWindows() {
				t.Skip("modes are not checked on Windows")
			}
			b, stub, _, files := videoTurnBot(t)
			_ = captureInfo(t)
			standInVideoTools(t)
			parent, _, err := videoJobsDir(b.install)
			require.NoError(t, err)
			require.NoError(t, os.Remove(parent))
			target := t.TempDir()
			c.setUp(t, parent, target)
			squat, err := os.Lstat(parent)
			require.NoError(t, err)

			files.put("v50", standInClip)
			b.handleUpdate(context.Background(), nil, privateVideo(50, "SECRET", models.Video{Duration: 5}))
			waitAllIdle(t, b)

			made := videoJobsParent(b.install)
			assert.NotEqual(t, parent, made, "made again under a new name")
			assert.True(t, strings.HasPrefix(filepath.Base(made), "tgbot-"+b.install+"-video-jobs-"), made)
			row := rowOf(t, b, chatKey(ownerChat), 50)
			assert.Nil(t, row.MediaNotes, "its video is watched")
			assert.Len(t, row.ImageLabels, 1)
			assert.Empty(t, storedFiles(t, target), "nothing is written through a link")
			now, err := os.Lstat(parent)
			require.NoError(t, err)
			assert.True(t, os.SameFile(squat, now), "what took its place is left as it is")
			assert.Len(t, stub.requestBetas(), 1, "the video is answered")
		})
	}
}

// E2: staleVideoJobAge is at least 30 minutes, and past the longest a job
// keeps its directory: the timeouts of its download, its probe and its
// render, between which it is made and once it is removed.
func TestStaleVideoJobAge_IsFarPastAJobsLongestUse(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assert.GreaterOrEqual(t, staleVideoJobAge, 30*time.Minute)
	assert.Greater(t, staleVideoJobAge, defaultMediaBudgets.downloadTimeout+probeTimeout+sheetTimeout)
}

// ageVideoJobs makes the sweep of stale video jobs' directories go by a
// clock an hour ahead: what changed more than staleVideoJobAge before that
// (everything the test makes now) is stale to it.
func ageVideoJobs(t *testing.T) time.Time {
	t.Helper()
	later := time.Now().Add(time.Hour)
	prev := videoJobsNow
	videoJobsNow = func() time.Time { return later }
	t.Cleanup(func() { videoJobsNow = prev })
	return later
}

// jobDirWith makes directory dir holding a download, and returns the
// download's path.
func jobDirWith(t *testing.T, dir string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o700))
	p := filepath.Join(dir, videoDownloadName)
	require.NoError(t, os.WriteFile(p, []byte("a customer's video"), 0o600))
	return p
}

// gone reports whether nothing is at p, links not followed.
func gone(p string) bool {
	_, err := os.Lstat(p)
	return errors.Is(err, fs.ErrNotExist)
}

// E2, the sweep: of the install's video jobs' directory, the entries named
// as a job's directory is that are older than staleVideoJobAge go, a
// directory with all in it, a link as a link (its target and all in it
// kept), a file as a file; a younger one stays (a job, of this process or
// another of the install's, may be using it), and so does every entry not
// named as a job's, whatever its age, and everything outside the
// directory, another install's jobs' directory among them. Counts are
// logged, never a name.
func TestSweepStaleVideoJobs_TakesOnlyTheStaleJobDirectories(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, _ := videoTurnBot(t)
	logged := captureInfo(t)
	parent, _, err := videoJobsDir(b.install)
	require.NoError(t, err)
	later := ageVideoJobs(t)

	stale := filepath.Join(parent, "video-job-111")
	staleDownload := jobDirWith(t, stale)
	staleFile := filepath.Join(parent, "video-job-file")
	require.NoError(t, os.WriteFile(staleFile, nil, 0o600))
	young := filepath.Join(parent, "video-job-222")
	youngDownload := jobDirWith(t, young)
	recent := later.Add(-staleVideoJobAge + time.Minute)
	require.NoError(t, os.Chtimes(young, recent, recent))
	notAJob := filepath.Join(parent, "other-entry")
	notAJobFile := jobDirWith(t, notAJob)
	outside := jobDirWith(t, filepath.Join(videoTempRoot, "video-job-outside"))
	otherParent, _, err := videoJobsDir("fedcba9876543210")
	require.NoError(t, err)
	otherInstall := jobDirWith(t, filepath.Join(otherParent, "video-job-333"))
	target := t.TempDir()
	targetFile := jobDirWith(t, filepath.Join(target, "video-job-444"))
	link := filepath.Join(parent, "video-job-link")
	linked := dirLink(t, target, link)
	t.Logf("a link to a directory made: %v", linked)

	b.sweepStaleVideoJobs()

	assert.True(t, gone(stale), "a stale job's directory goes")
	assert.True(t, gone(staleDownload))
	assert.True(t, gone(staleFile), "a stale file of a job's name goes")
	assert.FileExists(t, youngDownload, "a younger one stays")
	assert.FileExists(t, notAJobFile, "an entry not named as a job's stays")
	assert.FileExists(t, outside, "nothing outside the install's jobs' directory is touched")
	assert.FileExists(t, otherInstall, "nor another install's")
	assert.FileExists(t, targetFile, "a link is never followed")
	want := 2
	if linked {
		want = 3
		assert.True(t, gone(link), "a stale link goes, as a link")
	}
	assert.Contains(t, logged.String(), fmt.Sprintf("video sweep: %d stale video job directories removed, 0 could not be", want))
	assert.NotContains(t, logged.String(), "video-job-", "counts only, never a name")

	logged.Reset()
	b.sweepStaleVideoJobs()
	assert.Empty(t, logged.String(), "nothing stale left: nothing logged")
}

// HC2-27 (Task 5 r2's F6, its probe SR7 written again): a job's directory
// stamped ahead of the clock, as after the clock stepped back, is young
// only within staleVideoJobAge of it. One stamped 10 days ahead goes, as a
// stale one does; one 10 minutes ahead stays, as a job may be using it. By
// the host's own clock, which stamps the directories.
func TestSweepStaleVideoJobs_TakesOneStampedFarAhead(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, _ := videoTurnBot(t)
	logged := captureInfo(t)
	parent, _, err := videoJobsDir(b.install)
	require.NoError(t, err)
	now := time.Now()
	ahead := filepath.Join(parent, "video-job-days-ahead")
	aheadDownload := jobDirWith(t, ahead)
	require.NoError(t, os.Chtimes(ahead, now.Add(10*24*time.Hour), now.Add(10*24*time.Hour)))
	soon := filepath.Join(parent, "video-job-minutes-ahead")
	soonDownload := jobDirWith(t, soon)
	require.NoError(t, os.Chtimes(soon, now.Add(10*time.Minute), now.Add(10*time.Minute)))

	b.sweepStaleVideoJobs()

	assert.True(t, gone(ahead), "10 days ahead: stale, it goes")
	assert.True(t, gone(aheadDownload))
	assert.FileExists(t, soonDownload, "10 minutes ahead: young, it stays")
	assert.Contains(t, logged.String(), "video sweep: 1 stale video job directories removed, 0 could not be")
}

// HC2-27: videoJobYoung's bounds, by a clock of the test's: a directory is
// young from staleVideoJobAge before the clock to staleVideoJobAge after
// it, both included, and stale a nanosecond past either.
func TestVideoJobYoung_WithinStaleVideoJobAgeEitherSide(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	prev := videoJobsNow
	videoJobsNow = func() time.Time { return now }
	t.Cleanup(func() { videoJobsNow = prev })
	for _, c := range []struct {
		changed time.Time
		young   bool
	}{
		{now, true},
		{now.Add(-staleVideoJobAge), true},
		{now.Add(-staleVideoJobAge - time.Nanosecond), false},
		{now.Add(staleVideoJobAge), true},
		{now.Add(staleVideoJobAge + time.Nanosecond), false},
		{now.Add(10 * time.Minute), true},
		{now.Add(10 * 24 * time.Hour), false},
	} {
		assert.Equal(t, c.young, videoJobYoung(c.changed), "changed %v from the clock", c.changed.Sub(now))
	}
}

// E2, HC2-26: a jobs' directory that is no directory of the bot's own
// (here a link to another directory, in place of the process's own, and
// one planted under an earlier process's name) is not swept at all:
// nothing in what it leads to is touched, the link stays, and that is
// counted, never named.
func TestSweepStaleVideoJobs_SweepsNothingInADirectoryNotOfItsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, _ := videoTurnBot(t)
	logged := captureInfo(t)
	errs := captureErrors(t)
	ageVideoJobs(t)
	target := t.TempDir()
	download := jobDirWith(t, filepath.Join(target, "video-job-555"))
	parent, _, err := videoJobsDir(b.install)
	require.NoError(t, err)
	require.NoError(t, os.Remove(parent))
	planted := filepath.Join(videoTempRoot, "tgbot-"+b.install+"-video-jobs-planted")
	if !dirLink(t, target, parent) || !dirLink(t, target, planted) {
		t.Skip("no link to a directory can be made here")
	}

	b.sweepStaleVideoJobs()

	assert.FileExists(t, download, "nothing behind the links is touched")
	assert.False(t, gone(parent), "the links stay")
	assert.False(t, gone(planted))
	assert.Contains(t, logged.String(), "video sweep: 0 stale video job directories removed, 0 could not be; "+
		"0 earlier video jobs' directories removed, 0 could not be; 2 names not the bot's own, not swept; 0 of the bot's own changed as they were opened, not swept")
	assert.Empty(t, errs.String(), "names not the bot's own are logged as information (R2-5)")
	assert.NotContains(t, logged.String(), "tgbot-", "counts only, never a name")
}

// HC2-28 (Task 5 r2's F8, E2m): the directory the sweep opens must be the
// one it checked. Here the open (openVideoJobsRoot) gives another
// directory, as a swap between the check and the open would: nothing in
// it is removed though its job's directory is stale, that is logged, and
// nothing else is swept either, the stale job's directory in the jobs'
// directory checked among it.
func TestSweepStaleVideoJobs_SweepsNothingWhenTheDirectoryOpenedIsNotTheOneChecked(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, _ := videoTurnBot(t)
	logged := captureErrors(t)
	counted := captureInfo(t)
	parent, _, err := videoJobsDir(b.install)
	require.NoError(t, err)
	ageVideoJobs(t)
	checked := jobDirWith(t, filepath.Join(parent, "video-job-checked"))
	other := t.TempDir()
	opened := jobDirWith(t, filepath.Join(other, "video-job-opened"))
	prev := openVideoJobsRoot
	t.Cleanup(func() { openVideoJobsRoot = prev })
	openVideoJobsRoot = func(string) (*os.Root, error) { return os.OpenRoot(other) }

	b.sweepStaleVideoJobs()

	assert.FileExists(t, opened, "nothing in the directory opened is removed")
	assert.FileExists(t, checked, "nor in the one checked")
	assert.Contains(t, logged.String(), "video sweep: 0 stale video job directories removed, 0 could not be; "+
		"0 earlier video jobs' directories removed, 0 could not be; 0 names not the bot's own, not swept; 1 of the bot's own changed as they were opened, not swept",
		"a race: an error (R2-5)")
	assert.NotContains(t, counted.String(), "removed", "nothing is swept")
}

// D1 round 3's R3-2 (the scoped re-check's N4): a jobs' directory of the
// bot's own whose open fails for another reason than a change (here the
// open itself refused with a permission error, as EACCES is; too many
// files open, EMFILE, is another) is counted as one that could not be,
// not as one that changed as it was opened; the line is an error either
// way, and nothing in it is swept.
func TestSweepStaleVideoJobs_AJobsDirectoryThatCannotBeOpenedIsCountedAsCouldNotBe(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, _ := videoTurnBot(t)
	logged := captureErrors(t)
	_ = captureInfo(t)
	asIfANewProcess(t)
	earlier := filepath.Join(videoTempRoot, jobsDirName(b.install)+"-earlier")
	job := staleDir(t, filepath.Join(earlier, "video-job-kept"))
	old := time.Now().Add(-2 * staleVideoJobAge)
	require.NoError(t, os.Chmod(earlier, 0o700))
	require.NoError(t, os.Chtimes(earlier, old, old))
	opened := 0
	prev := openVideoJobsRoot
	t.Cleanup(func() { openVideoJobsRoot = prev })
	openVideoJobsRoot = func(name string) (*os.Root, error) {
		opened++
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}

	b.sweepStaleVideoJobs()

	require.Positive(t, opened, "the earlier jobs' directory was opened")
	assert.FileExists(t, job, "nothing in it is swept")
	assert.DirExists(t, earlier, "and it stays")
	assert.Contains(t, logged.String(), fmt.Sprintf("video sweep: 0 stale video job directories removed, 0 could not be; "+
		"0 earlier video jobs' directories removed, %d could not be; 0 names not the bot's own, not swept; 0 of the bot's own changed as they were opened, not swept", opened),
		"could not be, not changed: an error")
}

// A jobs' directory of the bot's own, opened, whose names cannot be read
// for another reason than its being gone (here its listing's open refused
// with too many files open, EMFILE, as dirNames would get it) is counted
// apart from the jobs' directories that could not be removed: none of its
// own was looked at. The line, an error, counts it in its own clause and
// nothing else, and the directory, stale and empty, stays: the sweep
// removes no jobs' directory whose names it did not read.
func TestSweepStaleVideoJobs_AJobsDirectoryWhoseNamesCannotBeReadIsCountedApart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, _ := videoTurnBot(t)
	logged := captureErrors(t)
	counted := captureInfo(t)
	asIfANewProcess(t)
	earlier := filepath.Join(videoTempRoot, jobsDirName(b.install)+"-earlier")
	require.NoError(t, os.Mkdir(earlier, 0o700))
	old := time.Now().Add(-2 * staleVideoJobAge)
	require.NoError(t, os.Chtimes(earlier, old, old))
	listed := 0
	prev := dirNames
	t.Cleanup(func() { dirNames = prev })
	dirNames = func(*os.Root) ([]string, error) {
		listed++
		return nil, &fs.PathError{Op: "open", Path: ".", Err: syscall.EMFILE}
	}

	b.sweepStaleVideoJobs()

	require.Equal(t, 1, listed, "the earlier jobs' directory, opened and listed")
	assert.DirExists(t, earlier, "stale and empty, it stays")
	assert.Contains(t, logged.String(), "video sweep: 0 stale video job directories removed, 0 could not be; "+
		"0 earlier video jobs' directories removed, 0 could not be; 0 names not the bot's own, not swept; 0 of the bot's own changed as they were opened, not swept; "+
		"1 of the bot's own whose names could not be read, not swept\n", "counted apart, once, an error")
	assert.NotContains(t, counted.String(), "video sweep:", "one line, an error")
}

// E2: the sweep of stale video jobs' directories runs as the bot starts and
// with each run of the video sweep after (hourly; here every 10 ms): a
// directory a crashed process left goes at startup, one left later at the
// next run.
func TestStart_SweepsStaleVideoJobs(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	useVideoTempRoot(t)
	oneConnection(t, b)
	_ = captureInfo(t)
	parent, _, err := videoJobsDir(b.install)
	require.NoError(t, err)
	old := time.Now().Add(-2 * staleVideoJobAge)
	left := filepath.Join(parent, "video-job-before")
	jobDirWith(t, left)
	require.NoError(t, os.Chtimes(left, old, old))
	b.jobs = jobSchedule{videos: 10 * time.Millisecond}
	b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); b.maintaining.Wait() })

	b.Start(ctx)

	require.Eventually(t, func() bool { return gone(left) }, 5*time.Second, 5*time.Millisecond, "at startup")
	later := filepath.Join(parent, "video-job-after")
	jobDirWith(t, later)
	require.NoError(t, os.Chtimes(later, old, old))
	require.Eventually(t, func() bool { return gone(later) }, 5*time.Second, 5*time.Millisecond, "at the next run")
}

// Blind Task 5 r2 M2 (the scoped r2 probe SR6, adopted): a bot with video
// off that keeps no video (mayHoldVideos false), and so runs no video
// sweep, still sweeps its install's stale video jobs' directories once, as
// it starts: what a crash left, a customer's download in it, goes whatever
// the bot's video is now. The hourly run stays with the video sweep, which
// such a bot does not run.
func TestStart_SweepsStaleVideoJobsWithVideoOff(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123) // video off
	useVideoTempRoot(t)
	oneConnection(t, b)
	_ = captureInfo(t)
	require.False(t, b.mayHoldVideos())
	parent, _, err := videoJobsDir(b.install)
	require.NoError(t, err)
	old := time.Now().Add(-2 * staleVideoJobAge)
	left := filepath.Join(parent, "video-job-crashed")
	jobDirWith(t, left)
	require.NoError(t, os.Chtimes(left, old, old))
	b.jobs = jobSchedule{videos: 10 * time.Millisecond}
	b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); b.maintaining.Wait() })

	b.Start(ctx)

	require.Eventually(t, func() bool { return gone(left) }, 5*time.Second, 5*time.Millisecond, "at startup")
	later := filepath.Join(parent, "video-job-later")
	jobDirWith(t, later)
	require.NoError(t, os.Chtimes(later, old, old))
	time.Sleep(200 * time.Millisecond) // 20 periods of a video sweep, which this bot does not run
	assert.False(t, gone(later), "no hourly run without the video sweep")
}

// Blind Task 5 r2 M3 (the scoped r2 probe SR5 and the blind r2 probe P2,
// adopted): the stand-in for a bot no process runs (orphan) has no
// install, and its video sweep sweeps no video jobs' directory: neither
// the one named for no install (<tmp>/tgbot--video-jobs), which any local
// user could make, so nothing there is looked at or logged, nor the
// install's own, which the install's bots sweep.
func TestSweepStaleVideoJobs_AnOrphansStandInSweepsNone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	old := time.Now().Add(-2 * staleVideoJobAge)
	t.Run("a file where no install's jobs' directory would be", func(t *testing.T) {
		b := videoTestBot(t)
		root := useVideoTempRoot(t)
		logged := captureErrors(t)
		require.NoError(t, os.WriteFile(filepath.Join(root, "tgbot--video-jobs"), []byte("planted"), 0o600))
		o := b.orphan(orphanBot{id: 999, identifier: "gone_bot"}, 0)
		require.Empty(t, o.install)
		o.sweepStaleVideoJobs()
		assert.Empty(t, logged.String(), "nothing looked at, nothing logged")
	})
	t.Run("a stale job's directory there, and one in the install's", func(t *testing.T) {
		b := videoTestBot(t)
		root := useVideoTempRoot(t)
		_ = captureInfo(t)
		_ = captureErrors(t)
		none := filepath.Join(root, "tgbot--video-jobs")
		require.NoError(t, os.Mkdir(none, videoJobsDirMode))
		planted := filepath.Join(none, "video-job-planted")
		jobDirWith(t, planted)
		require.NoError(t, os.Chtimes(planted, old, old))
		parent, _, err := videoJobsDir(b.install)
		require.NoError(t, err)
		stale := filepath.Join(parent, "video-job-orphan")
		jobDirWith(t, stale)
		require.NoError(t, os.Chtimes(stale, old, old))

		b.orphan(orphanBot{id: 4242}, 0).sweepStaleVideoJobs()
		assert.False(t, gone(planted), "the stand-in sweeps no install's directory")
		assert.False(t, gone(stale), "nor the install's")

		b.sweepStaleVideoJobs()
		assert.True(t, gone(stale), "the install's own bot sweeps it")
	})
}

// fakeFileInfo is an fs.FileInfo of a mode and a Sys of a test's choice.
type fakeFileInfo struct {
	mode fs.FileMode
	sys  any
}

func (f fakeFileInfo) Name() string       { return "tgbot-x-video-jobs" }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return f.sys }

// The sandbox's input-directory guard (inputDirRefusal) allows a video
// job's temp directory, outside the bot's places, and refuses the same
// directory made beneath data/: a job's directory must be the OS's temp
// directory's (newVideoJobDir).
func TestVideoJobDir_TheGuardAllowsItOutsideDataOnly(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	real := func(p string) string { return p }
	assert.NoError(t, inputDirRefusal("/tmp/video-job-123", "/tmp/video-job-123", appPlaces, real))
	assert.ErrorContains(t, inputDirRefusal("/app/data/video-job-123", "/app/data/video-job-123", appPlaces, real), "the input directory")
	assert.ErrorContains(t, inputDirRefusal("/app/data/videos/video-job-123", "/app/data/videos/video-job-123", appPlaces, real), "the input directory")
	assert.ErrorContains(t, inputDirRefusal("/app/video-job-123", "/app/video-job-123", appPlaces, real), "the input directory")
}

// onWindows reports whether the test runs on Windows, where file modes are
// not checked.
func onWindows() bool { return os.PathSeparator == '\\' }

// heldIn is row id's copy in conversation k's memory, and whether memory
// holds one.
func heldIn(b *Bot, k convKey, id uint) (Message, bool) {
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	if mem := b.chatMemories[k]; mem != nil {
		if i := slices.IndexFunc(mem.Messages, func(m Message) bool { return m.ID == id }); i >= 0 {
			return mem.Messages[i], true
		}
	}
	return Message{}, false
}
