package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Task 3: the video store. A video's record and file are scoped to its bot
// and conversation (A1, Ruling 11), its refs never given twice there, its
// path built from integers and a digest only (A2), its file kept until it
// expires, the store's cap evicts it, or its message is deleted for good
// (A3, A4); a lookup finds only a live video of a live message (A5).

// videoTestBot is a bot with video on, its store in a temp directory.
func videoTestBot(t *testing.T) *Bot {
	t.Helper()
	b, _ := setupBotForTest(t, 123)
	b.videoRoot = t.TempDir()
	cfg := VideoConfig{}.withDefaults()
	b.video = &cfg
	return b
}

// mp4Probe is the probe of a 5 s portrait MP4.
func mp4Probe() mediaProbe {
	return mediaProbe{Format: "mov,mp4,m4a,3gp,3g2,mj2", Codec: "h264", Duration: 5, Width: 720, Height: 1280}
}

// videoBytes is n bytes of stand-in video.
func videoBytes(n int) []byte { return bytes.Repeat([]byte{'v'}, n) }

// saveTestVideo saves a video of n bytes in conversation k, from Telegram
// message tgID, and requires it to be saved.
func saveTestVideo(t *testing.T, b *Bot, k convKey, tgID, n int) Video {
	t.Helper()
	v, err := b.saveVideo(k, tgID, "video", videoBytes(n), mp4Probe())
	require.NoError(t, err)
	return v
}

// linkedTestVideo saves a video in conversation k and links it to a user
// row of k's, which it returns too.
func linkedTestVideo(t *testing.T, b *Bot, k convKey, tgID int) (Video, Message) {
	t.Helper()
	row := b.createMessage(k, customer.ID, "customer", "user", "", true)
	row.TelegramMessageID = tgID
	require.NoError(t, b.storeMessage(&row))
	v := saveTestVideo(t, b, k, tgID, 64)
	require.NoError(t, b.linkVideoToMessage(v.ID, row.ID))
	v.MessageID = row.ID
	return v, row
}

// storeRootOf is b's store root as the store resolves it.
func storeRootOf(t *testing.T, b *Bot) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(b.videoRoot)
	require.NoError(t, err)
	return root
}

// videoRecord is the record of video id, soft-deleted or not; the zero
// record once it is gone.
func videoRecord(t *testing.T, b *Bot, id uint) Video {
	t.Helper()
	var v Video
	require.NoError(t, b.db.Unscoped().Where("id = ?", id).Limit(1).Find(&v).Error)
	return v
}

// requireVideoGone checks that v's file and directory are gone, and that
// its record is a tombstone of its ref, or gone.
func requireVideoGone(t *testing.T, b *Bot, v Video, msgAndArgs ...any) {
	t.Helper()
	_, err := os.Lstat(filepath.Dir(v.Path))
	assert.True(t, errors.Is(err, fs.ErrNotExist), "the video's directory is gone: %v %v", err, msgAndArgs)
	rec := videoRecord(t, b, v.ID)
	if rec.ID == 0 {
		return
	}
	assert.True(t, rec.DeletedAt.Valid, "its record is a tombstone %v", msgAndArgs)
	assert.Equal(t, Video{Model: gorm.Model{ID: rec.ID, CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt, DeletedAt: rec.DeletedAt},
		BotID: v.BotID, BusinessConnectionID: v.BusinessConnectionID, ChatID: v.ChatID, ThreadID: v.ThreadID, Ref: v.Ref, ExpiresAt: rec.ExpiresAt},
		rec, "a tombstone keeps nothing but its ref %v", msgAndArgs)
	for _, at := range []time.Time{rec.CreatedAt, rec.UpdatedAt, rec.DeletedAt.Time, rec.ExpiresAt} {
		assert.True(t, at.Equal(videoTombstoneTime), "nor any time of the video's: %v %v", at, msgAndArgs)
	}
}

// requireVideoKept checks that v's file is still stored.
func requireVideoKept(t *testing.T, b *Bot, v Video, msgAndArgs ...any) {
	t.Helper()
	data, err := os.ReadFile(v.Path)
	assert.NoError(t, err, msgAndArgs...)
	assert.Len(t, data, int(v.SizeBytes), msgAndArgs...)
	rec := videoRecord(t, b, v.ID)
	assert.False(t, rec.DeletedAt.Valid, msgAndArgs...)
	assert.Equal(t, v.Path, rec.Path, msgAndArgs...)
}

var (
	privateChat = convKey{chatID: customer.ID}
	otherChat   = convKey{chatID: customer.ID + 1}
)

// A1, Ruling 11: refs count per conversation from v1; the file lands in its
// own directory, <root>/<bot>/<conversation>/<ref>/video.<ext>, the
// extension from the probed format, never from Telegram; the directories
// 0700 and the file 0600.
func TestSaveVideo_RefsPerChat(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	a1 := saveTestVideo(t, b, privateChat, 10, 100)
	a2 := saveTestVideo(t, b, privateChat, 11, 100)
	b1 := saveTestVideo(t, b, otherChat, 12, 100)
	assert.Equal(t, []string{"v1", "v2", "v1"}, []string{a1.Ref, a2.Ref, b1.Ref})

	root := storeRootOf(t, b)
	bot := strconv.FormatUint(uint64(b.botID), 10)
	assert.Equal(t, filepath.Join(root, bot, strconv.FormatInt(customer.ID, 10)+"_0", "v1", "video.mp4"), a1.Path)
	assert.Equal(t, filepath.Join(root, bot, strconv.FormatInt(customer.ID+1, 10)+"_0", "v1", "video.mp4"), b1.Path)
	for _, v := range []Video{a1, a2, b1} {
		requireVideoKept(t, b, v)
		entries, err := os.ReadDir(filepath.Dir(v.Path))
		require.NoError(t, err)
		assert.Len(t, entries, 1, "a video's directory holds its file alone")
	}
	assert.Equal(t, Video{BotID: b.botID, ChatID: customer.ID, Ref: "v1", TelegramMessageID: 10, Kind: "video", Path: a1.Path,
		Duration: 5, Width: 720, Height: 1280, SizeBytes: 100, KeyframeGap: new(float64), ExpiresAt: a1.ExpiresAt, Model: a1.Model}, videoRecord(t, b, a1.ID))

	for format, ext := range map[string]string{"matroska,webm": "webm", "gif": "gif"} {
		probe := mp4Probe()
		probe.Format = format
		v, err := b.saveVideo(privateChat, 20, "animation", videoBytes(10), probe)
		require.NoError(t, err)
		assert.Equal(t, "video."+ext, filepath.Base(v.Path), "the extension is the probed format's")
	}

	if runtime.GOOS == "windows" {
		return // file modes are not kept on Windows
	}
	info, err := os.Stat(a1.Path)
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o600), info.Mode().Perm())
	for dir := filepath.Dir(a1.Path); dir != root; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		require.NoError(t, err)
		assert.Equal(t, fs.FileMode(0o700), info.Mode().Perm(), dir)
	}
}

// Review Focus 3: two videos of one album saved at once get distinct refs,
// with no unique-index error.
func TestSaveVideo_ConcurrentRefsAreDistinct(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	oneConnection(t, b)
	const n = 8
	refs := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			v, err := b.saveVideo(privateChat, 100+i, "video", videoBytes(32), mp4Probe())
			refs[i], errs[i] = v.Ref, err
		})
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	assert.ElementsMatch(t, []string{"v1", "v2", "v3", "v4", "v5", "v6", "v7", "v8"}, refs)
}

// A deleted video's ref is never given again in its conversation, though
// the deleted record keeps nothing else (a tombstone, at most one a
// conversation); a ref goes by the highest given, not by how many are left.
func TestSaveVideo_RefsAreNeverGivenTwice(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	v1, _ := linkedTestVideo(t, b, privateChat, 10)
	v2, row2 := linkedTestVideo(t, b, privateChat, 11)
	v3, row3 := linkedTestVideo(t, b, privateChat, 12)

	require.NoError(t, b.deleteVideosForMessage(row2.ID)) // the middle one
	assert.Equal(t, "v4", saveTestVideo(t, b, privateChat, 13, 8).Ref, "not v3 again: the refs left are not counted")
	require.NoError(t, b.deleteVideosForMessage(row3.ID))
	requireVideoGone(t, b, v2)
	requireVideoGone(t, b, v3)
	requireVideoKept(t, b, v1)
	v5 := saveTestVideo(t, b, privateChat, 14, 8)
	assert.Equal(t, "v5", v5.Ref)

	var tombstones int64
	require.NoError(t, b.db.Unscoped().Model(&Video{}).Where("deleted_at IS NOT NULL").Count(&tombstones).Error)
	assert.Zero(t, tombstones, "none is needed while a newer video holds the highest ref")

	require.NoError(t, b.deleteVideos([]Video{v5})) // the newest
	requireVideoGone(t, b, v5)
	require.NoError(t, b.db.Unscoped().Model(&Video{}).Where("deleted_at IS NOT NULL").Count(&tombstones).Error)
	assert.Equal(t, int64(1), tombstones, "its tombstone holds the highest ref")
	assert.Equal(t, "v6", saveTestVideo(t, b, privateChat, 15, 8).Ref, "not v5 again")
	_, err := b.findVideo(privateChat, "v5")
	assert.ErrorIs(t, err, errVideoExpired, "the deleted ref reads as gone")
}

// E8 (scoped SR1, kills MS9): another topic's compaction of its tombstones
// never takes this topic's newest, so this topic's refs are never given
// twice: compaction goes by the whole conversation, its topic included.
func TestSaveVideo_CompactionKeepsEachTopicsNewestTombstone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	_ = captureInfo(t)
	topicA, topicB := convKey{chatID: -100500, threadID: 7}, convKey{chatID: -100500, threadID: 8}
	saveTestVideo(t, b, topicA, 1, 8)
	a2 := saveTestVideo(t, b, topicA, 2, 8)
	require.NoError(t, b.deleteVideos([]Video{a2})) // topic A's newest: a tombstone of v2
	var bs []Video
	for i := range 3 {
		bs = append(bs, saveTestVideo(t, b, topicB, 10+i, 8))
	}
	require.NoError(t, b.deleteVideos(bs[:1])) // topic B compacts
	assert.Equal(t, "v3", saveTestVideo(t, b, topicA, 3, 8).Ref, "topic A's v2 is never given again")
}

// Ruling 11: a lookup finds only its own conversation's video, by a ref it
// holds.
func TestFindVideo_Scoping(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	own, _ := linkedTestVideo(t, b, privateChat, 10)
	linkedTestVideo(t, b, otherChat, 10)
	linkedTestVideo(t, b, otherChat, 11) // v2 exists only there

	found, err := b.findVideo(privateChat, "v1")
	require.NoError(t, err)
	assert.Equal(t, own.ID, found.ID)
	assert.Equal(t, own.Path, found.Path)
	_, err = b.findVideo(privateChat, "v2")
	assert.ErrorIs(t, err, errVideoNotFound, "another chat's ref")
	_, err = b.findVideo(privateChat, "v9")
	assert.ErrorIs(t, err, errVideoNotFound, "an unknown ref")
}

// Ruling 11: one user messaging two bots has the same chat ID with both;
// neither bot finds the other's video, each bot's first is v1, and their
// files lie under their own bot's directory.
func TestFindVideo_OtherBotSameChat(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a := videoTestBot(t)
	other := a.config
	other.ID = "other_bot"
	b, err := NewBot(context.Background(), a.db, other, a.clock, a.tgBot)
	require.NoError(t, err)
	b.noteServerTime(a.clock.Now())
	b.videoRoot, b.video = a.videoRoot, a.video
	require.NotEqual(t, a.botID, b.botID)

	va, _ := linkedTestVideo(t, a, privateChat, 10)
	vb, _ := linkedTestVideo(t, b, privateChat, 10)
	assert.Equal(t, "v1", va.Ref)
	assert.Equal(t, "v1", vb.Ref, "the count is the bot's own")
	root := storeRootOf(t, a)
	assert.True(t, strings.HasPrefix(va.Path, filepath.Join(root, strconv.FormatUint(uint64(a.botID), 10))+string(filepath.Separator)))
	assert.True(t, strings.HasPrefix(vb.Path, filepath.Join(root, strconv.FormatUint(uint64(b.botID), 10))+string(filepath.Separator)))
	assert.NotEqual(t, va.Path, vb.Path)

	foundA, err := a.findVideo(privateChat, "v1")
	require.NoError(t, err)
	assert.Equal(t, va.ID, foundA.ID)
	foundB, err := b.findVideo(privateChat, "v1")
	require.NoError(t, err)
	assert.Equal(t, vb.ID, foundB.ID, "each bot finds its own")

	saveTestVideo(t, b, privateChat, 11, 8) // b's v2, linked to nothing
	vb3, _ := linkedTestVideo(t, b, privateChat, 12)
	require.Equal(t, "v3", vb3.Ref)
	_, err = a.findVideo(privateChat, "v3")
	assert.ErrorIs(t, err, errVideoNotFound, "the other bot's ref, in the same chat")
}

// A1: a Business chat has the customer's own chat ID; two businesses can
// share a customer; each topic of a forum is a conversation of its own.
// Each conversation counts its refs and keeps its files apart, and none
// finds another's video.
func TestFindVideo_SeparateConversations(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, pair := range map[string][2]convKey{
		"a Business chat and the same user's private chat": {{businessConnectionID: "bc1", chatID: customer.ID}, {chatID: customer.ID}},
		"two Business connections with one customer":       {{businessConnectionID: "bc1", chatID: customer.ID}, {businessConnectionID: "bc2", chatID: customer.ID}},
		"two topics of one forum":                          {{chatID: -100500, threadID: 7}, {chatID: -100500, threadID: 9}},
		"a forum's topic and the chat outside topics":      {{chatID: -100500, threadID: 7}, {chatID: -100500}},
	} {
		t.Run(name, func(t *testing.T) {
			b := videoTestBot(t)
			first, _ := linkedTestVideo(t, b, pair[0], 10)
			linkedTestVideo(t, b, pair[0], 11)
			second, _ := linkedTestVideo(t, b, pair[1], 12)
			assert.Equal(t, "v1", second.Ref, "its own count")
			assert.NotEqual(t, filepath.Dir(filepath.Dir(first.Path)), filepath.Dir(filepath.Dir(second.Path)), "its own directory")

			_, err := b.findVideo(pair[1], "v2")
			assert.ErrorIs(t, err, errVideoNotFound)
			found, err := b.findVideo(pair[1], "v1")
			require.NoError(t, err)
			assert.Equal(t, second.ID, found.ID)
			found, err = b.findVideo(pair[0], "v1")
			require.NoError(t, err)
			assert.Equal(t, first.ID, found.ID)
		})
	}
}

// A2: a conversation's directory is built from integers alone, with a
// fixed-length hex digest of a Business connection's ID, never the ID
// itself, whatever it holds.
func TestVideoConvDir_IntegersAndADigest(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assert.Equal(t, "8001_0", videoConvDir(convKey{chatID: 8001}))
	assert.Equal(t, "-100500_7", videoConvDir(convKey{chatID: -100500, threadID: 7}))
	seen := map[string]bool{}
	for _, conn := range []string{"bc1", "bc2", "../../config", "a/b", `c:\x`, "\x00", strings.Repeat("z", 4096)} {
		name := videoConvDir(convKey{businessConnectionID: conn, chatID: 8001})
		require.Regexp(t, `^8001_0_[0-9a-f]{64}$`, name, "conn %q", conn)
		assert.False(t, seen[name], "one directory a connection")
		seen[name] = true
	}
	// E7: the sandbox's guard knows the store's names by these patterns:
	// every name the store gives matches them.
	for _, k := range []convKey{{chatID: 8001}, {chatID: -100500, threadID: 7}, {chatID: math.MinInt64 + 1, threadID: math.MaxInt32},
		{chatID: math.MaxInt64}, {chatID: 0}, {businessConnectionID: "bc1", chatID: 8001}} {
		assert.Regexp(t, videoConvDirPattern, videoConvDir(k), "%v", k)
	}
	for _, bot := range []uint64{1, 42, math.MaxUint64} {
		assert.Regexp(t, videoBotDirPattern, strconv.FormatUint(bot, 10))
	}
}

// Ruling 11: a ref the model gives is checked as a string before anything
// else; a hostile one finds nothing, with no database read and no file
// touched.
func TestFindVideo_HostileRefs(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	linkedTestVideo(t, b, privateChat, 10)
	b.videoRoot = filepath.Join(t.TempDir(), "never-made")
	var queries int
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:count_queries", func(*gorm.DB) { queries++ }))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:count_queries") })
	for _, ref := range []string{"../v1", "v1/../../x", "v1' OR 1=1 --", "v1' OR 1=1", "", "V1", " v1", "v1 ", "v0", "v01", "v1\x00",
		"v", "v-1", "v1.5", "v1234567890", "v１", strings.Repeat("v1", 5000)} {
		_, err := b.findVideo(privateChat, ref)
		assert.ErrorIs(t, err, errVideoNotFound, "%q", ref)
	}
	assert.Zero(t, queries, "no hostile ref reaches the database")
	_, err := os.Lstat(b.videoRoot)
	assert.True(t, errors.Is(err, fs.ErrNotExist), "nor the store")
	_, err = b.findVideo(privateChat, "v999999999")
	assert.ErrorIs(t, err, errVideoNotFound, "the largest ref is looked up")
	assert.Equal(t, 1, queries)
}

// RetentionHours after it was saved, a video expires: its lookups end.
func TestFindVideo_Expired(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	v, _ := linkedTestVideo(t, b, privateChat, 10)
	clock := b.clock.(*MockClock)
	clock.Advance(time.Duration(b.video.RetentionHours)*time.Hour - time.Minute)
	_, err := b.findVideo(privateChat, v.Ref)
	require.NoError(t, err, "a minute before it expires")
	clock.Advance(time.Minute)
	_, err = b.findVideo(privateChat, v.Ref)
	assert.ErrorIs(t, err, errVideoExpired)
}

// A5: a lookup refuses a video no live message shows: never linked, its row
// soft-deleted (a /clear leaves it to expire) or gone, or its file gone.
func TestFindVideo_RefusesDeadVideos(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	unlinked := saveTestVideo(t, b, privateChat, 9, 8)
	cleared, clearedRow := linkedTestVideo(t, b, privateChat, 10)
	gone, goneRow := linkedTestVideo(t, b, privateChat, 11)
	fileless, _ := linkedTestVideo(t, b, privateChat, 12)
	live, _ := linkedTestVideo(t, b, privateChat, 13)
	require.NoError(t, b.db.Delete(&Message{}, clearedRow.ID).Error)
	require.NoError(t, b.db.Unscoped().Delete(&Message{}, goneRow.ID).Error)
	require.NoError(t, b.db.Model(&Video{}).Where("id = ?", fileless.ID).Update("path", "").Error)

	for what, v := range map[string]Video{"never linked": unlinked, "its row soft-deleted": cleared, "its row gone": gone, "its file gone": fileless} {
		_, err := b.findVideo(privateChat, v.Ref)
		assert.ErrorIs(t, err, errVideoExpired, what)
	}
	found, err := b.findVideo(privateChat, live.Ref)
	require.NoError(t, err)
	assert.Equal(t, live.ID, found.ID)
}

// A video links only to a row of its own bot and conversation, once.
func TestLinkVideoToMessage_OwnConversationOnly(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	v := saveTestVideo(t, b, privateChat, 10, 8)
	elsewhere := b.createMessage(otherChat, customer.ID, "customer", "user", "", true)
	require.NoError(t, b.storeMessage(&elsewhere))
	assert.Error(t, b.linkVideoToMessage(v.ID, elsewhere.ID), "another conversation's row")
	assert.Error(t, b.linkVideoToMessage(v.ID, elsewhere.ID+1000), "no row")
	own := b.createMessage(privateChat, customer.ID, "customer", "user", "", true)
	require.NoError(t, b.storeMessage(&own))
	require.NoError(t, b.linkVideoToMessage(v.ID, own.ID))
	require.NoError(t, b.linkVideoToMessage(v.ID, own.ID), "linking again to the same row is no change")
	other := b.createMessage(privateChat, customer.ID, "customer", "user", "", true)
	require.NoError(t, b.storeMessage(&other))
	assert.Error(t, b.linkVideoToMessage(v.ID, other.ID), "a linked video stays with its row")
	assert.Equal(t, own.ID, videoRecord(t, b, v.ID).MessageID)
}

// Blind r3 #1 (a tripwire for J1's contract, standsForItem): a video links
// only to a row that stands for its item, by the rule the lookup and the
// sweep go by. A mixed album row whose own message, the video's item 21,
// is not among its items [20, 22] (as keptUploads would write a captioned
// video with no upload) refuses the link of 21's video, and says why;
// nothing changes. An aligned album, a single item's row (its own message
// alone, or with itself as its items) and a video with no item all link.
func TestLinkVideoToMessage_OnlyToARowThatStandsForItsItem(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	row := func(own int, items []int) Message {
		t.Helper()
		m := b.createMessage(shopChat, customer.ID, "customer", "user", "ALBUM", true)
		m.TelegramMessageID, m.TelegramMessageIDs = own, items
		for range items {
			m.ImageFileIDs = append(m.ImageFileIDs, fmt.Sprintf("f%d", len(m.ImageFileIDs)))
		}
		require.NoError(t, b.storeMessage(&m))
		return m
	}
	mixed := row(21, []int{20, 22})
	v := saveTestVideo(t, b, shopChat, 21, 8)
	var before []Message
	require.NoError(t, b.db.Unscoped().Where("id = ?", mixed.ID).Find(&before).Error)
	recBefore := videoRecord(t, b, v.ID)

	err := b.linkVideoToMessage(v.ID, mixed.ID)

	require.ErrorIs(t, err, errRowLacksItem, "the row does not stand for the video's item")
	assert.ErrorContains(t, err, "message 21")
	rec := videoRecord(t, b, v.ID)
	assert.Zero(t, rec.MessageID, "the video stays unlinked")
	assert.Equal(t, recBefore, rec, "nothing of it is written")
	var after []Message
	require.NoError(t, b.db.Unscoped().Where("id = ?", mixed.ID).Find(&after).Error)
	assert.Equal(t, before, after, "nor of the row")
	_, err = b.findVideo(shopChat, v.Ref)
	assert.ErrorIs(t, err, errVideoExpired, "an unlinked video no lookup reads, as before")

	for name, c := range map[string]struct {
		own   int
		items []int
		item  int
	}{
		"an aligned album":                 {20, []int{20, 21, 22}, 21},
		"a single item, its own message":   {21, nil, 21},
		"a single item, itself its items":  {21, []int{21}, 21},
		"a video with no item, any row":    {21, []int{20, 22}, 0},
		"an album before its own is known": {0, []int{20, 21}, 21},
	} {
		r := row(c.own, c.items)
		w := saveTestVideo(t, b, shopChat, c.item, 8)
		require.NoError(t, b.linkVideoToMessage(w.ID, r.ID), name)
		assert.Equal(t, r.ID, videoRecord(t, b, w.ID).MessageID, name)
		_, err := b.findVideo(shopChat, w.Ref)
		assert.NoError(t, err, "%s: found", name)
	}

	other := b.createMessage(otherChat, customer.ID, "customer", "user", "", true)
	require.NoError(t, b.storeMessage(&other))
	err = b.linkVideoToMessage(v.ID, other.ID)
	require.Error(t, err, "another conversation's row")
	assert.NotErrorIs(t, err, errRowLacksItem, "refused for another reason")
}

// What the store refuses: a file over maxVideoFileBytes (20 MiB), an empty
// one, a format with no extension of the allowlist's, a kind it does not
// keep (a sticker's sheet keeps no video), numbers that are not finite, or
// a bot with video off. Nothing is stored for any.
func TestSaveVideo_Refusals(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	nan := mp4Probe()
	nan.Duration = math.NaN()
	unknown := mp4Probe()
	unknown.Format = "mpegts"
	for what, call := range map[string]func() error{
		"over 20 MiB": func() error {
			_, err := b.saveVideo(privateChat, 1, "video", videoBytes(maxVideoFileBytes+1), mp4Probe())
			return err
		},
		"empty":          func() error { _, err := b.saveVideo(privateChat, 1, "video", nil, mp4Probe()); return err },
		"unknown format": func() error { _, err := b.saveVideo(privateChat, 1, "video", videoBytes(8), unknown); return err },
		"a sticker":      func() error { _, err := b.saveVideo(privateChat, 1, "sticker", videoBytes(8), mp4Probe()); return err },
		"NaN duration":   func() error { _, err := b.saveVideo(privateChat, 1, "video", videoBytes(8), nan); return err },
	} {
		assert.Error(t, call(), what)
	}
	_, err := b.saveVideo(privateChat, 1, "video", videoBytes(maxVideoFileBytes+1), mp4Probe())
	assert.ErrorIs(t, err, errVideoTooLarge)
	b.video = nil
	_, err = b.saveVideo(privateChat, 1, "video", videoBytes(8), mp4Probe())
	assert.Error(t, err, "video off")

	var n int64
	require.NoError(t, b.db.Unscoped().Model(&Video{}).Count(&n).Error)
	assert.Zero(t, n)
	entries, _ := os.ReadDir(b.videoRoot)
	assert.Empty(t, entries)

	b.video = &VideoConfig{RetentionHours: 1}
	v := saveTestVideo(t, b, privateChat, 1, maxVideoFileBytes)
	assert.Equal(t, "v1", v.Ref, "exactly 20 MiB is kept; the refused ones took no ref")
}

// linkedSizedVideo is linkedTestVideo for a video of n bytes.
func linkedSizedVideo(t *testing.T, b *Bot, k convKey, tgID, n int) Video {
	t.Helper()
	row := b.createMessage(k, customer.ID, "customer", "user", "", true)
	row.TelegramMessageID = tgID
	require.NoError(t, b.storeMessage(&row))
	v := saveTestVideo(t, b, k, tgID, n)
	require.NoError(t, b.linkVideoToMessage(v.ID, row.ID))
	v.MessageID = row.ID
	return v
}

// requireEvicted checks that v was evicted for the cap: its file gone, its
// lookup expired, its record kept, still linked, with no path.
func requireEvicted(t *testing.T, b *Bot, v Video, msgAndArgs ...any) {
	t.Helper()
	_, err := os.Lstat(filepath.Dir(v.Path))
	assert.True(t, errors.Is(err, fs.ErrNotExist), "its directory is gone %v", msgAndArgs)
	_, err = b.findVideo(v.conv(), v.Ref)
	assert.ErrorIs(t, err, errVideoExpired, msgAndArgs...)
	rec := videoRecord(t, b, v.ID)
	assert.False(t, rec.DeletedAt.Valid, msgAndArgs...)
	assert.Empty(t, rec.Path, msgAndArgs...)
	assert.Equal(t, v.MessageID, rec.MessageID, msgAndArgs...)
}

// storedVideoBytes is the size of b's videos the store holds files of.
func storedVideoBytes(t *testing.T, b *Bot) int64 {
	t.Helper()
	var n int64
	require.NoError(t, b.db.Model(&Video{}).Where("bot_id = ? AND path != ''", b.botID).Select("COALESCE(SUM(size_bytes), 0)").Scan(&n).Error)
	return n
}

// Ruling 9: the store holds at most its cap of each bot's videos, across
// its conversations. A save that would pass it evicts that bot's oldest
// videos first, and stops as soon as the new one fits: their files go and
// their lookups read expired, as at retention; their records stay, linked.
func TestSaveVideo_StoreCapEvictsOldestFirst(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	b.videoCap = 100
	v1 := linkedSizedVideo(t, b, privateChat, 10, 40)
	v2 := linkedSizedVideo(t, b, privateChat, 11, 30)
	v3 := linkedSizedVideo(t, b, otherChat, 12, 20)
	require.Equal(t, int64(90), storedVideoBytes(t, b))

	v4 := linkedSizedVideo(t, b, privateChat, 13, 35) // 125: v1 alone makes room
	requireEvicted(t, b, v1)
	for _, v := range []Video{v2, v3, v4} {
		requireVideoKept(t, b, v)
	}
	assert.Equal(t, int64(85), storedVideoBytes(t, b))

	v5 := linkedSizedVideo(t, b, otherChat, 14, 60) // 145: v2, then v3, the oldest left, across conversations
	requireEvicted(t, b, v2)
	requireEvicted(t, b, v3)
	requireVideoKept(t, b, v4)
	requireVideoKept(t, b, v5)
	assert.Equal(t, int64(95), storedVideoBytes(t, b))
	assert.Equal(t, "v3", v4.Ref, "the chat's third: v1, evicted, keeps its ref")
}

// Ruling 9: exactly the cap fits; one byte past it evicts.
func TestSaveVideo_StoreCapBoundary(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	b.videoCap = 100
	v1 := linkedSizedVideo(t, b, privateChat, 10, 60)
	v2 := linkedSizedVideo(t, b, privateChat, 11, 40)
	requireVideoKept(t, b, v1, "exactly the cap")
	requireVideoKept(t, b, v2)
	v3 := linkedSizedVideo(t, b, privateChat, 12, 1)
	requireEvicted(t, b, v1, "one byte past it")
	requireVideoKept(t, b, v2)
	requireVideoKept(t, b, v3)
}

// Ruling 9: a video larger than the cap alone is refused, and nothing is
// evicted for it; it takes no ref.
func TestSaveVideo_OverTheCapIsRefused(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	b.videoCap = 100
	v1 := linkedSizedVideo(t, b, privateChat, 10, 50)
	_, err := b.saveVideo(privateChat, 11, "video", videoBytes(101), mp4Probe())
	assert.ErrorIs(t, err, errVideoTooLarge)
	requireVideoKept(t, b, v1)
	assert.Equal(t, "v2", saveTestVideo(t, b, privateChat, 12, 100).Ref)
	requireEvicted(t, b, v1, "the cap itself fits, the others evicted")
}

// Ruling 9, A6: the cap is each bot's, and evicts only that bot's videos.
func TestSaveVideo_CapNeverEvictsAnotherBotsVideos(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a := videoTestBot(t)
	other := a.config
	other.ID = "other_bot"
	b, err := NewBot(context.Background(), a.db, other, a.clock, a.tgBot)
	require.NoError(t, err)
	b.noteServerTime(a.clock.Now())
	b.videoRoot, b.video = a.videoRoot, a.video
	a.videoCap, b.videoCap = 100, 100

	a1 := linkedSizedVideo(t, a, privateChat, 10, 90)
	b1 := linkedSizedVideo(t, b, privateChat, 10, 50)
	b1b := linkedSizedVideo(t, b, privateChat, 11, 10) // 60 of b's, 150 between them
	requireVideoKept(t, b, b1, "a bot's cap counts its own videos alone")
	requireVideoKept(t, a, a1)
	b2 := linkedSizedVideo(t, b, privateChat, 12, 45) // 105 of b's: its oldest goes
	requireEvicted(t, b, b1, "the bot's own oldest")
	requireVideoKept(t, a, a1, "never the other bot's, older as it is")
	requireVideoKept(t, b, b1b)
	requireVideoKept(t, b, b2)
}

// G1: a video's expiry, a stamp that protects it, counts from the later of
// the bot's clock and Telegram's: a host clock behind Telegram's never
// expires a video early. Its lookups end by the later clock too (E9): once
// Telegram's time is past the expiry, while the sweep, which deletes, waits
// for the earlier, the host's, to pass it as well. (Round 1 had the lookup
// go by the earlier clock, and this test pinned that: a lookup still served
// the video a minute past its expiry by Telegram's time. A refusal deletes
// nothing, so the clock that protects the video is the later one: blind #6.)
func TestSaveVideo_ExpiryCountsFromTheLaterClock(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	clock := b.clock.(*MockClock)
	b.serverTime = &serverTime{}
	b.noteServerTime(clock.Now().Add(2 * time.Hour)) // the host's clock two hours behind Telegram's
	retention := time.Duration(b.video.RetentionHours) * time.Hour
	v, _ := linkedTestVideo(t, b, privateChat, 10)
	assert.WithinDuration(t, clock.Now().Add(2*time.Hour+retention), v.ExpiresAt, time.Second)

	clock.Advance(retention - time.Minute)
	_, err := b.findVideo(privateChat, v.Ref)
	assert.NoError(t, err, "a minute before its expiry by Telegram's time, two hours before by the host's")
	clock.Advance(2 * time.Minute)
	_, err = b.findVideo(privateChat, v.Ref)
	assert.ErrorIs(t, err, errVideoExpired, "past its expiry by Telegram's time, the later clock: no lookup reads it")
	n, err := b.sweepExpiredVideos()
	require.NoError(t, err)
	assert.Zero(t, n, "the host's clock gives it two hours yet: the sweep deletes nothing")
	requireVideoKept(t, b, v)
	clock.Advance(2 * time.Hour)
	n, err = b.sweepExpiredVideos()
	require.NoError(t, err)
	assert.Equal(t, 1, n, "past it by both clocks")
	requireEvicted(t, b, v)
}

// E9 (blind #6): a lookup refuses by the later of the bot's clock and
// Telegram's, as a refusal deletes nothing: a host clock jumped past a
// video's expiry ends its lookups, though Telegram's time says it has not
// expired. The sweep deletes by the earlier clock (G1): its file stays.
func TestFindVideo_RefusesByTheLaterClock(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	clock := b.clock.(*MockClock)
	v, _ := linkedTestVideo(t, b, privateChat, 10)
	clock.Jump(time.Duration(b.video.RetentionHours)*time.Hour + time.Minute) // the host's clock alone
	_, err := b.findVideo(privateChat, v.Ref)
	assert.ErrorIs(t, err, errVideoExpired, "past its expiry by the host's clock, the later one")
	n, err := b.sweepExpiredVideos()
	require.NoError(t, err)
	assert.Zero(t, n, "Telegram's time, the earlier, says it has not expired")
	requireVideoKept(t, b, v)
}

// videoRowFrom stores a row of from's in conversation k, Telegram message
// tgID, with a video of its own linked to it.
func videoRowFrom(t *testing.T, b *Bot, k convKey, from *models.User, tgID int) (Video, Message) {
	t.Helper()
	row := b.createMessage(k, from.ID, from.Username, "user", "", true)
	row.TelegramMessageID = tgID
	require.NoError(t, b.storeMessage(&row))
	v := saveTestVideo(t, b, k, tgID, 64)
	require.NoError(t, b.linkVideoToMessage(v.ID, row.ID))
	v.MessageID = row.ID
	return v, row
}

// symlinkOrSkip makes link point to target, or skips the test where links
// cannot be made. On Windows without the privilege for a symbolic link, a
// directory's link is a junction, which needs none and is followed all the
// same.
func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	err := os.Symlink(target, link)
	if err != nil && runtime.GOOS == "windows" {
		if info, statErr := os.Stat(target); statErr == nil && info.IsDir() {
			var out []byte
			if out, err = exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
				err = fmt.Errorf("%w: %s", err, out)
			}
		}
	}
	if err != nil {
		t.Skipf("no links here: %v", err)
	}
}

// A2: a deletion never follows a link planted where a video's directory, or
// its conversation's, should be, though the link points within the store,
// as the store's root (os.Root) would let it: what it points to, another
// chat's video, stays; so does the link at the conversation's level (the
// deletion goes no further), and one at the ref's level goes itself. A link
// out of the store fares no better.
func TestDeleteVideos_NeverFollowsAPlantedLink(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, level := range []string{"conversation", "ref"} {
		for _, where := range []string{"within the store", "out of it"} {
			t.Run(level+" "+where, func(t *testing.T) {
				b := videoTestBot(t)
				v, row := linkedTestVideo(t, b, privateChat, 10)
				victim, _ := linkedTestVideo(t, b, otherChat, 10) // another chat's v1
				if where == "out of it" {
					victim.Path = filepath.Join(t.TempDir(), "v1", "video.mp4")
					require.NoError(t, os.MkdirAll(filepath.Dir(victim.Path), 0o700))
					require.NoError(t, os.WriteFile(victim.Path, videoBytes(int(victim.SizeBytes)), 0o600))
				}
				dir, target := filepath.Dir(v.Path), filepath.Dir(victim.Path) // the refs'
				if level == "conversation" {
					dir, target = filepath.Dir(dir), filepath.Dir(target)
				}
				require.NoError(t, os.RemoveAll(dir))
				symlinkOrSkip(t, target, dir)

				err := b.deleteVideosForMessage(row.ID)
				if level == "conversation" {
					assert.ErrorIs(t, err, errVideoPathRefused)
					_, lerr := os.Lstat(dir)
					assert.NoError(t, lerr, "the link stays")
				} else {
					assert.NoError(t, err)
					_, lerr := os.Lstat(dir)
					assert.True(t, errors.Is(lerr, fs.ErrNotExist), "the link itself goes")
				}
				data, err := os.ReadFile(victim.Path)
				require.NoError(t, err, "what it pointed to stays")
				assert.Len(t, data, int(victim.SizeBytes))
				assert.True(t, videoRecord(t, b, v.ID).DeletedAt.Valid, "the record goes all the same")
			})
		}
	}
}

// A2: no save follows a link planted at a conversation's directory either,
// into another chat's directory of the store or out of it.
func TestSaveVideo_NeverFollowsAPlantedLink(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, where := range []string{"within the store", "out of it"} {
		t.Run(where, func(t *testing.T) {
			b := videoTestBot(t)
			v := saveTestVideo(t, b, privateChat, 10, 8)
			conv := filepath.Dir(filepath.Dir(v.Path))
			elsewhere := filepath.Dir(filepath.Dir(saveTestVideo(t, b, otherChat, 10, 8).Path)) // holds its v1
			if where == "out of it" {
				elsewhere = t.TempDir()
			}
			before, err := os.ReadDir(elsewhere)
			require.NoError(t, err)
			require.NoError(t, os.RemoveAll(conv))
			symlinkOrSkip(t, elsewhere, conv)
			_, err = b.saveVideo(privateChat, 11, "video", videoBytes(8), mp4Probe())
			assert.ErrorIs(t, err, errVideoPathRefused)
			after, err := os.ReadDir(elsewhere)
			require.NoError(t, err)
			assert.Equal(t, len(before), len(after), "nothing was made where the link points")
		})
	}
}

// A4: a video's directory that cannot be removed (on Windows, a file
// ffmpeg holds open) fails nothing that deleted its message: the row goes
// as before, the record is a tombstone, and the error is reported for the
// sweep's retry.
func TestDeleteVideos_AFileThatStaysFailsNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	stuck := errors.New("the file is in use")
	prev := videoRemoveAll
	videoRemoveAll = func(*os.Root, string) error { return stuck }
	t.Cleanup(func() { videoRemoveAll = prev })
	logged := captureErrors(t)
	v, row := linkedTestVideo(t, b, privateChat, 10)

	_, err := b.hardDeleteScope(context.Background(), clearReach{through: row.ID}, "id = ?", row.ID)
	require.NoError(t, err, "the row's deletion does not fail")
	stored, _ := rowExists(t, b, row.ID)
	assert.False(t, stored, "the row is gone for good")
	assert.True(t, videoRecord(t, b, v.ID).DeletedAt.Valid)
	_, err = os.Stat(v.Path)
	assert.NoError(t, err, "the file stayed")
	assert.Contains(t, logged.String(), "left to the sweep")
	assert.NotContains(t, logged.String(), "video.mp4\"", "no file name of the user's is logged")
}

// E8 (scoped m3, MS2): a row deleted for good whose upload's Files API
// delete fails is kept, blank, for the cleanup job (keepForFileCleanup);
// its video goes at once all the same, with the rows deleted outright.
func TestClearHard_ARowKeptForItsUploadsTakesItsVideo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub := businessVideoBot(t)
	stub.failDeletes = true
	_ = captureErrors(t)
	_ = captureInfo(t)
	row := b.createMessage(privateChat, customer.ID, "customer", "user", "", true)
	row.TelegramMessageID, row.ImageFileIDs = 10, []string{"file_sheet"}
	require.NoError(t, b.storeMessage(&row))
	v := saveTestVideo(t, b, privateChat, 10, 16)
	require.NoError(t, b.linkVideoToMessage(v.ID, row.ID))
	other, otherRow := linkedTestVideo(t, b, privateChat, 11) // no upload: deleted outright

	_, err := b.hardDeleteScope(context.Background(), clearReach{through: otherRow.ID}, "id IN ?", []uint{row.ID, otherRow.ID})
	require.NoError(t, err)

	stored, live := rowExists(t, b, row.ID)
	require.True(t, stored && !live, "the row is kept, deleted, for its upload")
	requireVideoGone(t, b, v, "a kept row's video")
	stored, _ = rowExists(t, b, otherRow.ID)
	require.False(t, stored)
	requireVideoGone(t, b, other)
}

// A3: /clear_hard deletes the videos of the rows it deletes, in every form:
// a private chat's own (the whole conversation), a group member's own
// messages, an admin's whole group, an admin's /clear_hard <user> (every
// chat) and /clear_hard <user> <chat>. A plain /clear leaves them to
// expire, out of every lookup (A5).
func TestClearHard_DeletesLinkedVideos(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	group := chatKey(groupChatID)
	for name, tc := range map[string]struct {
		at      convKey
		from    *models.User
		command func(admin *models.User) *models.Update
	}{
		"a private chat's own": {privateChat, customer, func(*models.User) *models.Update {
			return privateCommand(customer, 900, "/clear_hard")
		}},
		"a member's own in a group": {group, mallory, func(*models.User) *models.Update {
			return commandUpdate(groupChatID, 900, mallory, "/clear_hard")
		}},
		"an admin's whole group": {group, mallory, func(admin *models.User) *models.Update {
			return commandUpdate(groupChatID, 900, admin, "/clear_hard")
		}},
		"an admin's, of a user in every chat": {group, mallory, func(admin *models.User) *models.Update {
			return privateCommand(admin, 900, fmt.Sprintf("/clear_hard %d", mallory.ID))
		}},
		"an admin's, of a user in a chat": {group, mallory, func(admin *models.User) *models.Update {
			return privateCommand(admin, 900, fmt.Sprintf("/clear_hard %d %d", mallory.ID, groupChatID))
		}},
		"an admin's, of a user's private chat": {privateChat, customer, func(admin *models.User) *models.Update {
			return privateCommand(admin, 900, fmt.Sprintf("/clear_hard %d", customer.ID))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			b := videoTestBot(t)
			recordSends(b.tgBot.(*MockTelegramClient))
			admin := createUserWithRole(t, b, 203, "moderator", "admin")
			createUserWithRole(t, b, tc.from.ID, tc.from.Username, "user")
			v, row := videoRowFrom(t, b, tc.at, tc.from, 10)
			kept, keptRow := videoRowFrom(t, b, otherChat, alice, 11) // another chat's, another user's

			b.handleUpdate(context.Background(), nil, tc.command(admin))

			stored, _ := rowExists(t, b, row.ID)
			require.False(t, stored, "the row is gone for good")
			requireVideoGone(t, b, v)
			_, err := b.findVideo(tc.at, v.Ref)
			assert.ErrorIs(t, err, errVideoExpired, "its ref reads as gone, never as another video")
			requireVideoKept(t, b, kept)
			stored, _ = rowExists(t, b, keptRow.ID)
			assert.True(t, stored)
		})
	}

	t.Run("/clear leaves them to expire", func(t *testing.T) {
		b := videoTestBot(t)
		recordSends(b.tgBot.(*MockTelegramClient))
		v, _ := videoRowFrom(t, b, privateChat, customer, 10)
		b.handleUpdate(context.Background(), nil, privateCommand(customer, 900, "/clear"))
		requireVideoKept(t, b, v)
		_, err := b.findVideo(privateChat, v.Ref)
		assert.ErrorIs(t, err, errVideoExpired, "no lookup reads it")
	})
}

// businessVideoBot is videoTestBot with an Anthropic stand-in, for the
// Files API deletes a deletion makes, serving Business chat shopChat.
func businessVideoBot(t *testing.T) (*Bot, *anthropicStub) {
	t.Helper()
	stub := newAnthropicStub(t)
	b := videoTestBot(t)
	useAnthropicStub(b, stub)
	liftFilesPace(b)
	return b, stub
}

// albumWithVideos stores, in conversation k, an album row of the items ids
// (the caption on the first), each item an upload and a video of its own,
// linked to the row; it returns the row and the items' videos by id.
func albumWithVideos(t *testing.T, b *Bot, k convKey, ids ...int) (Message, map[int]Video) {
	t.Helper()
	row := b.createMessage(k, customer.ID, "customer", "user", "ALBUM", true)
	row.TelegramMessageID = ids[0]
	for _, id := range ids {
		row.ImageFileIDs = append(row.ImageFileIDs, "file_sheet_"+strconv.Itoa(id))
		row.TelegramMessageIDs = append(row.TelegramMessageIDs, id)
	}
	require.NoError(t, b.storeMessage(&row))
	videos := make(map[int]Video, len(ids))
	for _, id := range ids {
		v := saveTestVideo(t, b, k, id, 16)
		require.NoError(t, b.linkVideoToMessage(v.ID, row.ID))
		v.MessageID = row.ID
		videos[id] = v
	}
	return row, videos
}

// A3: a Business deletion deletes its messages' videos for good with their
// rows; the other messages' stay.
func TestDeleted_ABusinessDeletionTakesItsVideos(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	gone, goneRow := videoRowFrom(t, b, shopChat, customer, 10)
	kept, _ := videoRowFrom(t, b, shopChat, customer, 11)
	private, _ := videoRowFrom(t, b, privateChat, customer, 10) // the same ID in the customer's private chat

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10))

	stored, _ := rowExists(t, b, goneRow.ID)
	require.False(t, stored)
	requireVideoGone(t, b, gone)
	requireVideoKept(t, b, kept)
	requireVideoKept(t, b, private, "another conversation's message of the same ID")
}

// A3: a deletion of some items of an album trims its row, and deletes
// exactly those items' videos, by their messages; one of an item whose
// video is not linked yet (being prepared) goes too. The last item's
// deletion takes the row, and the last video.
func TestDeleted_AnAlbumTrimTakesOnlyTheTrimmedItemsVideos(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	row, videos := albumWithVideos(t, b, shopChat, 20, 21, 22)
	inFlight := saveTestVideo(t, b, shopChat, 23, 16) // an item's, not linked yet

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21, 23))

	trimmed := albumRow(t, b, row.ID)
	require.Equal(t, []int{20, 22}, trimmed.TelegramMessageIDs, "the album is trimmed, not deleted")
	requireVideoGone(t, b, videos[21])
	requireVideoGone(t, b, inFlight)
	requireVideoKept(t, b, videos[20])
	requireVideoKept(t, b, videos[22])

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20, 22))
	assert.Zero(t, albumRow(t, b, row.ID).ID)
	requireVideoGone(t, b, videos[20])
	requireVideoGone(t, b, videos[22])
}

// A3: an album's trim that fails is owed (M2); the deleted item's video
// goes at once all the same, and the trim, paid, leaves the others.
func TestDeleted_AFailedTrimStillTakesTheItemsVideo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	row, videos := albumWithVideos(t, b, shopChat, 20, 21, 22)
	failing := true
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:fail_trim", func(db *gorm.DB) {
		if failing && db.Statement.Table == "messages" {
			_ = db.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:fail_trim") })

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
	require.Equal(t, []int{20, 21, 22}, albumRow(t, b, row.ID).TelegramMessageIDs, "the trim failed")
	requireVideoGone(t, b, videos[21])

	failing = false
	b.payDebts()
	assert.Equal(t, []int{20, 22}, albumRow(t, b, row.ID).TelegramMessageIDs, "the owed trim is paid")
	requireVideoKept(t, b, videos[20])
	requireVideoKept(t, b, videos[22])
}

// E2 (scoped F2/SA1, blind #1/P1, P1b): an album trimmed of an item, while
// the deletion's delete of that item's video failed, leaves the video
// linked to the album's row, which stays live: no lookup reads it from
// then on, as its row no longer stands for its item, and the sweep deletes
// it for good. Its album's other items' videos stay, and are found. So for
// its captioned item (blind r2 #1, P1), which the trim leaves the row's own
// message while it drops its caption and its photo (cutRow): the row names
// items, and goes by them alone (standsForItem).
func TestDeleted_ATrimmedItemsVideoWhoseDeleteFailedIsNeitherFoundNorKept(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, gone := range []int{21, 20} { // an item; the captioned one, the row's own message
		for _, how := range []string{"its read failed", "its tombstone and its removal failed"} {
			t.Run(fmt.Sprintf("item %d, %s", gone, how), func(t *testing.T) {
				trimmedItemsVideo(t, gone, how)
			})
		}
	}
}

// trimmedItemsVideo is TestDeleted_ATrimmedItemsVideoWhoseDeleteFailedIsNeitherFoundNorKept
// for item gone of an album of 20 (its caption), 21 and 22, the delete of
// its video failing as how says.
func trimmedItemsVideo(t *testing.T, gone int, how string) {
	t.Helper()
	b, _ := businessVideoBot(t)
	_ = captureErrors(t)
	_ = captureInfo(t)
	row, videos := albumWithVideos(t, b, shopChat, 20, 21, 22)
	var failing atomic.Bool
	if how == "its read failed" {
		require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:fail_videos_q", func(db *gorm.DB) {
			if failing.Load() && db.Statement.Table == "videos" {
				_ = db.AddError(errors.New("database is locked"))
			}
		}))
		t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:fail_videos_q") })
	} else {
		require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:fail_videos_u", func(db *gorm.DB) {
			if failing.Load() && db.Statement.Table == "videos" {
				_ = db.AddError(errors.New("disk I/O error"))
			}
		}))
		t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:fail_videos_u") })
		prev := videoRemoveAll
		t.Cleanup(func() { videoRemoveAll = prev })
		videoRemoveAll = func(dir *os.Root, name string) error {
			if failing.Load() {
				return errors.New("the file is in use")
			}
			return prev(dir, name)
		}
	}

	failing.Store(true)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, gone))
	failing.Store(false)
	left := slices.DeleteFunc([]int{20, 21, 22}, func(id int) bool { return id == gone })
	trimmed := albumRow(t, b, row.ID)
	require.Equal(t, left, trimmed.TelegramMessageIDs, "the trim went through")
	if gone == 20 {
		require.Empty(t, trimmed.Text, "the caption went with its photo")
	}
	_, err := os.Stat(videos[gone].Path)
	require.NoError(t, err, "the item's video stayed")

	_, err = b.findVideo(shopChat, videos[gone].Ref)
	assert.ErrorIs(t, err, errVideoExpired, "its row no longer stands for its item")
	b.payDebts()
	b.sweepVideos()
	requireVideoGone(t, b, videos[gone], "the sweep deletes it")
	for _, id := range left {
		requireVideoKept(t, b, videos[id])
		found, err := b.findVideo(shopChat, videos[id].Ref)
		require.NoError(t, err, "item %d stands", id)
		assert.Equal(t, videos[id].ID, found.ID)
	}
}

// E2: whether a video's row still stands for its item, Telegram message 21,
// by the row's items (telegram_message_ids: NULL, JSON null or an empty
// array for none) when it names any, and by its own message
// (telegram_message_id, NULL on old rows) only when it names none (blind
// r2 #1): it does when they name 21; it does not when they name other
// messages alone (no lookup reads the video, and the sweep deletes it),
// its own message 21 among them once its items do not (an album trimmed
// of its captioned item); a row that names no message tells nothing, nor
// does a video with no item (0), and the video stays.
func TestFindVideo_ARowThatNoLongerNamesItsItem(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name        string
		column, ids string // SQL
		item        int
		stands      bool
	}{
		{"its own message, no items (NULL)", "21", "NULL", 21, true},
		{"its own message, no items (null)", "21", "'null'", 21, true},
		{"its own message, no items ([])", "21", "'[]'", 21, true},
		{"among its items", "20", "'[20,21,22]'", 21, true},
		{"among its items, no message of its own", "0", "'[21]'", 21, true},
		{"among its items, its own message NULL", "NULL", "'[21]'", 21, true},
		{"trimmed out of its items", "20", "'[20,22]'", 21, false},
		{"another message of its own, no items", "20", "NULL", 21, false},
		{"another message of its own, items JSON null", "20", "'null'", 21, false},
		{"other items alone", "0", "'[20]'", 21, false},
		{"no message at all (NULL, NULL)", "NULL", "NULL", 21, true},
		{"no message at all (0, null)", "0", "'null'", 21, true},
		{"no message at all (0, [])", "0", "'[]'", 21, true},
		{"a video with no item", "20", "'[20,22]'", 0, true},
		// blind r2 #1: a row's items name every message it stands for, its
		// own among them; once they leave out its own, it does not.
		{"its own message, trimmed out of its items", "21", "'[20,22]'", 21, false},
		{"its own message, other items alone", "21", "'[22]'", 21, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, _ := businessVideoBot(t)
			_ = captureInfo(t)
			row := b.createMessage(shopChat, customer.ID, "customer", "user", "ALBUM", true)
			row.TelegramMessageID = 21
			require.NoError(t, b.storeMessage(&row))
			v := saveTestVideo(t, b, shopChat, c.item, 16)
			// Linked while the row stands for it (the link refuses a row
			// that does not, blind r3 #1), then the row takes the shape.
			require.NoError(t, b.linkVideoToMessage(v.ID, row.ID))
			v.MessageID = row.ID
			require.NoError(t, b.db.Exec("UPDATE messages SET telegram_message_id = "+c.column+", telegram_message_ids = "+c.ids+" WHERE id = ?", row.ID).Error)

			_, err := b.findVideo(shopChat, v.Ref)
			b.sweepGoneVideos()
			if c.stands {
				assert.NoError(t, err, "found")
				requireVideoKept(t, b, v, "kept")
			} else {
				assert.ErrorIs(t, err, errVideoExpired, "not found")
				requireVideoGone(t, b, v, "deleted by the sweep")
			}
		})
	}
}

// Scoped r2 SE2b (r3 mutant SR3M3): a row whose items column holds what
// no writer writes (malformed JSON, a blob, strings, an object, a bare
// number, nested lists, empty text, JSON null) breaks neither the sweep
// nor a lookup: the SQL reads such a column as no items only once
// json_valid passes it (rowItemsJSON), so the sweep's statement raises no
// JSON error, and the control beside them, a row that no longer names its
// video's item, is deleted by that same statement. No lookup panics, and
// a video a lookup serves the sweep keeps: only the blob holding [21]
// stands, in Go and in SQL alike; every other shape fails the lookup.
func TestFindVideo_OddItemColumnsNeitherBreakTheSweepNorTheLookup(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	errs := captureErrors(t)
	type odd struct {
		val    any
		stands bool
		v      Video
	}
	odds := []*odd{{val: "[21,"}, {val: []byte("[21]"), stands: true}, {val: []byte{0x00, 0xff, 0x13}}, {val: `["21"]`}, {val: `{"a":21}`},
		{val: "21"}, {val: "[[21]]"}, {val: ""}, {val: "null"}}
	for i, o := range odds {
		k := convKey{businessConnectionID: "bc1", chatID: int64(9100 + i)}
		row := b.createMessage(k, customer.ID, "customer", "user", "ALBUM", true)
		row.TelegramMessageID, row.TelegramMessageIDs = 20, []int{20, 21}
		require.NoError(t, b.storeMessage(&row))
		o.v = saveTestVideo(t, b, k, 21, 8)
		require.NoError(t, b.linkVideoToMessage(o.v.ID, row.ID)) // while the row stands for it
		require.NoError(t, b.db.Exec("UPDATE messages SET telegram_message_ids = ? WHERE id = ?", o.val, row.ID).Error)
	}
	ctrl := convKey{businessConnectionID: "bc1", chatID: 9199}
	crow := b.createMessage(ctrl, customer.ID, "customer", "user", "ALBUM", true)
	crow.TelegramMessageID, crow.TelegramMessageIDs = 20, []int{20, 21, 22}
	require.NoError(t, b.storeMessage(&crow))
	cv := saveTestVideo(t, b, ctrl, 21, 8)
	require.NoError(t, b.linkVideoToMessage(cv.ID, crow.ID))
	require.NoError(t, b.db.Exec("UPDATE messages SET telegram_message_ids = '[20,22]' WHERE id = ?", crow.ID).Error) // item 21 trimmed out

	for _, o := range odds {
		assert.NotPanics(t, func() {
			_, err := b.findVideo(o.v.conv(), o.v.Ref)
			assert.Equal(t, o.stands, err == nil, "%q: served %v (%v)", o.val, err == nil, err)
		})
	}
	b.sweepGoneVideos()

	assert.NotContains(t, errs.String(), "malformed JSON", "no JSON error from the sweep")
	assert.NotContains(t, errs.String(), "JSON cannot hold BLOB")
	assert.NotContains(t, errs.String(), "video sweep: reading the videos")
	requireVideoGone(t, b, cv, "the control is deleted by the same statement")
	for _, o := range odds {
		if o.stands {
			requireVideoKept(t, b, o.v, "%q: the sweep keeps a video the lookup serves", o.val)
		}
	}
}

// Scoped r2 m-1, pinned (accepted by the user: video Task 6's decision 2;
// its album case end to end is album_m1_test.go's). A sheet's strip,
// its upload found gone (markFilesPendingCleanup) or expiring
// (forgetExpiredUploads), takes its item's message out of the album's row
// with it (withoutImages keeps them aligned), though nothing deleted that
// message: the row no longer names the item, so no lookup reads its video
// and the sweep deletes it (E2). So for the captioned item under blind r2
// #1's rule, the row keeping it as its own message and its caption: a row
// that names items goes by them alone (standsForItem). Every sheet
// stripped, the row names no items, and its own message, the captioned
// item, decides again: that video stays, the others go.
func TestVideos_AStrippedSheetTakesItsItemsVideo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name       string
		dead       []int // the sheets found gone; nil: every upload of the row expiring
		items      []int // the row's items after
		gone, kept []int // the items whose videos go, and stay
	}{
		{"an item's sheet found gone", []int{21}, []int{20, 22}, []int{21}, []int{20, 22}},
		{"the captioned item's sheet found gone", []int{20}, []int{21, 22}, []int{20}, []int{21, 22}},
		{"every upload of the row expiring", nil, nil, []int{21, 22}, []int{20}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, _ := businessVideoBot(t)
			_ = captureInfo(t)
			_ = captureErrors(t)
			row, videos := albumWithVideos(t, b, shopChat, 20, 21, 22) // the caption on 20
			if c.dead != nil {
				var dead []string
				for _, id := range c.dead {
					dead = append(dead, "file_sheet_"+strconv.Itoa(id))
				}
				n, err := b.markFilesPendingCleanup(context.Background(), shopChat, dead)
				require.NoError(t, err)
				require.Equal(t, 1, n)
			} else {
				at := wallUTC(b.clock.Now().Add(uploadExpiryMargin / 2))
				require.NoError(t, b.db.Model(&Message{}).Where("id = ?", row.ID).Update("uploads_expire_at", at).Error)
				stored := albumRow(t, b, row.ID)
				stored.UploadsExpireAt = &at
				b.forgetExpiredUploads([]Message{stored})
			}
			now := albumRow(t, b, row.ID)
			require.Equal(t, c.items, now.TelegramMessageIDs, "the strip takes its items out with their sheets")
			require.Equal(t, 20, now.TelegramMessageID, "the row keeps its own message")
			require.Equal(t, "ALBUM", now.Text, "and its caption: nothing deleted a message")

			b.noteServerTime(b.clock.Now())
			for _, id := range c.gone {
				_, err := b.findVideo(shopChat, videos[id].Ref)
				assert.ErrorIs(t, err, errVideoExpired, "item %d: its row no longer names it", id)
			}
			b.sweepVideos()
			for _, id := range c.gone {
				requireVideoGone(t, b, videos[id], fmt.Sprintf("item %d", id))
			}
			for _, id := range c.kept {
				requireVideoKept(t, b, videos[id], "item %d", id)
				_, err := b.findVideo(shopChat, videos[id].Ref)
				assert.NoError(t, err, "item %d stands", id)
			}
		})
	}
}

// Scoped r3 I-1 (SX1, for videos): a Business deletion's trim of item 21,
// its video's delete failing, that lands between the dead-upload strip's
// read and its write is never undone (the strip's compare-and-set): item
// 21 stays out of the row, so no lookup reads its video and the sweep
// deletes it (E2). The strip of sheet 22 still lands, and takes its item's
// video (m-1, as TestVideos_AStrippedSheetTakesItsItemsVideo pins).
func TestVideos_AStripRacingATrimLeavesTheTrimmedItemsVideoGone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	row, videos := albumWithVideos(t, b, shopChat, 20, 21, 22) // the caption on 20
	var failing atomic.Bool
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:fail_videos_read", func(db *gorm.DB) {
		if failing.Load() && db.Statement.Table == "videos" {
			_ = db.AddError(errors.New("database is locked")) // the trim's delete of its item's video fails
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:fail_videos_read") })
	fired := afterStripRead(t, b, func() {
		failing.Store(true)
		defer failing.Store(false)
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21)) // the customer deletes item 21, meanwhile
	})

	_, err := b.markFilesPendingCleanup(context.Background(), shopChat, []string{"file_sheet_22"})

	require.NoError(t, err)
	require.True(t, fired.Load(), "the trim landed between the strip's read and its write")
	requireVideoKept(t, b, videos[21], "the trim's delete of it failed")
	left := albumRow(t, b, row.ID)
	assert.Equal(t, []int{20}, left.TelegramMessageIDs, "item 21 stays out of the row, and sheet 22's item goes")
	assert.Equal(t, []string{"file_sheet_20"}, left.ImageFileIDs)
	b.noteServerTime(b.clock.Now())
	_, err = b.findVideo(shopChat, videos[21].Ref)
	assert.ErrorIs(t, err, errVideoExpired, "no lookup reads the trimmed item's video")
	b.sweepVideos()
	requireVideoGone(t, b, videos[21], "the sweep deletes the trimmed item's video")
	requireVideoGone(t, b, videos[22], "and sheet 22's item's (m-1)")
	requireVideoKept(t, b, videos[20], "the captioned item's stays")
	_, err = b.findVideo(shopChat, videos[20].Ref)
	assert.NoError(t, err)
}

// storedItemVideos is how many of conversation k's video records of b's,
// tombstones aside, came in Telegram message item.
func storedItemVideos(t *testing.T, b *Bot, k convKey, item int) int64 {
	t.Helper()
	scope, args := b.videoScope(k)
	var n int64
	require.NoError(t, b.db.Model(&Video{}).Where(scope, args...).Where("telegram_message_id = ?", item).Count(&n).Error)
	return n
}

// requireNoVideoDirLeft checks that conversation k's directory of b's in
// the store holds no video's directory but those of keep.
func requireNoVideoDirLeft(t *testing.T, b *Bot, k convKey, keep ...Video) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(storeRootOf(t, b), strconv.FormatUint(uint64(b.botID), 10), videoConvDir(k)))
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	require.NoError(t, err)
	var left, want []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	for _, v := range keep {
		want = append(want, v.Ref)
	}
	assert.ElementsMatch(t, want, left, "no other video's directory is left")
}

// E2 (scoped SA2, blind P8, P8b): a video of an album item whose deletion
// is being applied, its tombstone laid and its drop of the item's videos
// held before it reads the store, is refused once its record is stored:
// the save drops the video and its record, and returns an error wrapping
// errItemDeleted (an errPhotoCleared), so there is nothing to link or look
// up. The deletion lays its tombstones before its drop reads the store, and
// the save stores its record before it looks at them, so one of the two
// sees the other: here the save sees the tombstone, the drop finds nothing.
// A video of the album's item that stands is saved as before.
func TestSaveVideo_AnItemDeletedAsItsVideoIsSavedIsRefused(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	oneConnection(t, b) // the deletion runs on a goroutine of its own
	_ = captureInfo(t)
	row := b.createMessage(shopChat, customer.ID, "customer", "user", "ALBUM", true)
	row.TelegramMessageID, row.TelegramMessageIDs = 20, []int{20, 21, 22}
	row.ImageFileIDs = []string{"file_sheet_20", "file_sheet_21", "file_sheet_22"}
	require.NoError(t, b.storeMessage(&row))

	reached, release := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	armed.Store(true)
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:hold_the_drop", func(db *gorm.DB) {
		if db.Statement.Table == "videos" && armed.CompareAndSwap(true, false) {
			close(reached) // the deletion's first read of the store: its drop of the items' videos
			<-release
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:hold_the_drop") })
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
	}()
	<-reached
	require.True(t, b.buried(shopChat, 21), "the deletion's tombstone is laid before its drop reads the store")

	_, err := b.saveVideo(shopChat, 21, "video", videoBytes(16), mp4Probe())
	close(release)
	<-done

	require.ErrorIs(t, err, errItemDeleted)
	assert.ErrorIs(t, err, errPhotoCleared)
	assert.Zero(t, storedItemVideos(t, b, shopChat, 21), "its record is dropped")
	requireNoVideoDirLeft(t, b, shopChat)
	assert.Equal(t, []int{20, 22}, albumRow(t, b, row.ID).TelegramMessageIDs, "the deletion went through")

	kept := saveTestVideo(t, b, shopChat, 22, 16) // an item that stands
	require.NoError(t, b.linkVideoToMessage(kept.ID, row.ID))
	found, err := b.findVideo(shopChat, kept.Ref)
	require.NoError(t, err)
	assert.Equal(t, kept.ID, found.ID)
}

// E2: either order of a video's save and its item's deletion ends with the
// video refused and nothing of it left. Each case holds the save at a step
// of its own (on videoRefMu, in reserveVideo) while the deletion runs up to
// its drop's read of the store, then lets both finish:
//   - held before its record is stored (as P8b, a download outlasting the
//     deletion): the drop finds nothing, and the save, looking once its
//     record is stored, sees the tombstone;
//   - held once its record is stored: the drop reads and deletes the
//     record, and the save, looking all the same, sees the tombstone too.
func TestSaveVideo_AVideoAndItsItemsDeletionInEitherOrder(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name     string
		register func(*gorm.DB, func(*gorm.DB)) error
		mine     func(*gorm.DB) bool
	}{
		{"the drop reads the store before the record is stored",
			func(db *gorm.DB, f func(*gorm.DB)) error {
				return db.Callback().Row().Before("gorm:row").Register("test:hold_the_save", f)
			},
			func(db *gorm.DB) bool { // the save's read of the conversation's highest ref (a Scan: a row callback)
				return slices.ContainsFunc(db.Statement.Selects, func(s string) bool { return strings.Contains(s, "MAX(") })
			}},
		{"the record is stored before the drop reads the store",
			func(db *gorm.DB, f func(*gorm.DB)) error {
				return db.Callback().Create().After("gorm:commit_or_rollback_transaction").Register("test:hold_the_save", f)
			},
			func(*gorm.DB) bool { return true }},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, _ := businessVideoBot(t)
			oneConnection(t, b)
			_ = captureInfo(t)
			row := b.createMessage(shopChat, customer.ID, "customer", "user", "ALBUM", true)
			row.TelegramMessageID, row.TelegramMessageIDs = 20, []int{20, 21, 22}
			row.ImageFileIDs = []string{"file_sheet_20", "file_sheet_21", "file_sheet_22"}
			require.NoError(t, b.storeMessage(&row))

			saveHeld, releaseSave, dropRead := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var holdSave, watchDrop atomic.Bool
			holdSave.Store(true)
			require.NoError(t, c.register(b.db, func(db *gorm.DB) {
				if db.Statement.Table == "videos" && c.mine(db) && holdSave.CompareAndSwap(true, false) {
					close(saveHeld)
					<-releaseSave
				}
			}))
			require.NoError(t, b.db.Callback().Query().After("gorm:query").Register("test:the_drops_read", func(db *gorm.DB) {
				if db.Statement.Table == "videos" && len(db.Statement.Selects) == 0 && watchDrop.CompareAndSwap(true, false) {
					close(dropRead)
				}
			}))
			t.Cleanup(func() {
				_ = b.db.Callback().Row().Remove("test:hold_the_save")
				_ = b.db.Callback().Create().Remove("test:hold_the_save")
				_ = b.db.Callback().Query().Remove("test:the_drops_read")
			})

			saved := make(chan error, 1)
			go func() {
				_, err := b.saveVideo(shopChat, 21, "video", videoBytes(16), mp4Probe())
				saved <- err
			}()
			<-saveHeld
			watchDrop.Store(true)
			deleted := make(chan struct{})
			go func() {
				defer close(deleted)
				b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
			}()
			<-dropRead
			close(releaseSave)
			err := <-saved
			<-deleted

			require.ErrorIs(t, err, errItemDeleted)
			assert.Zero(t, storedItemVideos(t, b, shopChat, 21), "nothing of it is left")
			requireNoVideoDirLeft(t, b, shopChat)
			assert.Equal(t, []int{20, 22}, albumRow(t, b, row.ID).TelegramMessageIDs)
		})
	}
}

// HC2-44: a deletion that lands once the video's record is stored and its
// directory made, just before its file is written, removes that directory
// (the record read by its drop), and the write fails: on Windows the
// directory, which the save holds open, is pending deletion ("Access is
// denied"), on Linux it is gone. The save looks again all the same, so
// its error is the deletion's (errItemDeleted), not a failed write's alone
// (the write's failure is carried with it: R2-3, blind F5), and nothing of
// the video is left: no record, no directory. The second case of
// TestSaveVideo_AVideoAndItsItemsDeletionInEitherOrder met this by chance,
// about once in 100 runs on Windows; the seam makes it happen every time.
func TestSaveVideo_ADeletionJustBeforeItsFileIsWrittenIsTheDeletions(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	row := b.createMessage(shopChat, customer.ID, "customer", "user", "ALBUM", true)
	row.TelegramMessageID, row.TelegramMessageIDs = 20, []int{20, 21, 22}
	row.ImageFileIDs = []string{"file_sheet_20", "file_sheet_21", "file_sheet_22"}
	require.NoError(t, b.storeMessage(&row))

	write := writeStoredVideo
	t.Cleanup(func() { writeStoredVideo = write })
	var landed atomic.Bool
	var wrote error
	writeStoredVideo = func(dir *os.Root, name string, data []byte) error {
		if landed.CompareAndSwap(false, true) {
			require.Equal(t, int64(1), storedItemVideos(t, b, shopChat, 21), "the record is stored")
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
			require.Zero(t, storedItemVideos(t, b, shopChat, 21), "the deletion's drop read the record and took it")
		}
		wrote = write(dir, name, data)
		return wrote
	}

	_, err := b.saveVideo(shopChat, 21, "video", videoBytes(16), mp4Probe())

	require.True(t, landed.Load(), "the deletion landed before the write")
	require.Error(t, wrote, "the write into the removed directory fails")
	t.Logf("the write's error: %v", wrote)
	require.ErrorIs(t, err, errItemDeleted)
	assert.ErrorIs(t, err, wrote, "R2-3: the write's failure is carried with the deletion")
	assert.Zero(t, storedItemVideos(t, b, shopChat, 21), "no record is left")
	var recorded []Video
	require.NoError(t, b.db.Unscoped().Where("bot_id = ? AND path != ''", b.botID).Find(&recorded).Error)
	assert.Empty(t, recorded, "no record with a path, tombstones counted")
	requireNoVideoDirLeft(t, b, shopChat)
	assert.Equal(t, []int{20, 22}, albumRow(t, b, row.ID).TelegramMessageIDs, "the deletion went through")
}

// HC2-42: a store's root that is not, as it is opened, the directory the
// store resolved and checked (one put in its place between the check and
// the open: here openVideoStoreRoot opens another directory) is refused
// (errVideoStoreChanged), and the store does as with one that will not
// open: a save fails, writing into neither directory and storing no
// record, and the sweep logs it once, with the bot's prefix, and leaves
// the store to the next.
func TestSaveVideo_AStoreRootSwappedAsItIsOpenedIsRefused(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	errs := captureErrors(t)
	resolved := storeRootOf(t, b)
	other := t.TempDir()
	open := openVideoStoreRoot
	t.Cleanup(func() { openVideoStoreRoot = open })
	var opens atomic.Int32
	openVideoStoreRoot = func(string) (*os.Root, error) {
		opens.Add(1)
		return os.OpenRoot(other)
	}

	root, _, err := b.openVideoStore(true)
	require.ErrorIs(t, err, errVideoStoreChanged)
	assert.Nil(t, root)

	_, err = b.saveVideo(shopChat, 21, "video", videoBytes(16), mp4Probe())
	require.ErrorIs(t, err, errVideoStoreChanged)
	for _, dir := range []string{resolved, other} {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Empty(t, entries, "nothing is written into %s", dir)
	}
	var recorded int64
	require.NoError(t, b.db.Unscoped().Model(&Video{}).Where("bot_id = ?", b.botID).Count(&recorded).Error)
	assert.Zero(t, recorded, "no record is stored")

	errs.Reset()
	b.sweepVideoDirs()
	assert.Equal(t, int32(3), opens.Load(), "each open went through the seam")
	lines := strings.Split(strings.TrimSpace(errs.String()), "\n")
	require.Len(t, lines, 1, "logged once")
	assert.Equal(t, fmt.Sprintf("[%s] video sweep: opening the video store: %s: it changed as it was opened", b.config.ID, resolved), lines[0])
}

// makeJunction makes link a Windows junction to the directory target
// (mklink /J, which needs no privilege).
func makeJunction(t *testing.T, target, link string) {
	t.Helper()
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	require.NoError(t, err, "mklink /J: %s", out)
}

// swapAtStoreOpen makes each open of the store's root (openVideoStoreRoot)
// first move the root at resolved aside, to resolved+".moved", and put
// something in its place (place), as a swap between the check and the
// open would; undo puts the root back once the open is done with.
func swapAtStoreOpen(t *testing.T, resolved string, place func(p string) error) (undo func()) {
	t.Helper()
	open := openVideoStoreRoot
	t.Cleanup(func() { openVideoStoreRoot = open })
	moved := resolved + ".moved"
	openVideoStoreRoot = func(p string) (*os.Root, error) {
		require.NoError(t, os.Rename(p, moved))
		require.NoError(t, place(p))
		return os.OpenRoot(p)
	}
	return func() {
		require.NoError(t, os.Remove(resolved), "what was put in the root's place goes")
		require.NoError(t, os.Rename(moved, resolved))
	}
}

// requireNothingStored requires that b stored no video record and that
// each of dirs holds only what it is listed with.
func requireNothingStored(t *testing.T, b *Bot, dirs map[string][]string) {
	t.Helper()
	var recorded int64
	require.NoError(t, b.db.Unscoped().Model(&Video{}).Where("bot_id = ?", b.botID).Count(&recorded).Error)
	assert.Zero(t, recorded, "no record is stored")
	for dir, want := range dirs {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		assert.Equal(t, want, names, "nothing is written into %s", dir)
	}
}

// R2-1 (blind F1): a store root that is a Windows junction, the usual link
// to another disk there, works as it did before HC2-42: since Go 1.23
// filepath.EvalSymlinks leaves a junction as it is, and os.OpenRoot
// follows it, so the check compares the root with the directory the
// junction leads to. The store opens, a save writes its file into that
// directory, and the sweep opens the store and has nothing to log. A
// junction root that leads nowhere fails closed (README.md, Storage).
func TestSaveVideo_AStoreRootThatIsAJunctionWorks(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	if !onWindows() {
		t.Skip("Windows only: a junction (on Linux filepath.EvalSymlinks resolves every link)")
	}
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	errs := captureErrors(t)
	target := storeRootOf(t, b)
	link := filepath.Join(t.TempDir(), "videos")
	makeJunction(t, target, link)
	b.videoRoot = link

	root, resolved, err := b.openVideoStore(false)
	require.NoError(t, err, "a junction root opens")
	require.NoError(t, root.Close())
	info, err := os.Lstat(resolved)
	require.NoError(t, err)
	assert.Equal(t, fs.ModeIrregular, info.Mode().Type(), "Go 1.27 shows a junction as ModeIrregular, no ModeDir")
	assert.True(t, videoStoreMountPoint(info), "the root resolved is the junction itself")

	v := saveTestVideo(t, b, shopChat, 21, 16)
	rel, err := filepath.Rel(resolved, v.Path)
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(target, rel))
	require.NoError(t, err, "the file is in the directory the junction leads to")
	assert.Equal(t, videoBytes(16), got)

	errs.Reset()
	b.sweepVideoDirs()
	assert.Empty(t, errs.String(), "the sweep opens the store and logs nothing")
	requireVideoKept(t, b, v)

	// One that leads nowhere fails closed, as the README says: no open, no save.
	gone := filepath.Join(t.TempDir(), "gone")
	require.NoError(t, os.Mkdir(gone, 0o700))
	nowhere := filepath.Join(t.TempDir(), "videos")
	makeJunction(t, gone, nowhere)
	require.NoError(t, os.Remove(gone))
	b.videoRoot = nowhere
	_, _, err = b.openVideoStore(false)
	require.ErrorIs(t, err, fs.ErrNotExist, "a junction that leads nowhere")
	_, err = b.saveVideo(shopChat, 22, "video", videoBytes(16), mp4Probe())
	require.Error(t, err, "a junction that leads nowhere")
}

// R2-1 (scoped L1): a directory renamed into the store root's place between
// the check and the open is refused on both systems: the root's file ID is
// read before the open, so on Windows too the root opened is compared with
// what was checked, not with what lies at the path by then. A save under
// the same swap writes into neither directory and stores no record.
func TestSaveVideo_ADirectoryRenamedIntoTheStoreRootsPlaceIsRefused(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	resolved := storeRootOf(t, b)
	other := filepath.Join(t.TempDir(), "other")
	require.NoError(t, os.Mkdir(other, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(other, "planted"), []byte("x"), 0o600))
	undo := swapAtStoreOpen(t, resolved, func(p string) error { return os.Rename(other, p) })
	putBack := func() {
		require.NoError(t, os.Rename(resolved, other), "the other directory goes back")
		require.NoError(t, os.Mkdir(resolved, 0o700), "a stand-in for undo to remove")
		undo()
	}

	root, _, err := b.openVideoStore(false)
	assert.Nil(t, root)
	require.ErrorIs(t, err, errVideoStoreChanged)
	putBack()

	_, err = b.saveVideo(shopChat, 21, "video", videoBytes(16), mp4Probe())
	require.ErrorIs(t, err, errVideoStoreChanged)
	putBack()
	requireNothingStored(t, b, map[string][]string{resolved: nil, other: {"planted"}})
}

// R2-1 (scoped P2, and the junction's own check): a link put in the store
// root's place, which os.OpenRoot follows, is refused: between the check
// and the open (a symbolic link on Linux, a junction on Windows); between
// the resolve and the check, a symbolic link (the check's os.Lstat sees the
// link itself; where one can be made); and on Windows a junction root led
// to another directory between the check and the open, as the check
// compares the directory it led to then.
func TestSaveVideo_ALinkPutInTheStoreRootsPlaceIsRefused(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("between the check and the open", func(t *testing.T) {
		b, _ := businessVideoBot(t)
		_ = captureInfo(t)
		_ = captureErrors(t)
		resolved := storeRootOf(t, b)
		other := t.TempDir()
		undo := swapAtStoreOpen(t, resolved, func(p string) error {
			if !dirLink(t, other, p) {
				return errors.New("no link could be made")
			}
			return nil
		})
		_, err := b.saveVideo(shopChat, 21, "video", videoBytes(16), mp4Probe())
		require.ErrorIs(t, err, errVideoStoreChanged)
		undo()
		requireNothingStored(t, b, map[string][]string{resolved: nil, other: nil})
	})
	t.Run("between the resolve and the check", func(t *testing.T) {
		b, _ := businessVideoBot(t)
		_ = captureInfo(t)
		_ = captureErrors(t)
		resolved := storeRootOf(t, b)
		other := t.TempDir()
		if err := os.Symlink(other, filepath.Join(t.TempDir(), "link")); err != nil {
			t.Skipf("no symbolic link here (Windows without the privilege): %v", err)
		}
		moved := resolved + ".moved"
		resolve := resolveVideoStoreRoot
		t.Cleanup(func() { resolveVideoStoreRoot = resolve })
		var resolves atomic.Int32
		resolveVideoStoreRoot = func(p string) (string, error) {
			resolves.Add(1)
			r, err := filepath.EvalSymlinks(p)
			if err == nil {
				require.NoError(t, os.Rename(r, moved))
				require.NoError(t, os.Symlink(other, r))
			}
			return r, err
		}

		root, _, err := b.openVideoStore(false)
		assert.Nil(t, root)
		require.ErrorIs(t, err, errVideoStoreChanged)
		assert.Equal(t, int32(1), resolves.Load(), "the resolve went through the seam")
		require.NoError(t, os.Remove(resolved))
		require.NoError(t, os.Rename(moved, resolved))
		requireNothingStored(t, b, map[string][]string{resolved: nil, other: nil})
	})
	t.Run("a junction root led elsewhere between the check and the open", func(t *testing.T) {
		if !onWindows() {
			t.Skip("Windows only: a junction")
		}
		b, _ := businessVideoBot(t)
		_ = captureInfo(t)
		_ = captureErrors(t)
		target := storeRootOf(t, b)
		other := t.TempDir()
		link := filepath.Join(t.TempDir(), "videos")
		makeJunction(t, target, link)
		b.videoRoot = link
		open := openVideoStoreRoot
		t.Cleanup(func() { openVideoStoreRoot = open })
		openVideoStoreRoot = func(p string) (*os.Root, error) {
			require.NoError(t, os.Remove(p), "the junction itself goes")
			makeJunction(t, other, p)
			return os.OpenRoot(p)
		}

		_, err := b.saveVideo(shopChat, 21, "video", videoBytes(16), mp4Probe())
		require.ErrorIs(t, err, errVideoStoreChanged)
		requireNothingStored(t, b, map[string][]string{target: nil, other: nil})
	})
}

// R2-1 (scoped L2, blind F2): a store root whose Stat fails once open, here
// one its user may read but not search (Linux, mode 0600), is refused with
// that Stat's own error, wrapped with the root's path, not as one that
// changed as it was opened; a save stores no record, and the sweep logs the
// Stat's error.
func TestSaveVideo_AStoreRootThatCannotBeSearchedKeepsItsOwnError(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	if onWindows() || os.Geteuid() == 0 {
		t.Skip("Linux, as a user the mode binds (Docker's tester)")
	}
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	errs := captureErrors(t)
	resolved := storeRootOf(t, b)
	require.NoError(t, os.Chmod(resolved, 0o600))
	t.Cleanup(func() { _ = os.Chmod(resolved, 0o700) })

	root, _, err := b.openVideoStore(false)
	assert.Nil(t, root)
	require.ErrorIs(t, err, fs.ErrPermission)
	assert.NotErrorIs(t, err, errVideoStoreChanged)
	assert.Contains(t, err.Error(), resolved+": checking it as opened: ")
	opening := err

	_, err = b.saveVideo(shopChat, 21, "video", videoBytes(16), mp4Probe())
	require.ErrorIs(t, err, fs.ErrPermission)
	assert.NotErrorIs(t, err, errVideoStoreChanged)
	var recorded int64
	require.NoError(t, b.db.Unscoped().Model(&Video{}).Where("bot_id = ?", b.botID).Count(&recorded).Error)
	assert.Zero(t, recorded, "no record is stored")

	errs.Reset()
	b.sweepVideoDirs()
	assert.Equal(t, fmt.Sprintf("[%s] video sweep: opening the video store: %v", b.config.ID, opening), strings.TrimSpace(errs.String()))
}

// E2: a video of an item whose deletion was handled before its save, or
// whose deletion is owed (a deletion whose rows could not be read; a trim
// that failed), is refused the same way, with nothing left of it; another
// item's video, and the same message's in another conversation, are saved.
func TestSaveVideo_ADeletedOrOwedItemIsRefused(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 30)) // its tombstone laid, no row of it yet
	b.oweUnread(shopChat, map[int]bool{31: true}, []int{31}, 0)                 // a deletion whose rows could not be read
	album := b.createMessage(shopChat, customer.ID, "customer", "user", "ALBUM", true)
	album.TelegramMessageID, album.TelegramMessageIDs = 40, []int{40, 41}
	require.NoError(t, b.storeMessage(&album))
	b.owe(shopChat, owedTrim, []uint{album.ID}, owedWrite{gone: map[int]bool{41: true}}) // a trim of item 41 owed
	require.False(t, b.buried(shopChat, 31))
	require.False(t, b.buried(shopChat, 41))

	for _, item := range []int{30, 31, 41} {
		_, err := b.saveVideo(shopChat, item, "video", videoBytes(16), mp4Probe())
		assert.ErrorIs(t, err, errItemDeleted, "item %d", item)
		assert.Zero(t, storedItemVideos(t, b, shopChat, item), "item %d", item)
	}
	requireNoVideoDirLeft(t, b, shopChat)
	for _, c := range []struct {
		k    convKey
		item int
	}{{shopChat, 40}, {shopChat, 32}, {privateChat, 30}, {convKey{businessConnectionID: "bc2", chatID: customer.ID}, 31}} {
		v := saveTestVideo(t, b, c.k, c.item, 16)
		requireVideoKept(t, b, v, "%v item %d stands", c.k, c.item)
	}
}

// E2 (scoped r2 m-2/SE2d): a save of a video whose item is deleted by the
// time it starts (its tombstone laid, an unread deletion or a trim of it
// owed) is refused before it reserves anything: at the store's cap it
// evicts no other video for it, and it leaves no record, no tombstone and
// no directory, so the conversation's next save is given v1.
func TestSaveVideo_ARefusedSaveEvictsNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	// Scoped r3 SR3M20: in a forum topic too, whose debt is the topic's
	// own (the look before the reservation goes by the whole key).
	for _, k := range []convKey{shopChat, {chatID: -100777, threadID: 5}} {
		for name, deleted := range map[string]func(b *Bot, item int){
			"its tombstone laid":            func(b *Bot, item int) { b.buryMessages(k, []int{item}) },
			"an unread deletion of it owed": func(b *Bot, item int) { b.oweUnread(k, map[int]bool{item: true}, []int{item}, 0) },
			"a trim of it owed": func(b *Bot, item int) {
				b.owe(k, owedTrim, []uint{777}, owedWrite{gone: map[int]bool{item: true}})
			},
		} {
			t.Run(fmt.Sprintf("%s, in %v", name, k), func(t *testing.T) {
				b, _ := businessVideoBot(t)
				_ = captureInfo(t)
				_ = captureErrors(t)
				b.videoCap = 64
				old := linkedSizedVideo(t, b, privateChat, 10, 48)
				deleted(b, 99)

				_, err := b.saveVideo(k, 99, "video", videoBytes(48), mp4Probe())
				require.ErrorIs(t, err, errItemDeleted)

				requireVideoKept(t, b, old, "no other video is evicted for a refused save")
				found, err := b.findVideo(privateChat, old.Ref)
				require.NoError(t, err)
				assert.Equal(t, old.ID, found.ID)
				assert.Zero(t, storedConvVideos(t, b, k), "no record of it, nor a tombstone")
				_, err = os.Lstat(filepath.Join(storeRootOf(t, b), strconv.FormatUint(uint64(b.botID), 10), videoConvDir(k)))
				assert.ErrorIs(t, err, fs.ErrNotExist, "no directory of it")
				assert.Equal(t, "v1", saveTestVideo(t, b, k, 100, 8).Ref, "its ref was never given")
			})
		}
	}
}

// A3: the debt's hard part (a delete owed for good, N5), its unread
// deletion (P1) and its purge each take the videos of the rows they delete.
func TestDebt_ItsDeletesForGoodTakeTheirVideos(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	hard, hardRow := videoRowFrom(t, b, shopChat, customer, 10)
	unread, unreadRow := videoRowFrom(t, b, shopChat, customer, 11)
	purged, purgedRow := videoRowFrom(t, b, shopChat, customer, 12)
	kept, _ := videoRowFrom(t, b, shopChat, customer, 13)
	require.NoError(t, b.db.Delete(&Message{}, purgedRow.ID).Error) // soft-deleted, its purge owed

	b.owe(shopChat, owedDelete, []uint{hardRow.ID}, owedWrite{hard: true})
	b.oweUnread(shopChat, map[int]bool{11: true}, []int{11}, 0)
	b.owe(shopChat, owedPurge, []uint{purgedRow.ID}, owedWrite{})
	b.payDebts()

	for _, r := range []Message{hardRow, unreadRow, purgedRow} {
		stored, _ := rowExists(t, b, r.ID)
		require.False(t, stored, "row %d is gone for good", r.ID)
	}
	requireVideoGone(t, b, hard, "the hard part")
	requireVideoGone(t, b, unread, "the unread deletion")
	requireVideoGone(t, b, purged, "the purge")
	requireVideoKept(t, b, kept)
}

// Off means unchanged: a bot with video off that holds no video makes no
// statement on the videos table when its rows are deleted; one that kept
// videos from when video was on (found as it is made) deletes them with
// their rows all the same.
func TestVideos_ABotWithVideoOffLooksForNone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	useAnthropicStub(b, newAnthropicStub(t))
	require.False(t, b.mayHoldVideos())
	var videoStatements int
	count := func(db *gorm.DB) {
		if db.Statement.Table == "videos" {
			videoStatements++
		}
	}
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:video_q", count))
	require.NoError(t, b.db.Callback().Raw().Before("gorm:raw").Register("test:video_r", count))
	t.Cleanup(func() {
		_ = b.db.Callback().Query().Remove("test:video_q")
		_ = b.db.Callback().Raw().Remove("test:video_r")
	})
	row := b.createMessage(shopChat, customer.ID, "customer", "user", "hello", true)
	row.TelegramMessageID = 10
	require.NoError(t, b.storeMessage(&row))
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10))
	stored, _ := rowExists(t, b, row.ID)
	require.False(t, stored)
	assert.Zero(t, videoStatements, "no video statement")

	// The same database, a bot that kept a video while video was on.
	on := videoTestBot(t)
	v, vrow := linkedTestVideo(t, on, shopChat, 11)
	again, err := NewBot(context.Background(), on.db, on.config, on.clock, on.tgBot)
	require.NoError(t, err)
	again.videoRoot = on.videoRoot
	useAnthropicStub(again, newAnthropicStub(t))
	require.False(t, again.videoOn(), "no ffmpeg gate passed for it")
	require.True(t, again.mayHoldVideos())
	_, err = again.hardDeleteScope(context.Background(), clearReach{through: vrow.ID}, "id = ?", vrow.ID)
	require.NoError(t, err)
	requireVideoGone(t, again, v)
}

// restartedWithVideoOff is b made again (NewBot) on its database, with
// video off, its store at b's root: whether it may hold videos is
// reckoned there, as NewBot reckons it at defaultVideoRoot as the bot runs.
func restartedWithVideoOff(t *testing.T, b *Bot) *Bot {
	t.Helper()
	cfg := b.config
	cfg.Video = nil
	again, err := NewBot(context.Background(), b.db, cfg, b.clock, b.tgBot)
	require.NoError(t, err)
	require.False(t, again.videoOn())
	again.videoRoot = b.videoRoot
	again.videosKept.Store(again.holdsVideos())
	return again
}

// E4 (scoped F4, blind P3): the off gate sees what is on disk. A bot with
// video off may hold videos (mayHoldVideos: its sweep starts, its deletes
// look) when its only record is a tombstone whose directory stayed (its
// removal failed, then the bot restarted), and when its directory in the
// store holds files no record names (the database reset or restored); its
// sweep then removes them. A bot with neither looks for none
// (TestVideos_ABotWithVideoOffLooksForNone).
func TestVideos_TheOffGateSeesWhatIsOnDisk(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("a tombstone whose directory stayed", func(t *testing.T) {
		b := videoTestBot(t)
		prev := videoRemoveAll
		videoRemoveAll = func(*os.Root, string) error { return errors.New("the file is in use") }
		t.Cleanup(func() { videoRemoveAll = prev })
		_ = captureErrors(t)
		_ = captureInfo(t)
		v, row := linkedTestVideo(t, b, privateChat, 10)
		_, err := b.hardDeleteScope(context.Background(), clearReach{through: row.ID}, "id = ?", row.ID)
		require.NoError(t, err)
		videoRemoveAll = prev
		require.True(t, videoRecord(t, b, v.ID).DeletedAt.Valid, "its only record is a tombstone")

		again := restartedWithVideoOff(t, b)
		assert.True(t, again.mayHoldVideos())
		again.sweepVideos()
		_, err = os.Lstat(filepath.Dir(v.Path))
		assert.ErrorIs(t, err, fs.ErrNotExist, "its sweep removes the directory")
	})
	t.Run("tombstones alone", func(t *testing.T) {
		// Its directory in the store gone too (the store emptied by hand):
		// only the tombstones say it may hold videos, and its sweep
		// deletes them once no row of their conversations is left (E3).
		b := videoTestBot(t)
		_ = captureInfo(t)
		v := saveTestVideo(t, b, privateChat, 10, 16) // never linked: its conversation has no row
		require.NoError(t, b.deleteVideos([]Video{v}))
		require.NoError(t, os.RemoveAll(filepath.Join(b.videoRoot, strconv.FormatUint(uint64(b.botID), 10))))
		require.True(t, videoRecord(t, b, v.ID).DeletedAt.Valid, "its only record is a tombstone")

		again := restartedWithVideoOff(t, b)
		assert.True(t, again.mayHoldVideos())
		again.sweepVideos()
		assert.Zero(t, videoRecord(t, b, v.ID).ID, "its sweep deletes the tombstone")
	})
	t.Run("files no record names", func(t *testing.T) {
		b, _ := setupBotForTest(t, 123) // video off, and never on
		_ = captureInfo(t)
		f := filepath.Join(b.videoRoot, strconv.FormatUint(uint64(b.botID), 10), videoConvDir(privateChat), "v1", "video.mp4")
		require.NoError(t, os.MkdirAll(filepath.Dir(f), 0o700))
		require.NoError(t, os.WriteFile(f, []byte("kept from before the database was reset"), 0o600))

		again := restartedWithVideoOff(t, b)
		assert.True(t, again.mayHoldVideos())
		again.sweepVideos()
		_, err := os.Lstat(filepath.Dir(filepath.Dir(f)))
		assert.ErrorIs(t, err, fs.ErrNotExist, "its sweep removes them")
	})
}

// E10 (scoped m4): a delete of message rows' videos (deleteForGood, the
// retention sweep, the debt) reads them off the index of the bot's videos
// by their row, idx_videos_bot_message, not by scanning every video of the
// bot's through idx_video_ref's bot_id: at 100,000 records, a 10,000-row
// clear read them in about 130 ms that way (probes/task3-r2/runs/e10_*.log).
func TestVideos_ARowsVideosAreReadOffTheirIndex(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	stmt := b.videosOfRows([]uint{1, 2, 3}).Session(&gorm.Session{DryRun: true}).Find(&[]Video{}).Statement
	var plan []struct {
		ID, Parent, Notused int
		Detail              string
	}
	require.NoError(t, b.db.Raw("EXPLAIN QUERY PLAN "+stmt.SQL.String(), stmt.Vars...).Scan(&plan).Error)
	var details []string
	for _, p := range plan {
		details = append(details, p.Detail)
	}
	assert.Contains(t, strings.Join(details, "; "), "USING INDEX idx_videos_bot_message (bot_id=? AND message_id=?)")
}

// A3, A6: the retention sweep deletes the videos of the rows it deletes,
// those it keeps blank for their uploads too; a newer row's stays.
func TestRetention_SweptRowsTakeTheirVideos(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	days := 90
	b.config.RetentionDays = &days
	old := rowAged(t, b, shopChat, customer.ID, "OLD video", 91*day, nil)
	oldPhoto := rowAged(t, b, shopChat, customer.ID, "OLD video with its sheet", 91*day, nil, "file_sheet")
	fresh := rowAged(t, b, shopChat, customer.ID, "NEW video", day, nil)
	var videos []Video
	for i, r := range []Message{old, oldPhoto, fresh} {
		v := saveTestVideo(t, b, shopChat, 10+i, 16)
		require.NoError(t, b.linkVideoToMessage(v.ID, r.ID))
		videos = append(videos, v)
	}

	swept, _ := b.sweepRetention(context.Background())
	require.Equal(t, 2, swept)

	requireVideoGone(t, b, videos[0])
	requireVideoGone(t, b, videos[1], "a row kept for its upload is deleted all the same")
	requireVideoKept(t, b, videos[2])
}

// A3: the rest of what deletes a row for good, or refuses one with its
// media, takes its videos: the cleanup job's purge of a row kept for its
// uploads, a reply's row a clear wants gone as it is filed, a notice that
// never went out, an album's first item deleted while its row was stored,
// and a refused media message whose uploads go (compensatingDelete).
func TestVideos_EveryOtherDeleteTakesThem(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, deleteIt := range map[string]func(b *Bot, row Message){
		"the cleanup job's purge of a kept row": func(b *Bot, row Message) {
			require.NoError(t, b.db.Delete(&Message{}, row.ID).Error)
			require.NoError(t, b.fileGone(FileCleanup{FileID: "file_sheet", MessageID: row.ID, KeptRow: true}))
		},
		"a reply's row dropped as it is filed": func(b *Bot, row Message) {
			b.settleFiledRow(&row, filedOutcome{drop: true}, nil)
		},
		"a notice that never went out": func(b *Bot, row Message) { b.dropNotice(row) },
		"an album's first item deleted as its row was stored": func(b *Bot, row Message) {
			b.blankDeletedArrival(row)
		},
		"a refused media message's uploads": func(b *Bot, row Message) {
			b.compensatingDelete(context.Background(), row.ID, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := businessVideoBot(t)
			row := b.createMessage(shopChat, customer.ID, "customer", "user", "", true)
			row.TelegramMessageID, row.TelegramMessageIDs = 10, []int{10}
			row.ImageFileIDs = []string{"file_sheet"}
			require.NoError(t, b.storeMessage(&row))
			v := saveTestVideo(t, b, shopChat, 10, 16)
			require.NoError(t, b.linkVideoToMessage(v.ID, row.ID))
			other, _ := videoRowFrom(t, b, shopChat, customer, 11)

			deleteIt(b, row)

			requireVideoGone(t, b, v)
			requireVideoKept(t, b, other)
		})
	}
}

// A3: the steward's retention sweep of a bot this process does not run
// takes that bot's videos with its rows, beneath that bot's directory of
// the same store, and none of the steward's own. It goes through the
// steward's rows pass for that bot (sweepOrphanRows, R2-2, scoped M2), so
// its stand-in may hold videos as the steward's run read it, and no video
// pass runs to take the video in its stead.
func TestRetention_TheStewardsSweepOfAnotherBotTakesItsVideos(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	steward, _ := businessVideoBot(t)
	_ = captureInfo(t)
	dir := t.TempDir()
	writeBotConfig(t, dir, "running.json", steward.config.ID, "tok-running", true, "")
	stewardOf(t, steward, dir)
	other := steward.config
	other.ID = "gone_bot"
	gone, err := NewBot(context.Background(), steward.db, other, steward.clock, steward.tgBot)
	require.NoError(t, err)
	gone.noteServerTime(steward.clock.Now())
	gone.videoRoot, gone.video = steward.videoRoot, steward.video
	oldRow := rowAged(t, gone, shopChat, customer.ID, "OLD video of the gone bot", 91*day, nil)
	v := saveTestVideo(t, gone, shopChat, 10, 16)
	require.NoError(t, gone.linkVideoToMessage(v.ID, oldRow.ID))
	own, _ := videoRowFrom(t, steward, shopChat, customer, 10)
	seenAgo(t, steward, gone.botID, absentBeforeSwept+10*day)
	bots, err := steward.botsOf([]uint{gone.botID})
	require.NoError(t, err)
	now := wallUTC(steward.clock.Now())

	steward.sweepOrphanRows(context.Background(), bots[0], now, now, steward.readVideoHolders())

	requireGone(t, steward, oldRow)
	requireVideoGone(t, gone, v)
	requireVideoKept(t, steward, own)
}

// standIn is a stand-in for bot id, which the steward's process does not
// run, sharing its database, clock, Telegram time and video store, so a
// test can give it videos.
func standIn(steward *Bot, id uint, name string) *Bot {
	return &Bot{db: steward.db, botID: id, config: BotConfig{ID: name}, clock: steward.clock, serverTime: steward.serverTime,
		chatMemories: make(map[convKey]*ChatMemory), userLimiters: make(map[int64]*userLimiter), videoRoot: steward.videoRoot, video: steward.video}
}

// orphanVideos is what a bot not run here holds in the store: a video
// linked to a fresh row, one never linked, and a directory no record holds.
type orphanVideos struct {
	linked, unlinked Video
	row              Message
	stray            string
}

// giveOrphanVideos gives bot o, a stand-in, an orphanVideos.
func giveOrphanVideos(t *testing.T, steward, o *Bot) orphanVideos {
	t.Helper()
	var ov orphanVideos
	ov.row = rowOfBot(t, steward, o.botID, "a video message of a bot not run here", time.Hour)
	ov.linked = saveTestVideo(t, o, ov.row.conv(), 10, 32)
	require.NoError(t, o.linkVideoToMessage(ov.linked.ID, ov.row.ID))
	ov.linked.MessageID = ov.row.ID
	ov.unlinked = saveTestVideo(t, o, ov.row.conv(), 11, 32)
	ov.stray = filepath.Join(storeRootOf(t, steward), strconv.FormatUint(uint64(o.botID), 10), "4242_0", "v1")
	require.NoError(t, os.MkdirAll(ov.stray, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(ov.stray, "video.mp4"), []byte("no record"), 0o600))
	return ov
}

// pastVideoExpiry moves the steward's clock, and Telegram's time, past the
// expiry of the videos saved so far, by an hour.
func pastVideoExpiry(steward *Bot) {
	steward.clock.(*MockClock).Advance(time.Duration(steward.video.RetentionHours+1) * time.Hour)
	steward.noteServerTime(steward.clock.Now())
}

// E1 (scoped F1/SV3, blind #2/P2; ruling R1): the steward's pass over the
// bots this process does not run runs the video sweep of each one no
// process runs, whatever its retention verdict: a bot paused keeping every
// message, one removed and never seen, one whose config is held, one whose
// rows retention sweeps, and one with videos but no row left. Each video
// goes at its own expiry, the one never linked an hour on, and a directory
// no record holds goes; their rows stay as their retention says. The
// steward's own videos are its own sweep's.
func TestOrphans_TheStewardSweepsTheVideosOfBotsNoProcessRuns(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name     string
		config   func(t *testing.T, dir string)
		seen     time.Duration // last seen this long before the pass; 0: never
		withRows bool
	}{
		{"paused, keeping every message", func(t *testing.T, dir string) {
			writeBotConfig(t, dir, "orphan.json", "orphan_bot", "tok-orphan", false, "0")
		}, 0, true},
		{"removed, never seen", func(*testing.T, string) {}, 0, true},
		{"its config held", func(t *testing.T, dir string) {
			writeBotConfig(t, dir, "orphan.json", "orphan_bot", "", true, "") // active, but with no token
		}, 0, true},
		{"removed, its old rows swept", func(*testing.T, string) {}, absentBeforeSwept + 10*day, true},
		{"removed, no row left", func(*testing.T, string) {}, absentBeforeSwept + 10*day, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			steward, _ := businessVideoBot(t)
			_ = captureInfo(t)
			_ = captureErrors(t)
			dir := t.TempDir()
			writeBotConfig(t, dir, "running.json", steward.config.ID, "tok-running", true, "")
			c.config(t, dir)
			stewardOf(t, steward, dir)
			orphanBotRecord(t, steward, 60, "orphan_bot")
			o := standIn(steward, 60, "orphan_bot")
			ov := giveOrphanVideos(t, steward, o)
			old := rowOfBot(t, steward, 60, "a row 100 days old", 100*day)
			own, _ := videoRowFrom(t, steward, shopChat, customer, 10)
			if !c.withRows {
				require.NoError(t, steward.db.Unscoped().Where("bot_id = ?", 60).Delete(&Message{}).Error)
			}
			pastVideoExpiry(steward)
			if c.seen > 0 {
				seenAgo(t, steward, 60, c.seen)
			}

			steward.sweepOrphanBots(context.Background())

			if c.withRows {
				requireEvicted(t, o, ov.linked, "past its expiry")
				stored, _ := rowExists(t, steward, ov.row.ID)
				assert.True(t, stored, "its row stays as its retention says")
			} else {
				requireVideoGone(t, o, ov.linked, "its row gone")
			}
			requireVideoGone(t, o, ov.unlinked, "never linked, an hour on")
			_, err := os.Lstat(ov.stray)
			assert.ErrorIs(t, err, fs.ErrNotExist, "a directory no record holds goes")
			if c.name == "removed, its old rows swept" {
				requireGone(t, steward, old)
			} else if c.withRows {
				requireKept(t, steward, old)
			}
			requireVideoKept(t, steward, own, "the steward's own: its own sweep's")
		})
	}
}

// E1: the steward never sweeps the videos of a bot some process runs: one
// this process runs too (its own sweep's, so never swept twice), or one
// seen within seenElsewhere (another process's).
func TestOrphans_TheStewardLeavesTheVideosOfABotAProcessRuns(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, runHere := range []bool{true, false} {
		t.Run(fmt.Sprintf("run here: %v", runHere), func(t *testing.T) {
			steward, _ := businessVideoBot(t)
			_ = captureInfo(t)
			dir := t.TempDir()
			writeBotConfig(t, dir, "running.json", steward.config.ID, "tok-running", true, "")
			if runHere {
				writeBotConfig(t, dir, "second.json", "second_bot", "tok-second", true, "")
			}
			stewardOf(t, steward, dir)
			orphanBotRecord(t, steward, 60, "second_bot")
			o := standIn(steward, 60, "second_bot")
			ov := giveOrphanVideos(t, steward, o)
			pastVideoExpiry(steward)
			if runHere {
				seenAgo(t, steward, 60, absentBeforeSwept+10*day) // not started yet, after 40 days stopped: run here all the same
			} else {
				seenAgo(t, steward, 60, time.Hour) // another process's heartbeat, an hour ago
			}

			steward.sweepOrphanBots(context.Background())

			requireVideoKept(t, o, ov.linked)
			requireVideoKept(t, o, ov.unlinked)
			_, err := os.Lstat(ov.stray)
			assert.NoError(t, err, "its directories are its own sweep's")
		})
	}
}

// R2-2 (scoped M1, its probe P4): before Telegram's time is known, the
// steward's run sweeps nothing (orphans.go sweepOrphanBots, its !known
// return), as it cannot tell by the host clock alone which bots no process
// runs: here a bot another process runs, its heartbeat an hour ago, while
// the host clock has jumped 4 hours ahead, past seenElsewhere, so that by
// the host clock alone it would look unseen. None of its videos goes, and
// its directory no record holds (its save in flight, as far as the steward
// can know) stays.
func TestOrphans_BeforeTelegramsTimeTheStewardLeavesTheVideosOfABotAProcessRuns(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	steward, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	dir := t.TempDir()
	writeBotConfig(t, dir, "running.json", steward.config.ID, "tok-running", true, "")
	stewardOf(t, steward, dir)
	orphanBotRecord(t, steward, 60, "second_bot")
	o := standIn(steward, 60, "second_bot")
	ov := giveOrphanVideos(t, steward, o)
	seenAgo(t, steward, 60, time.Hour)             // another process's heartbeat, an hour ago
	steward.serverTime = &serverTime{}             // no Telegram time yet (a restart)
	steward.clock.(*MockClock).Jump(4 * time.Hour) // past seenElsewhere by the host clock
	_, known := steward.clockAhead()
	require.False(t, known)

	steward.sweepOrphanBots(context.Background())

	requireVideoKept(t, o, ov.linked)
	requireVideoKept(t, o, ov.unlinked)
	_, err := os.Lstat(ov.stray)
	assert.NoError(t, err, "its directory no record holds stays")
}

// R1 (scoped r2 I-2/SE1a, blind r2 #4a/P9): while a config file cannot be
// read, the steward sweeps no row of a bot this process does not run and
// records no first sight of one (it may be that file's), but still runs
// the video sweep of each one no process runs, which needs no config: a
// paused bot's, a removed bot's and one whose rows are all gone each lose
// their videos at their own expiry, the one never linked an hour on, and
// a directory no record holds.
func TestOrphans_AnUnreadableConfigStillSweepsTheVideosOfBotsNoProcessRuns(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	steward, _ := businessVideoBot(t)
	logs := captureInfo(t)
	_ = captureErrors(t)
	steward.orphans = newOrphanSweep([]BotConfig{steward.config}, configsNotRun{inactive: map[string]int{"paused_bot": 0}, unreadable: true})
	require.True(t, steward.orphans.claim(steward))
	type orphan struct {
		o   *Bot
		ov  orphanVideos
		old Message
	}
	bots := make(map[string]orphan)
	for id, name := range map[uint]string{60: "paused_bot", 61: "removed_bot", 62: "rowless_bot"} {
		orphanBotRecord(t, steward, id, name)
		o := standIn(steward, id, name)
		bots[name] = orphan{o: o, ov: giveOrphanVideos(t, steward, o), old: rowOfBot(t, steward, id, name+": a row 100 days old", 100*day)}
	}
	require.NoError(t, steward.db.Unscoped().Where("bot_id = ?", 62).Delete(&Message{}).Error)
	recordless := rowOfBot(t, steward, 63, "no bot record: a row 100 days old", 100*day)
	own, _ := videoRowFrom(t, steward, shopChat, customer, 10)
	pastVideoExpiry(steward)
	seenAgo(t, steward, 61, absentBeforeSwept+10*day) // swept at the default 90 days, were every config read

	steward.sweepOrphanBots(context.Background())

	for _, name := range []string{"paused_bot", "removed_bot"} {
		b := bots[name]
		requireEvicted(t, b.o, b.ov.linked, name+": past its expiry")
		requireKept(t, steward, b.ov.row, b.old)
	}
	requireVideoGone(t, bots["rowless_bot"].o, bots["rowless_bot"].ov.linked, "its row gone")
	for name, b := range bots {
		requireVideoGone(t, b.o, b.ov.unlinked, name+": never linked, an hour on")
		_, err := os.Lstat(b.ov.stray)
		assert.ErrorIs(t, err, fs.ErrNotExist, name+": a directory no record holds goes")
	}
	requireKept(t, steward, recordless)
	assert.Nil(t, lastSeenOf(t, steward, 63), "no first sight is recorded")
	requireVideoKept(t, steward, own, "the steward's own: its own sweep's")
	assert.Contains(t, logs.String(), "a config file could not be read")
}

// HC2-45: while the host clock is ahead of Telegram's time by more than
// clockAheadBound, the steward sweeps no row of a bot this process does not
// run, but still runs that bot's video sweep, by the earlier clock: of a
// removed bot's two videos, the one expired by both clocks goes, and the
// one expired by the host clock alone stays (nothing goes early); its row
// past retention stays; and a bot never seen is not recorded as first
// seen, as the gate holds back first sights with the rows (the rows alone
// would not show the gate: the stand-in's own sweep is gated by its clock
// too). The video pass of the bots the store alone names runs too (R2-2,
// scoped M3): a bot with no rows, only a video, never linked and expired
// by both clocks, loses it.
func TestOrphans_AHostClockAheadStillSweepsTheVideosOfBotsNoProcessRuns(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	steward, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	clock := steward.clock.(*MockClock)
	dir := t.TempDir()
	writeBotConfig(t, dir, "running.json", steward.config.ID, "tok-running", true, "")
	stewardOf(t, steward, dir)
	orphanBotRecord(t, steward, 60, "removed_bot")
	o := standIn(steward, 60, "removed_bot")
	orphanBotRecord(t, steward, 62, "rowless_bot")
	rowless := standIn(steward, 62, "rowless_bot")
	row := rowOfBot(t, steward, 60, "a video message of a bot not run here", time.Hour)
	steward.noteServerTime(clock.Now()) // Telegram's time is the host's
	expired := saveTestVideo(t, o, row.conv(), 10, 32)
	onlyVideo := saveTestVideo(t, rowless, row.conv(), 12, 32)
	clock.Advance(5 * time.Minute)
	early := saveTestVideo(t, o, row.conv(), 11, 32)
	for _, v := range []*Video{&expired, &early} {
		require.NoError(t, o.linkVideoToMessage(v.ID, row.ID))
		v.MessageID = row.ID
	}
	old := rowOfBot(t, steward, 60, "a row 100 days old", 100*day)
	unseen := rowOfBot(t, steward, 61, "a row of a bot never seen", time.Hour)
	clock.Advance(time.Duration(steward.video.RetentionHours)*time.Hour - 3*time.Minute)
	steward.noteServerTime(clock.Now()) // the first expired 2 minutes ago, the second expires in 3
	seenAgo(t, steward, 60, absentBeforeSwept+10*day)
	clock.Jump(10 * time.Minute) // the host clock jumps ahead: past both expiries by its reading
	ahead, known := steward.clockAhead()
	require.True(t, known)
	require.Greater(t, ahead, clockAheadBound)

	steward.sweepOrphanBots(context.Background())

	requireEvicted(t, o, expired, "expired by both clocks")
	requireVideoKept(t, o, early, "expired by the host clock alone")
	requireVideoGone(t, rowless, onlyVideo, "a bot with no rows: expired by both clocks")
	requireKept(t, steward, row, old, unseen)
	assert.Nil(t, lastSeenOf(t, steward, 61), "no first sight is recorded")
}

// HC2-46: one run of the steward's reads once which bots it does not run
// may hold videos: one read of the bot IDs the videos table names and one
// listing of the store, however many stand-ins it makes, where each
// stand-in read its own (holdsVideos: an Lstat, and a query of the table).
// Here three bots with rows, no config and no videos, each first seen in
// the run, whose video pass each makes a stand-in; and one whose rows the
// run sweeps (R2-2, scoped M2: unseen past absentBeforeSwept, a row 100
// days old), whose rows stand-in takes what it may hold from the run's
// read too, as its video pass's does.
func TestOrphans_AStewardsRunReadsWhichBotsHoldVideosOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	steward, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	dir := t.TempDir()
	writeBotConfig(t, dir, "running.json", steward.config.ID, "tok-running", true, "")
	stewardOf(t, steward, dir)
	for _, id := range []uint{60, 61, 62} {
		rowOfBot(t, steward, id, "a row of a bot not run here", time.Hour)
	}
	orphanBotRecord(t, steward, 63, "swept_bot")
	old := rowOfBot(t, steward, 63, "a row 100 days old", 100*day)
	seenAgo(t, steward, 63, absentBeforeSwept+10*day)
	steward.noteServerTime(steward.clock.Now())
	var queries, scans, opens atomic.Int32
	require.NoError(t, steward.db.Callback().Query().After("gorm:query").Register("test:count_video_queries", func(db *gorm.DB) {
		if db.Statement.Table == "videos" {
			queries.Add(1) // a stand-in's holdsVideos: its LIMIT 1 read of the table
		}
	}))
	require.NoError(t, steward.db.Callback().Row().After("gorm:row").Register("test:count_video_scans", func(db *gorm.DB) {
		if strings.Contains(db.Statement.SQL.String(), "FROM videos") {
			scans.Add(1) // the skip scan of the bot IDs the table names (botIDsIn)
		}
	}))
	t.Cleanup(func() {
		_ = steward.db.Callback().Query().Remove("test:count_video_queries")
		_ = steward.db.Callback().Row().Remove("test:count_video_scans")
	})
	open := openVideoStoreRoot
	t.Cleanup(func() { openVideoStoreRoot = open })
	openVideoStoreRoot = func(dir string) (*os.Root, error) {
		opens.Add(1) // the store opened: here, to list it
		return open(dir)
	}

	steward.sweepOrphanBots(context.Background())

	for _, id := range []uint{60, 61, 62} {
		require.NotNil(t, lastSeenOf(t, steward, id), "bot %d was first seen in the run, its video pass run", id)
	}
	requireGone(t, steward, old) // bot 63's rows stand-in made and run
	assert.Equal(t, int32(1), scans.Load(), "one read of the bot IDs the videos table names")
	assert.Equal(t, int32(1), opens.Load(), "one listing of the store")
	assert.Zero(t, queries.Load(), "no stand-in reads the table")
}

// HC2-46: what the steward reads once a run tells each bot it does not run
// what that bot's stand-in's holdsVideos would, under every condition
// holdsVideos tests: a record whose file is gone (its path empty), a tombstone
// alone, a directory and no record, a record and no directory, an entry
// that is no directory (a file; a link, where links can be made), nothing;
// a store with no root; a store that will not list (each bot's place is
// then looked at with an Lstat); a store root that can be read but not
// searched (Linux, not root: neither the listing, made through os.Root,
// nor holdsVideos' Lstat gets into it); a directory removed after the
// run's listing (the Lstat, as holdsVideos', finds it gone: the listing
// alone does not count); and a videos table that will not read (a failed
// read counts as holding some; the steward's run logs it, once, and skips
// the video pass of the bots only the store names).
func TestOrphans_TheRunsReadOfWhichBotsHoldVideosIsHoldsVideos(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	type place struct {
		id   uint
		name string
		want bool
	}
	check := func(t *testing.T, steward *Bot, places []place) {
		t.Helper()
		held := steward.readVideoHolders()
		for _, p := range places {
			assert.Equal(t, p.want, standIn(steward, p.id, p.name).holdsVideos(), "holdsVideos: %s", p.name)
			assert.Equal(t, p.want, held.holds(p.id), "the run's read: %s", p.name)
		}
	}
	bare := func(t *testing.T) (*Bot, string) {
		t.Helper()
		steward, _ := businessVideoBot(t)
		_ = captureInfo(t)
		_ = captureErrors(t)
		return steward, storeRootOf(t, steward)
	}
	t.Run("each condition", func(t *testing.T) {
		steward, root := bare(t)
		at := func(id uint) string { return filepath.Join(root, strconv.FormatUint(uint64(id), 10)) }
		pathless := saveTestVideo(t, standIn(steward, 60, "pathless"), shopChat, 10, 16)
		require.NoError(t, steward.db.Model(&Video{}).Where("id = ?", pathless.ID).UpdateColumn("path", "").Error)
		require.NoError(t, os.RemoveAll(at(60)))
		tomb := standIn(steward, 61, "tombstone")
		v := saveTestVideo(t, tomb, shopChat, 10, 16)
		require.NoError(t, tomb.deleteVideos([]Video{v}))
		require.NoError(t, os.RemoveAll(at(61)))
		var tombstones int64
		require.NoError(t, steward.db.Unscoped().Model(&Video{}).Where("bot_id = ? AND deleted_at IS NOT NULL", 61).Count(&tombstones).Error)
		require.Equal(t, int64(1), tombstones, "a tombstone alone")
		require.NoError(t, os.MkdirAll(filepath.Join(at(62), "4242_0", "v1"), 0o700))
		saveTestVideo(t, standIn(steward, 63, "no directory"), shopChat, 10, 16)
		require.NoError(t, os.RemoveAll(at(63)))
		require.NoError(t, os.WriteFile(at(64), []byte("a file"), 0o600))
		places := []place{{60, "a record whose file is gone", true}, {61, "a tombstone alone", true},
			{62, "a directory and no record", true}, {63, "a record and no directory", true},
			{64, "a file at its place", true}, {65, "nothing", false}}
		if err := os.Symlink(filepath.Join(root, "nowhere"), at(66)); err == nil {
			places = append(places, place{66, "a link to nowhere at its place", true})
		} else {
			t.Logf("no link made here (%v): that case is left to a system that makes one", err)
		}
		check(t, steward, places)
	})
	t.Run("a store with no root", func(t *testing.T) {
		steward, _ := bare(t)
		steward.videoRoot = filepath.Join(t.TempDir(), "none")
		saveTestVideo(t, standIn(steward, 63, "a record"), shopChat, 10, 16)
		require.NoError(t, os.RemoveAll(steward.videoRoot))
		check(t, steward, []place{{63, "a record, no root", true}, {65, "nothing, no root", false}})
	})
	t.Run("a store that will not list", func(t *testing.T) {
		steward, root := bare(t)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "62"), 0o700))
		open := openVideoStoreRoot
		t.Cleanup(func() { openVideoStoreRoot = open })
		openVideoStoreRoot = func(string) (*os.Root, error) { return nil, fs.ErrPermission }
		check(t, steward, []place{{62, "a directory, the store not listed", true}, {65, "nothing, the store not listed", false}})
	})
	t.Run("a store root that can be read but not searched", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("Linux and a user the mode binds: the root's search bit")
		}
		steward, root := bare(t)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "62"), 0o700))
		require.NoError(t, os.Chmod(root, 0o600))
		t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
		check(t, steward, []place{{62, "a directory the root will not let be looked at", false}, {65, "nothing", false}})
	})
	t.Run("a directory removed after the run's listing", func(t *testing.T) {
		steward, root := bare(t)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "62", "4242_0", "v1"), 0o700))
		held := steward.readVideoHolders()
		require.True(t, held.names["62"], "the listing names it")
		require.NoError(t, os.RemoveAll(filepath.Join(root, "62")))
		assert.False(t, standIn(steward, 62, "removed").holdsVideos(), "holdsVideos: removed since the listing")
		assert.False(t, held.holds(62), "the run's read: removed since the listing")
	})
	t.Run("a videos table that will not read", func(t *testing.T) {
		steward, root := bare(t)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "62"), 0o700))
		require.NoError(t, steward.db.Migrator().DropTable(&Video{}))
		check(t, steward, []place{{62, "a directory, the table unread", true}, {65, "nothing, the table unread", true}})

		dir := t.TempDir()
		writeBotConfig(t, dir, "running.json", steward.config.ID, "tok-running", true, "")
		stewardOf(t, steward, dir)
		steward.noteServerTime(steward.clock.Now())
		errs := captureErrors(t)
		steward.sweepOrphanBots(context.Background())
		assert.Equal(t, 1, strings.Count(errs.String(), fmt.Sprintf("[%s] video sweep of bots not run here: reading which bots the videos table holds: ", steward.config.ID)),
			"the run logs the failed read once")
		assert.NotContains(t, errs.String(), "[#62]", "and makes no stand-in for the bot only the store names")
	})
}

// Scoped r3 SJ3c (mutant SR3M12; J3, E1): while a config file cannot be
// read, a bot only the store names (no record, no row: a database reset)
// still loses its directory, once no live video holds it, and a bot with
// rows but no record its expired video; no bot record is made for either
// (no first sight).
func TestOrphans_AnUnreadableConfigStillRemovesAnUnownedDirectory(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	steward, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	steward.orphans = newOrphanSweep([]BotConfig{steward.config}, configsNotRun{unreadable: true})
	require.True(t, steward.orphans.claim(steward))
	unowned := filepath.Join(storeRootOf(t, steward), "77", "4242_0", "v1")
	require.NoError(t, os.MkdirAll(unowned, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(unowned, "video.mp4"), []byte("a reset left it"), 0o600))
	withRows := standIn(steward, 78, "#78")
	row := rowOfBot(t, steward, 78, "a row of a bot no record names", time.Hour)
	v := saveTestVideo(t, withRows, row.conv(), 10, 16)
	require.NoError(t, withRows.linkVideoToMessage(v.ID, row.ID))
	pastVideoExpiry(steward)

	steward.sweepOrphanBots(context.Background())

	_, err := os.Lstat(filepath.Join(storeRootOf(t, steward), "77"))
	assert.ErrorIs(t, err, fs.ErrNotExist, "the unowned directory goes")
	_, err = os.Stat(v.Path)
	assert.ErrorIs(t, err, fs.ErrNotExist, "the record-less bot's expired video goes")
	var records int64
	require.NoError(t, steward.db.Unscoped().Model(&BotModel{}).Where("id IN ?", []uint{77, 78}).Count(&records).Error)
	assert.Zero(t, records, "no bot record (no first sight) is made")
}

// R1 (blind r2 #4b): a bot configured here whose start failed for good
// (processBots.newBot: a revoked token, a database error; a Telegram init
// whose errors may pass is tried again, the bot not marked meanwhile:
// HC2-79) never runs here and is not retried, so for the video pass it
// counts as not run here: the steward sweeps its videos at their own
// expiry, the one never linked an hour on, and a directory no record
// holds, and so for one whose rows have all gone, which only the store
// names. Its rows keep today's rule (run here: left alone, and no first
// sight recorded; HC2-47, the README's Storage). A bot that started is its
// own sweep's, and a failed one another process runs (seen within
// seenElsewhere) is that process's.
func TestOrphans_TheStewardSweepsTheVideosOfABotThatFailedToStart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name     string
		failed   bool
		seen     time.Duration // last seen this long before the pass; 0: never
		swept    bool
		withRows bool
	}{
		{"its start failed", true, 0, true, true},
		{"its start failed, last seen by this process before a restart", true, seenElsewhere + time.Hour, true, true},
		{"its start failed, no row of it left", true, seenElsewhere + time.Hour, true, false},
		{"it started", false, 0, false, true},
		{"its start failed, but another process runs it", true, time.Hour, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			steward, _ := businessVideoBot(t)
			_ = captureInfo(t)
			_ = captureErrors(t)
			dir := t.TempDir()
			writeBotConfig(t, dir, "running.json", steward.config.ID, "tok-running", true, "")
			writeBotConfig(t, dir, "second.json", "second_bot", "tok-second", true, "")
			configs, notRun, err := loadConfigDir(dir)
			require.NoError(t, err)
			shared := newProcessBots(configs, notRun)
			steward.orphans = shared.orphans
			require.True(t, steward.orphans.claim(steward))
			orphanBotRecord(t, steward, 60, "second_bot")
			o := standIn(steward, 60, "second_bot")
			ov := giveOrphanVideos(t, steward, o)
			old := rowOfBot(t, steward, 60, "a row 100 days old", 100*day)

			second := configs[slices.IndexFunc(configs, func(c BotConfig) bool { return c.ID == "second_bot" })]
			var failing atomic.Bool
			failing.Store(c.failed)
			require.NoError(t, steward.db.Callback().Query().Before("gorm:query").Register("test:fail_start", func(db *gorm.DB) {
				if failing.Load() && db.Statement.Table == "bot_models" {
					_ = db.AddError(errors.New("database is locked"))
				}
			}))
			t.Cleanup(func() { _ = steward.db.Callback().Query().Remove("test:fail_start") })
			started, err := shared.newBot(context.Background(), steward.db, second, steward.clock, steward.tgBot)
			failing.Store(false)
			if c.failed {
				require.Error(t, err, "its start fails")
			} else {
				require.NoError(t, err)
				require.Equal(t, uint(60), started.botID)
			}
			if !c.withRows {
				require.NoError(t, steward.db.Unscoped().Where("bot_id = ?", 60).Delete(&Message{}).Error)
			}
			pastVideoExpiry(steward)
			if c.seen > 0 {
				seenAgo(t, steward, 60, c.seen)
			}

			steward.sweepOrphanBots(context.Background())

			if c.swept && !c.withRows {
				requireVideoGone(t, o, ov.linked, "its row gone")
			} else if c.swept {
				requireEvicted(t, o, ov.linked, "past its expiry")
				requireVideoGone(t, o, ov.unlinked, "never linked, an hour on")
				_, err := os.Lstat(ov.stray)
				assert.ErrorIs(t, err, fs.ErrNotExist, "a directory no record holds goes")
			} else {
				requireVideoKept(t, o, ov.linked)
				requireVideoKept(t, o, ov.unlinked)
				_, err := os.Lstat(ov.stray)
				assert.NoError(t, err, "its directories are its own sweep's, or the other process's")
			}
			if c.withRows {
				requireKept(t, steward, ov.row, old)
			}
			if c.seen == 0 {
				assert.Nil(t, lastSeenOf(t, steward, 60), "no first sight is recorded of a bot configured here")
			}
		})
	}
}

// R1 (blind r2 #4b): a start's failure is recorded on main's goroutines
// while the steward's reads it (run under -race).
func TestOrphans_AFailedStartIsRecordedAsTheStewardReads(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	configs := make([]BotConfig, 0, 20)
	for i := range 20 {
		configs = append(configs, BotConfig{ID: fmt.Sprintf("bot_%d", i)})
	}
	o := newOrphanSweep(configs, configsNotRun{})
	now := time.Now()
	var wg sync.WaitGroup
	for _, c := range configs {
		wg.Go(func() { o.startFailed(c.ID) })
	}
	wg.Go(func() {
		for range 200 {
			for _, c := range configs {
				_ = o.videosUnrun(orphanBot{id: 1, identifier: c.ID}, now)
			}
		}
	})
	wg.Wait()
	for _, c := range configs {
		assert.True(t, o.videosUnrun(orphanBot{id: 1, identifier: c.ID}, now), "%s failed to start: not run here for its videos", c.ID)
		assert.False(t, o.unrun(orphanBot{id: 1, identifier: c.ID}, now), "%s: its rows keep today's rule", c.ID)
	}
}

// E1 (blind #2, P3's database reset): the steward removes a bot's
// directory in the store that no bot record owns, as a database reset
// leaves one, once no live video of that bot's holds it; never following a
// link at its place, and never the directory of a bot that has a record
// (the steward's own among them), nor an entry not named as a bot.
func TestOrphans_AStoreDirectoryNoBotOwnsGoes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	steward, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	dir := t.TempDir()
	writeBotConfig(t, dir, "running.json", steward.config.ID, "tok-running", true, "")
	stewardOf(t, steward, dir)
	root := storeRootOf(t, steward)
	own, _ := videoRowFrom(t, steward, shopChat, customer, 10)
	plant := func(name string) string {
		p := filepath.Join(root, name, "8001_0", "v1")
		require.NoError(t, os.MkdirAll(p, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(p, "video.mp4"), []byte("left by a reset"), 0o600))
		return filepath.Join(root, name)
	}
	reset := plant("77")
	notABot := plant("notabot")
	held := saveTestVideo(t, standIn(steward, 78, "#78"), privateChat, 5, 16) // a live video of a bot no record names
	victim := filepath.Join(t.TempDir(), "elsewhere")
	require.NoError(t, os.MkdirAll(victim, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(victim, "keep.txt"), []byte("not the store's"), 0o600))
	link := filepath.Join(root, "79")
	symlinkOrSkip(t, victim, link)
	steward.noteServerTime(steward.clock.Now())

	steward.sweepOrphanBots(context.Background())

	for _, p := range []string{reset, link} {
		_, err := os.Lstat(p)
		assert.ErrorIs(t, err, fs.ErrNotExist, "%s goes", p)
	}
	_, err := os.Stat(filepath.Join(victim, "keep.txt"))
	assert.NoError(t, err, "what the link pointed to stays")
	_, err = os.Stat(notABot)
	assert.NoError(t, err, "an entry not named as a bot is not the steward's to judge")
	requireVideoKept(t, steward, held, "a live video holds its bot's directory")
	requireVideoKept(t, steward, own)

	pastVideoExpiry(steward)
	steward.sweepOrphanBots(context.Background())
	_, err = os.Lstat(filepath.Join(root, "78"))
	assert.ErrorIs(t, err, fs.ErrNotExist, "once its video has expired")
	requireVideoKept(t, steward, own, "the steward's own: its own sweep's")

	// A bot record made since the steward read them (another process
	// starting that bot) keeps the directory: the removal looks again.
	starting := plant("81")
	orphanBotRecord(t, steward, 81, "starting_bot")
	standIn(steward, 81, "#81").removeUnownedVideoDir()
	_, err = os.Stat(starting)
	assert.NoError(t, err, "a bot record names it now")
}

// A4, A6: a video past its expiry (retention_hours on, by the earlier of
// the bot's clock and Telegram's) loses its file and its path; its record
// stays, linked, and its lookups read expired. A fresh one stays.
func TestSweepExpiredVideos(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	clock := b.clock.(*MockClock)
	old, _ := linkedTestVideo(t, b, privateChat, 10)
	clock.Advance(time.Duration(b.video.RetentionHours)*time.Hour - time.Minute)
	fresh, _ := linkedTestVideo(t, b, privateChat, 11)
	clock.Advance(2 * time.Minute)

	n, err := b.sweepExpiredVideos()
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	requireEvicted(t, b, old) // as an eviction leaves it
	requireVideoKept(t, b, fresh)

	n, err = b.sweepExpiredVideos()
	require.NoError(t, err)
	assert.Zero(t, n, "nothing more to sweep")
}

// G1: what the sweep deletes by age waits for Telegram's time, and goes by
// the earlier clock: a host clock jumped ahead expires nothing early.
func TestSweepVideos_AgeGoesByTheEarlierClock(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	clock := b.clock.(*MockClock)
	v, _ := linkedTestVideo(t, b, privateChat, 10)
	unlinked := saveTestVideo(t, b, privateChat, 11, 8)

	clock.Jump(time.Duration(b.video.RetentionHours+1) * time.Hour) // the host's clock alone
	b.sweepVideos()
	requireVideoKept(t, b, v, "Telegram's time says it is not old")
	requireVideoKept(t, b, unlinked)

	b.serverTime = &serverTime{} // no Telegram time yet
	clock.Advance(time.Duration(b.video.RetentionHours+1) * time.Hour)
	b.sweepVideos()
	requireVideoKept(t, b, v, "no Telegram time: nothing goes by age")
	requireVideoKept(t, b, unlinked)

	b.noteServerTime(clock.Now())
	b.sweepVideos()
	requireEvicted(t, b, v)
	requireVideoGone(t, b, unlinked)
}

// E8 (scoped m3, MS10): a link planted at a live video's own place, its
// directory swapped for it, goes as a link: what a live record names is
// kept only while it is a directory of the store's, and nothing there is
// followed. What the link points to stays.
func TestSweepVideos_ALinkAtALiveVideosPlaceGoes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	_ = captureInfo(t)
	v, _ := linkedTestVideo(t, b, privateChat, 10)
	target := t.TempDir()
	victim := filepath.Join(target, "video.mp4")
	require.NoError(t, os.WriteFile(victim, []byte("elsewhere"), 0o600))
	place := filepath.Dir(v.Path)
	require.NoError(t, os.RemoveAll(place))
	symlinkOrSkip(t, target, place)

	b.sweepVideoDirs()

	_, err := os.Lstat(place)
	assert.ErrorIs(t, err, fs.ErrNotExist, "the link goes")
	data, err := os.ReadFile(victim)
	require.NoError(t, err, "what it pointed to stays")
	assert.Equal(t, "elsewhere", string(data))
}

// A4: the hourly sweep is a backstop for every delete that missed a video:
// one whose row is gone, or deleted for good and kept for its uploads; one
// never linked, an hour after its save (longer than any prepare); and a
// video directory with no live record (a crash between the file and the
// record, an evicted or deleted video whose directory stayed), a link
// planted among them going as a link. A soft-deleted row's video (a
// /clear) stays to expire; a fresh unlinked one, a live one, and another
// bot's directory stay. A conversation left with no video loses its
// directory.
func TestSweepVideos_TheBackstop(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	clock := b.clock.(*MockClock)
	goneRowVideo, goneRow := linkedTestVideo(t, b, privateChat, 10)
	keptRowVideo, keptRow := linkedTestVideo(t, b, privateChat, 11)
	clearedVideo, clearedRow := linkedTestVideo(t, b, privateChat, 12)
	live, _ := linkedTestVideo(t, b, privateChat, 13)
	oldUnlinked := saveTestVideo(t, b, otherChat, 14, 8)
	require.NoError(t, b.db.Unscoped().Delete(&Message{}, goneRow.ID).Error) // behind every hook's back
	require.NoError(t, b.db.Delete(&Message{}, keptRow.ID).Error)
	require.NoError(t, b.db.Create(&FileCleanup{BotID: b.botID, FileID: "file_sheet", MessageID: keptRow.ID, KeptRow: true}).Error)
	require.NoError(t, b.db.Delete(&Message{}, clearedRow.ID).Error)
	clock.Advance(time.Hour + time.Minute)
	freshUnlinked := saveTestVideo(t, b, otherChat, 15, 8)

	root, bot := storeRootOf(t, b), strconv.FormatUint(uint64(b.botID), 10)
	crashed := filepath.Join(root, bot, videoConvDir(privateChat), "v99", "video.mp4") // no record
	require.NoError(t, os.MkdirAll(filepath.Dir(crashed), 0o700))
	require.NoError(t, os.WriteFile(crashed, []byte("left by a crash"), 0o600))
	stale := filepath.Join(root, bot, videoConvDir(convKey{chatID: 77}), "v1", "video.mp4") // a conversation with no record left
	require.NoError(t, os.MkdirAll(filepath.Dir(stale), 0o700))
	require.NoError(t, os.WriteFile(stale, []byte("stale"), 0o600))
	evicted, _ := linkedTestVideo(t, b, privateChat, 16)
	require.NoError(t, b.db.Model(&Video{}).Where("id = ?", evicted.ID).UpdateColumn("path", "").Error) // its directory stayed
	otherBot := filepath.Join(root, strconv.FormatUint(uint64(b.botID)+1, 10), "1_0", "v1", "video.mp4")
	require.NoError(t, os.MkdirAll(filepath.Dir(otherBot), 0o700))
	require.NoError(t, os.WriteFile(otherBot, []byte("another bot's"), 0o600))

	b.sweepVideos()

	requireVideoGone(t, b, goneRowVideo, "its row gone")
	requireVideoGone(t, b, keptRowVideo, "its row deleted for good, kept for its upload")
	requireVideoGone(t, b, oldUnlinked, "never linked, an hour on")
	requireVideoKept(t, b, clearedVideo, "a /clear leaves it to expire")
	requireVideoKept(t, b, freshUnlinked, "being prepared")
	requireVideoKept(t, b, live)
	for _, p := range []string{filepath.Dir(crashed), filepath.Dir(filepath.Dir(stale)), filepath.Dir(evicted.Path)} {
		_, err := os.Lstat(p)
		assert.True(t, errors.Is(err, fs.ErrNotExist), "%s goes: %v", p, err)
	}
	_, err := os.Stat(otherBot)
	assert.NoError(t, err, "another bot's directory is its own sweep's")
	_, err = os.Stat(filepath.Dir(filepath.Dir(goneRowVideo.Path)))
	assert.NoError(t, err, "the conversation's directory stays while it holds a video")

	t.Run("a planted link goes as a link", func(t *testing.T) {
		target := t.TempDir()
		victim := filepath.Join(target, "v1", "video.mp4")
		require.NoError(t, os.MkdirAll(filepath.Dir(victim), 0o700))
		require.NoError(t, os.WriteFile(victim, []byte("elsewhere"), 0o600))
		atConv := filepath.Join(root, bot, "8888_0")
		symlinkOrSkip(t, target, atConv)
		atRef := filepath.Join(filepath.Dir(filepath.Dir(live.Path)), "v98")
		symlinkOrSkip(t, filepath.Join(target, "v1"), atRef)
		b.sweepVideos()
		for _, l := range []string{atConv, atRef} {
			_, err := os.Lstat(l)
			assert.True(t, errors.Is(err, fs.ErrNotExist), "the link %s goes: %v", l, err)
		}
		data, err := os.ReadFile(victim)
		require.NoError(t, err, "what it pointed to stays")
		assert.Equal(t, "elsewhere", string(data))
		requireVideoKept(t, b, live)
	})
}

// onFirstLiveRead runs f, once, as the directory sweep reads the live
// videos (its first read of the videos table that selects their refs):
// before that read (gorm:query), or right after it, its rows read.
func onFirstLiveRead(t *testing.T, b *Bot, after bool, f func()) {
	t.Helper()
	var once sync.Once
	var inside atomic.Bool
	hook := func(db *gorm.DB) {
		if inside.Load() || db.Statement.Table != "videos" || !slices.Contains(db.Statement.Selects, "ref") {
			return
		}
		once.Do(func() {
			inside.Store(true)
			defer inside.Store(false)
			f()
		})
	}
	query := b.db.Callback().Query()
	if after {
		require.NoError(t, query.After("gorm:query").Register("test:first_live_read", hook))
	} else {
		require.NoError(t, query.Before("gorm:query").Register("test:first_live_read", hook))
	}
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:first_live_read") })
}

// E5 (scoped r2 m-4, SM11): the directory sweep reads the records stored
// since, and removes a directory no live video holds, only while it holds
// videoRefMu, its conversation's own hold: so no save, which reserves its
// ref and makes its directory under that lock, runs between the sweep's
// last look and its removal. Each removal and re-read here checks, with
// TryLock, that the lock is held.
func TestSweepVideoDirs_RemovesUnderTheStoresLock(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	_ = captureInfo(t)
	k := convKey{chatID: 777030}
	live := saveTestVideo(t, b, k, 10, 8)
	stray := filepath.Join(storeRootOf(t, b), strconv.FormatUint(uint64(b.botID), 10), videoConvDir(k), "v9")
	require.NoError(t, os.MkdirAll(stray, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(stray, "video.mp4"), []byte("no record"), 0o600))
	var unlocked []string
	var mu sync.Mutex
	checkHeld := func(what string) {
		if b.videoRefMu.TryLock() {
			b.videoRefMu.Unlock()
			mu.Lock()
			unlocked = append(unlocked, what)
			mu.Unlock()
		}
	}
	prev := videoRemoveAll
	t.Cleanup(func() { videoRemoveAll = prev })
	videoRemoveAll = func(dir *os.Root, name string) error {
		checkHeld("the removal of " + name)
		return prev(dir, name)
	}
	var rereads atomic.Int32
	require.NoError(t, b.db.Callback().Row().Before("gorm:row").Register("test:reread_locked", func(db *gorm.DB) {
		if strings.Contains(db.Statement.SQL.String(), "FROM videos NOT INDEXED WHERE id > ?") {
			rereads.Add(1)
			checkHeld("the read of the records stored since")
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Row().Remove("test:reread_locked") })

	b.sweepVideoDirs()

	_, err := os.Lstat(stray)
	require.ErrorIs(t, err, fs.ErrNotExist, "the directory no live video holds goes")
	requireVideoKept(t, b, live)
	require.NotZero(t, rereads.Load(), "the records stored since were read again")
	assert.Empty(t, unlocked, "each ran under videoRefMu")
}

// E2 (scoped r2 SE2c, m-4's SM7): a save's look at its item (itemDeleted)
// is exact, by the item and its whole conversation, connection and topic
// included: a trim owed of item 21 of an album refuses a save of 21 alone,
// not one of 22 nor of 21 in another conversation; an unread deletion owed
// of 30 refuses 30 in its own conversation alone; a tombstone of 40, 40 in
// its own; and a trim owed in one topic of a forum refuses that topic's
// save alone, not the forum's general topic's nor another topic's.
func TestSaveVideo_TheItemTestIsExact(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	other := convKey{businessConnectionID: "bc1", chatID: 8002}
	topic := convKey{chatID: -100777, threadID: 5}
	b.owe(shopChat, owedTrim, []uint{777}, owedWrite{gone: map[int]bool{21: true}})
	b.owe(other, owedUnread, []uint{30}, owedWrite{gone: map[int]bool{30: true}})
	b.buryMessages(shopChat, []int{40})
	b.owe(topic, owedTrim, []uint{778}, owedWrite{gone: map[int]bool{50: true}})
	for _, c := range []struct {
		k       convKey
		id      int
		refused bool
	}{
		{shopChat, 21, true}, {shopChat, 22, false}, {other, 21, false}, {topic, 21, false},
		{shopChat, 30, false}, {other, 30, true}, {shopChat, 40, true}, {other, 40, false}, {shopChat, 41, false},
		{convKey{businessConnectionID: "bc2", chatID: customer.ID}, 40, false},
		{topic, 50, true}, {convKey{chatID: -100777}, 50, false}, {convKey{chatID: -100777, threadID: 6}, 50, false},
	} {
		_, err := b.saveVideo(c.k, c.id, "video", videoBytes(8), mp4Probe())
		if c.refused {
			assert.ErrorIs(t, err, errItemDeleted, "item %d in %v is refused", c.id, c.k)
		} else {
			assert.NoError(t, err, "item %d in %v is saved", c.id, c.k)
		}
	}
}

// E5 (blind #3/P4, scoped m6): the directory sweep looks again, under
// videoRefMu, at what it removes. An entry listed as no directory (a stray
// file at a conversation's place) that a save has made that conversation's
// directory by then stays, with the live video in it. A stray ref directory
// (no record, as a database reset leaves one) that a save of the same ref
// has made again after the sweep read the live videos stays too: the sweep
// reads the records stored since, under the lock, before it removes.
func TestSweepVideoDirs_LooksAgainBeforeItRemoves(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name  string
		after bool
		plant func(t *testing.T, conv string)
		clear func(conv string)
	}{
		{"a stray file made a conversation's directory meanwhile", false,
			func(t *testing.T, conv string) {
				require.NoError(t, os.WriteFile(conv, []byte("not a directory"), 0o600))
			},
			func(conv string) { _ = os.Remove(conv) }},
		{"a stray ref directory saved again meanwhile", true,
			func(t *testing.T, conv string) {
				stray := filepath.Join(conv, "v1", "video.mp4")
				require.NoError(t, os.MkdirAll(filepath.Dir(stray), 0o700))
				require.NoError(t, os.WriteFile(stray, []byte("left by a database reset"), 0o600))
			},
			func(string) {}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := videoTestBot(t)
			oneConnection(t, b)
			_ = captureInfo(t)
			_ = captureErrors(t)
			other := saveTestVideo(t, b, otherChat, 10, 8) // the bot's directory, and a live video
			conv := filepath.Join(storeRootOf(t, b), strconv.FormatUint(uint64(b.botID), 10), videoConvDir(privateChat))
			c.plant(t, conv)
			var saved Video
			onFirstLiveRead(t, b, c.after, func() {
				c.clear(conv)
				v, err := b.saveVideo(privateChat, 11, "video", videoBytes(8), mp4Probe())
				require.NoError(t, err)
				saved = v
			})

			b.sweepVideoDirs()

			require.NotZero(t, saved.ID, "the save meanwhile went through")
			requireVideoKept(t, b, saved, "a live video's directory stays")
			requireVideoKept(t, b, other)
		})
	}
}

// storedConvVideos is how many video records of b's conversation k holds,
// tombstones included.
func storedConvVideos(t *testing.T, b *Bot, k convKey) int64 {
	t.Helper()
	scope, args := b.videoScope(k)
	var n int64
	require.NoError(t, b.db.Unscoped().Model(&Video{}).Where(scope, args...).Count(&n).Error)
	return n
}

// E3 (scoped F3/ST1, blind #6; ruling R2): a conversation's tombstone goes
// once the conversation has no message row in any state and no live video:
// nothing can name an old ref of its own any more, and a save there starts
// again at v1. One whose every row retention swept keeps nothing. A row
// soft-deleted (a /clear) or kept for its uploads, or a video recorded and
// not deleted (one being prepared), keeps it; no other conversation's rows
// do: not another topic's, another connection's, nor another bot's in the
// same chat.
func TestSweepVideos_ATombstoneGoesWithItsConversation(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("its rows swept by retention", func(t *testing.T) {
		b, _ := businessVideoBot(t)
		_ = captureInfo(t)
		days := 90
		b.config.RetentionDays = &days
		k := convKey{businessConnectionID: "bc1", chatID: 777001}
		old := rowAged(t, b, k, 777001, "OLD video", 91*day, nil)
		v := saveTestVideo(t, b, k, 10, 16)
		require.NoError(t, b.linkVideoToMessage(v.ID, old.ID))
		swept, _ := b.sweepRetention(context.Background())
		require.Equal(t, 1, swept)
		require.True(t, videoRecord(t, b, v.ID).DeletedAt.Valid, "its tombstone, the conversation's highest ref")

		b.sweepVideos()
		assert.Zero(t, storedConvVideos(t, b, k), "the tombstone goes with its conversation")
		assert.Equal(t, "v1", saveTestVideo(t, b, k, 11, 16).Ref, "a save there starts again at v1")
	})
	for name, keep := range map[string]func(t *testing.T, b *Bot, k convKey){
		"a row soft-deleted": func(t *testing.T, b *Bot, k convKey) {
			row := b.createMessage(k, customer.ID, "customer", "user", "", true)
			require.NoError(t, b.storeMessage(&row))
			require.NoError(t, b.db.Delete(&Message{}, row.ID).Error)
		},
		"a row kept for its uploads": func(t *testing.T, b *Bot, k convKey) {
			row := b.createMessage(k, customer.ID, "customer", "user", "", true)
			require.NoError(t, b.storeMessage(&row))
			require.NoError(t, b.db.Delete(&Message{}, row.ID).Error)
			require.NoError(t, b.db.Create(&FileCleanup{BotID: b.botID, FileID: "file_sheet", MessageID: row.ID, KeptRow: true}).Error)
		},
		"a video being prepared": func(t *testing.T, b *Bot, k convKey) { saveTestVideo(t, b, k, 20, 8) },
	} {
		t.Run("kept by "+name, func(t *testing.T) {
			b := videoTestBot(t)
			_ = captureInfo(t)
			k := convKey{chatID: 777002}
			v := saveTestVideo(t, b, k, 10, 16)
			require.NoError(t, b.deleteVideos([]Video{v}))
			keep(t, b, k)
			b.sweepVideos()
			assert.True(t, videoRecord(t, b, v.ID).DeletedAt.Valid, "its tombstone stays")
			assert.NotEqual(t, "v1", saveTestVideo(t, b, k, 30, 8).Ref, "v1 is never given again there")
		})
	}
	t.Run("no other conversation's rows keep it", func(t *testing.T) {
		b := videoTestBot(t)
		_ = captureInfo(t)
		k := convKey{chatID: 777003}
		v := saveTestVideo(t, b, k, 10, 16)
		require.NoError(t, b.deleteVideos([]Video{v}))
		for _, other := range []convKey{{chatID: 777003, threadID: 5}, {businessConnectionID: "bc2", chatID: 777003}} {
			row := b.createMessage(other, customer.ID, "customer", "user", "", true)
			require.NoError(t, b.storeMessage(&row))
		}
		another := b.createMessage(k, customer.ID, "customer", "user", "", true)
		require.NoError(t, b.storeMessage(&another))
		require.NoError(t, b.db.Model(&Message{}).Where("id = ?", another.ID).Update("bot_id", b.botID+100).Error) // another bot's
		b.sweepVideos()
		assert.Zero(t, storedConvVideos(t, b, k))
	})
}

// keptTombstones stores n tombstones of bot botID, each of a conversation
// of its own that a message row keeps (E3), in the order of their ids, and
// returns their conversations.
func keptTombstones(t *testing.T, b *Bot, botID uint, n int) []convKey {
	t.Helper()
	return tombstonesAt(t, b, botID, 6_100_000, n, true)
}

// tombstonesAt stores n tombstones of bot botID, each of a conversation of
// its own, chats from base on, in the order of their ids; with kept, a
// message row keeps each conversation (E3), and without, each may go. It
// returns their conversations.
func tombstonesAt(t *testing.T, b *Bot, botID uint, base int64, n int, kept bool) []convKey {
	t.Helper()
	convs := make([]convKey, 0, n)
	videos := make([]Video, 0, n)
	rows := make([]Message, 0, n)
	for i := range n {
		k := convKey{chatID: base + int64(i)}
		v := Video{BotID: botID, ChatID: k.chatID, Ref: "v1"}
		v.CreatedAt, v.UpdatedAt, v.ExpiresAt = videoTombstoneTime, videoTombstoneTime, videoTombstoneTime
		v.DeletedAt.Time, v.DeletedAt.Valid = videoTombstoneTime, true
		row := b.createMessage(k, customer.ID, "customer", "user", "", true)
		row.BotID = botID
		convs, videos, rows = append(convs, k), append(videos, v), append(rows, row)
	}
	require.NoError(t, b.db.CreateInBatches(videos, 200).Error)
	if kept {
		require.NoError(t, b.db.CreateInBatches(rows, 200).Error)
	}
	return convs
}

// tombstoneReads records the tombstones' sweep's chunk reads of bot
// botID's tombstones (the SQL, with its values) until the test ends.
func tombstoneReads(t *testing.T, b *Bot, botID uint) *[]*gorm.Statement {
	t.Helper()
	var reads []*gorm.Statement
	var mu sync.Mutex
	require.NoError(t, b.db.Callback().Query().After("gorm:query").Register("test:tombstone_reads", func(db *gorm.DB) {
		sql := db.Statement.SQL.String()
		if db.Statement.Table == "videos" && strings.Contains(sql, "deleted_at IS NOT NULL AND id > ?") && len(db.Statement.Vars) > 0 &&
			fmt.Sprint(db.Statement.Vars[0]) == strconv.FormatUint(uint64(botID), 10) {
			mu.Lock()
			defer mu.Unlock()
			reads = append(reads, &gorm.Statement{SQL: db.Statement.SQL, Vars: slices.Clone(db.Statement.Vars)})
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:tombstone_reads") })
	return &reads
}

// E3 (scoped r2 m-3): the tombstones' sweep walks the bot's tombstones by
// rowid, off idx_videos_bot_message (a tombstone links to no row), each
// chunk read taking those after the last one it read: none scans and
// sorts every video of the bot's, as round 2's did (USE TEMP B-TREE FOR
// ORDER BY), a pass taking 1.6 s at 100,000 tombstones whose
// conversations keep rows (probes/task3-r3/runs/j6_*.log).
func TestSweepVideos_TombstonesAreReadByRowid(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	_ = captureInfo(t)
	keptTombstones(t, b, b.botID, 3)
	reads := tombstoneReads(t, b, b.botID)

	b.sweepVideoTombstones()

	require.NotEmpty(t, *reads)
	for _, read := range *reads {
		var plan []struct {
			ID, Parent, Notused int
			Detail              string
		}
		require.NoError(t, b.db.Raw("EXPLAIN QUERY PLAN "+read.SQL.String(), read.Vars...).Scan(&plan).Error)
		var details []string
		for _, p := range plan {
			details = append(details, p.Detail)
		}
		got := strings.Join(details, "; ")
		assert.Contains(t, got, "USING INDEX idx_videos_bot_message (bot_id=? AND message_id=? AND rowid>?)", read.SQL.String())
		assert.NotContains(t, got, "TEMP B-TREE", read.SQL.String())
	}
}

// E3 (scoped r2 m-3): a pass of the tombstones' sweep reads
// videoSweepChunks chunks at most, the next pass going on after them, and
// once the walk passes the bot's last tombstone, the next starts again
// from its first: so a tombstone that may go is reached however many kept
// ones come before it, for a bot this process runs and for one only the
// steward sweeps, through a stand-in made afresh each pass.
func TestSweepVideos_TombstonesAreWalkedAPassAtATime(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	prev := videoTombstoneChunk
	t.Cleanup(func() { videoTombstoneChunk = prev })
	videoTombstoneChunk = 2
	for _, byTheSteward := range []bool{false, true} {
		t.Run(fmt.Sprintf("by the steward: %v", byTheSteward), func(t *testing.T) {
			b, _ := businessVideoBot(t)
			_ = captureInfo(t)
			_ = captureErrors(t)
			owner, pass := b, b.sweepVideoTombstones
			if byTheSteward {
				dir := t.TempDir()
				writeBotConfig(t, dir, "running.json", b.config.ID, "tok-running", true, "")
				stewardOf(t, b, dir)
				orphanBotRecord(t, b, 60, "orphan_bot")
				seenAgo(t, b, 60, seenElsewhere+time.Hour) // no process runs it; seen once, so no first sight is stamped (m-7)
				owner = standIn(b, 60, "orphan_bot")
				b.noteServerTime(b.clock.Now())
				pass = func() { b.sweepOrphanBots(context.Background()) }
			}
			kept := keptTombstones(t, b, owner.botID, videoSweepChunks*videoTombstoneChunk+3)
			v := saveTestVideo(t, owner, convKey{chatID: 7_100_001}, 10, 8)
			require.NoError(t, owner.deleteVideos([]Video{v})) // its conversation has no row: its tombstone may go
			reads := tombstoneReads(t, b, owner.botID)

			pass()
			assert.Equal(t, videoSweepChunks, len(*reads), "a pass reads videoSweepChunks chunks at most")
			assert.NotZero(t, videoRecord(t, b, v.ID).ID, "its tombstone, past the first pass's chunks, stays for the next")
			pass()
			assert.Zero(t, videoRecord(t, b, v.ID).ID, "the next pass goes on after them, and deletes it")
			first := keptTombstoneOf(t, b, owner.botID, kept[0])
			require.NoError(t, b.db.Unscoped().Where("bot_id = ? AND chat_id = ?", owner.botID, kept[0].chatID).Delete(&Message{}).Error)
			pass()
			assert.Zero(t, videoRecord(t, b, first).ID, "past the last tombstone, the walk starts again from the first")
		})
	}
}

// Scoped r3 SJ6b (mutants SR3M21, SR3M22; J6): a chunk read that fails,
// and a chunk delete that fails, each leave the walk where it was: the
// next pass starts again at the failed chunk, so its tombstones that may go
// go then, and none is skipped until the walk wraps.
func TestSweepVideos_AFailedReadOrDeleteLeavesTheWalkWhereItWas(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	prev := videoTombstoneChunk
	t.Cleanup(func() { videoTombstoneChunk = prev })
	videoTombstoneChunk = 2
	for _, how := range []string{"read", "delete"} {
		t.Run(how, func(t *testing.T) {
			b, _ := businessVideoBot(t)
			_ = captureInfo(t)
			logged := captureErrors(t)
			kept := tombstonesAt(t, b, b.botID, 6_300_000, 4, true)  // chunks 1 and 2
			free := tombstonesAt(t, b, b.botID, 6_400_000, 2, false) // chunk 3: they may go
			tombstonesAt(t, b, b.botID, 6_500_000, 2*videoSweepChunks*videoTombstoneChunk, true)
			var n atomic.Int32
			var failing atomic.Bool
			failing.Store(true)
			if how == "read" {
				require.NoError(t, b.db.Callback().Query().After("gorm:query").Register("test:fail_tombstone_read", func(db *gorm.DB) {
					if failing.Load() && db.Statement.Table == "videos" &&
						strings.Contains(db.Statement.SQL.String(), "message_id = 0 AND deleted_at IS NOT NULL AND id >") && n.Add(1) == 3 {
						_ = db.AddError(errors.New("database is locked")) // chunk 3's read
					}
				}))
				t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:fail_tombstone_read") })
			} else {
				require.NoError(t, b.db.Callback().Raw().Before("gorm:raw").Register("test:fail_tombstone_delete", func(db *gorm.DB) {
					if failing.Load() && strings.Contains(db.Statement.SQL.String(), "DELETE FROM videos WHERE id IN") && n.Add(1) == 3 {
						_ = db.AddError(errors.New("database is locked")) // chunk 3's delete
					}
				}))
				t.Cleanup(func() { _ = b.db.Callback().Raw().Remove("test:fail_tombstone_delete") })
			}

			b.sweepVideoTombstones()

			failing.Store(false)
			assert.Contains(t, logged.String(), "video sweep:", "the failure is logged")
			assert.Equal(t, uint64(keptTombstoneOf(t, b, b.botID, kept[3])), b.videoTombstoneAfter.Load(),
				"the walk stays after chunk 2, the last that went through")
			for _, k := range free {
				assert.NotZero(t, keptTombstoneOf(t, b, b.botID, k), "chunk 3's tombstones stay for now")
			}
			b.sweepVideoTombstones()
			for _, k := range free {
				var ids []uint
				require.NoError(t, b.db.Unscoped().Model(&Video{}).Where("bot_id = ? AND chat_id = ?", b.botID, k.chatID).Pluck("id", &ids).Error)
				assert.Empty(t, ids, "the next pass deletes chunk 3's tombstones")
			}
		})
	}
}

// keptTombstoneOf is the record ID of bot botID's tombstone of conversation k.
func keptTombstoneOf(t *testing.T, b *Bot, botID uint, k convKey) uint {
	t.Helper()
	var ids []uint
	require.NoError(t, b.db.Unscoped().Model(&Video{}).Where("bot_id = ? AND chat_id = ?", botID, k.chatID).Pluck("id", &ids).Error)
	require.Len(t, ids, 1)
	return ids[0]
}

// E3: the tombstones' sweep, under videoRefMu, never makes concurrent saves
// in the conversation collide: each gets a ref of its own, one past the
// highest left, or v1 again once the tombstone has gone.
func TestSweepVideos_TombstonesGoWhileSavesRun(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	oneConnection(t, b)
	_ = captureInfo(t)
	k := convKey{chatID: 777010}
	scope, args := b.videoScope(k)
	for round := range 10 {
		const savers = 4
		refs, errs := make([]string, savers), make([]error, savers)
		var wg sync.WaitGroup
		wg.Go(func() {
			for range 20 {
				b.sweepVideoTombstones()
			}
		})
		for i := range savers {
			wg.Go(func() {
				v, err := b.saveVideo(k, 100*round+i+1, "video", videoBytes(8), mp4Probe())
				refs[i], errs[i] = v.Ref, err
			})
		}
		wg.Wait()
		for i := range savers {
			require.NoError(t, errs[i], "round %d", round)
		}
		slices.Sort(refs)
		require.Len(t, slices.Compact(refs), savers, "round %d: distinct refs %v", round, refs)
		var live []Video
		require.NoError(t, b.db.Where(scope, args...).Find(&live).Error)
		require.NoError(t, b.deleteVideos(live)) // a tombstone of the highest is left, for the next round's sweep
	}
}

// A4: the sweep runs as the bot starts, then every videoSweepInterval, on
// its own goroutine, which stops with the bot: when video is on, and when
// it is off but the bot still holds videos from when it was on.
func TestStart_SweepsVideos(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("video on: %v", on), func(t *testing.T) {
			b := videoTestBot(t)
			oneConnection(t, b)
			b.jobs = jobSchedule{videos: 10 * time.Millisecond}
			v, row := linkedTestVideo(t, b, privateChat, 10)
			later, laterRow := linkedTestVideo(t, b, privateChat, 11)
			require.NoError(t, b.db.Unscoped().Delete(&Message{}, row.ID).Error)
			if !on {
				b.video = nil // turned off since: its videos are still swept
			}
			b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(func() { cancel(); b.maintaining.Wait() })

			// deleted: its record a tombstone, or gone (a newer record
			// holding the highest ref), and its directory removed. The sweep
			// deletes the record first, then the directory, so the test waits
			// on both together (scoped m1: waiting on the record alone raced
			// the directory's removal).
			deleted := func(v Video) func() bool {
				return func() bool {
					var live int64
					if b.db.Model(&Video{}).Where("id = ?", v.ID).Count(&live).Error != nil || live != 0 {
						return false
					}
					_, err := os.Lstat(filepath.Dir(v.Path))
					return errors.Is(err, fs.ErrNotExist)
				}
			}

			b.Start(ctx)

			require.Eventually(t, deleted(v), 5*time.Second, 5*time.Millisecond)
			requireVideoGone(t, b, v)
			requireVideoKept(t, b, later)
			require.NoError(t, b.db.Unscoped().Delete(&Message{}, laterRow.ID).Error) // the next tick's
			require.Eventually(t, deleted(later), 5*time.Second, 5*time.Millisecond)
			requireVideoGone(t, b, later)
		})
	}
}
