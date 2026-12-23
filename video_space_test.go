package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// realVideoDisk is the read the bot itself makes, which TestMain replaces.
var realVideoDisk = readVideoDisk

// diskOf is the read of a disk with free bytes free that counts no inodes.
func diskOf(free uint64) diskSpace { return diskSpace{free: free, total: 1 << 40} }

// useVideoDisk makes every read of the video store's disk give what space
// holds, until the test ends.
func useVideoDisk(t *testing.T, space diskSpace) *atomic.Pointer[diskSpace] {
	t.Helper()
	var now atomic.Pointer[diskSpace]
	now.Store(&space)
	prev := readVideoDisk
	t.Cleanup(func() { readVideoDisk = prev })
	readVideoDisk = func(string) (diskSpace, error) { return *now.Load(), nil }
	return &now
}

const (
	diskLowLine  = "the video store's disk is nearly full"
	diskRoomLine = "the video store's disk has room again"
)

// saveBytes saves a video of n bytes as message tgID of the private chat.
func saveBytes(b *Bot, tgID, n int) error {
	_, err := b.saveVideo(privateChat, tgID, "video", videoBytes(n), mp4Probe())
	return err
}

// A video that would leave too little free on the store's disk is refused
// before anything is reserved: no record, no ref, no directory, the store's
// own included, and at the store's cap no other video evicted.
func TestSaveVideo_NearlyFullDiskReservesNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	b.videoRoot = filepath.Join(b.videoRoot, "data", "videos")
	b.videoCap = 100
	disk := useVideoDisk(t, diskOf(minVideoDiskFree))
	_ = captureWarnings(t)
	assert.ErrorIs(t, saveBytes(b, 10, 60), errVideoDiskLow)
	_, err := os.Stat(filepath.Dir(b.videoRoot))
	assert.ErrorIs(t, err, fs.ErrNotExist, "no directory made")

	disk.Store(&diskSpace{free: 1 << 40, total: 1 << 40})
	kept := linkedSizedVideo(t, b, privateChat, 11, 60)
	assert.Equal(t, "v1", kept.Ref, "the refusal took no ref")
	disk.Store(&diskSpace{free: minVideoDiskFree, total: 1 << 40})
	assert.ErrorIs(t, saveBytes(b, 12, 60), errVideoDiskLow)
	requireVideoKept(t, b, kept, "nothing evicted")
	var records int64
	require.NoError(t, b.db.Unscoped().Model(&Video{}).Count(&records).Error)
	assert.EqualValues(t, 1, records, "no record of either")
	entries, err := os.ReadDir(filepath.Dir(filepath.Dir(kept.Path)))
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

// A video is kept when it leaves exactly the floor, and not when it leaves
// a byte less; and with exactly the inodes of theirs, not with one fewer. A
// file system that counts no inodes has no floor of them.
func TestSaveVideo_DiskFloors(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const n = 64
	inodes := func(free, all uint64) diskSpace {
		return diskSpace{free: 1 << 40, total: 1 << 40, inodesFree: free, inodes: all}
	}
	for name, c := range map[string]struct {
		disk diskSpace
		kept bool
	}{
		"a byte over the floor":           {diskOf(minVideoDiskFree + n + 1), true},
		"exactly the floor":               {diskOf(minVideoDiskFree + n), true},
		"a byte under the floor":          {diskOf(minVideoDiskFree + n - 1), false},
		"the floor but for its own size":  {diskOf(minVideoDiskFree), false},
		"nothing free":                    {diskOf(0), false},
		"free without end":                {diskOf(math.MaxUint64), true},
		"an inode over their floor":       {inodes(minVideoInodesFree+1, 65536), true},
		"exactly the inodes' floor":       {inodes(minVideoInodesFree, 65536), true},
		"an inode under their floor":      {inodes(minVideoInodesFree-1, 65536), false},
		"no inode free":                   {inodes(0, 65536), false},
		"a file system with no inodes":    {inodes(0, 0), true},
		"no inodes counted, but no bytes": {diskSpace{total: 1 << 40}, false},
	} {
		t.Run(name, func(t *testing.T) {
			b := videoTestBot(t)
			_ = captureWarnings(t)
			useVideoDisk(t, c.disk)
			err := saveBytes(b, 10, n)
			if c.kept {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, errVideoDiskLow)
			}
		})
	}
}

// A user's video that finds the disk nearly full is a video that could not
// be processed: the model reads the note every failed video gets, and the
// video's own log line says why.
func TestVideoTurn_NearlyFullDiskGivesTheNote(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	logged := captureInfo(t)
	_ = captureWarnings(t)
	standInVideoTools(t)
	useVideoDisk(t, diskOf(minVideoDiskFree))
	files.put("v60", standInClip)
	b.handleUpdate(context.Background(), nil, privateVideo(60, "SECRET caption", models.Video{Duration: 5}))
	waitAllIdle(t, b)

	assert.EqualValues(t, 1, notedRows(t, b))
	require.Len(t, stub.requestBetas(), 1, "the message is answered")
	_, asked := stub.lastMessage(t, 0)
	assert.Contains(t, asked, videoFailed)
	assert.Empty(t, liveVideos(t, b, chatKey(ownerChat)))
	assert.Contains(t, logged.String(), "not watched: its save failed: saving a video of chat")
	assert.Contains(t, logged.String(), errVideoDiskLow.Error())
	assert.NotContains(t, logged.String(), "SECRET")
}

// The log says once that the disk is nearly full, however many videos are
// refused, once that there is room again, and so on each time. Room is room
// for a video of any size: a small one kept close to the floor says nothing.
func TestSaveVideo_NearlyFullDiskIsLoggedOnceEachTime(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	warned, info := captureWarnings(t), captureInfo(t)
	disk := useVideoDisk(t, diskOf(1<<40))
	id := 10
	save := func(space diskSpace, kept bool) {
		t.Helper()
		disk.Store(&space)
		id++
		assert.Equal(t, kept, saveBytes(b, id, 64) == nil)
	}
	logs := func(low, room int) {
		t.Helper()
		assert.Equal(t, low, strings.Count(warned.String(), diskLowLine))
		assert.Equal(t, room, strings.Count(info.String(), diskRoomLine))
	}
	save(diskOf(1<<40), true)
	logs(0, 0)
	for range 3 {
		save(diskOf(812<<20), false)
	}
	logs(1, 0)
	assert.Contains(t, warned.String(), "["+b.config.ID+"] [video] "+diskLowLine+": 812 MiB free, and a video is kept only if it leaves 1024 MiB\n")
	save(diskOf(minVideoDiskFree+maxVideoFileBytes-1), true)
	save(diskOf(812<<20), false)
	logs(1, 0)
	save(diskOf(minVideoDiskFree+maxVideoFileBytes), true)
	logs(1, 1)
	save(diskOf(1<<40), true)
	logs(1, 1)
	save(diskSpace{free: 1 << 40, total: 1 << 40, inodesFree: 7, inodes: 65536}, false)
	logs(2, 1)
	assert.Contains(t, warned.String(), "7 inodes free, and a video is kept only with 1024")
	save(diskOf(1<<40), true)
	logs(2, 2)
}

// Two bots, each with several videos saved at once: each bot logs its own
// line, once.
func TestSaveVideo_NearlyFullDiskWithTwoBotsAtOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a := videoTestBot(t)
	oneConnection(t, a) // and b's, which has the same database
	other := a.config
	other.ID = "other_bot"
	b, err := NewBot(context.Background(), a.db, other, a.clock, a.tgBot)
	require.NoError(t, err)
	b.noteServerTime(a.clock.Now())
	b.videoRoot, b.video = a.videoRoot, a.video
	warned, info := captureWarningsLocked(t), captureInfoLocked(t)
	disk := useVideoDisk(t, diskOf(0))
	saveAll := func(from int, kept bool) {
		var saves sync.WaitGroup
		for i := range 8 {
			for _, bot := range []*Bot{a, b} {
				saves.Go(func() { assert.Equal(t, kept, saveBytes(bot, from+i, 8) == nil) })
			}
		}
		saves.Wait()
	}
	saveAll(100, false)
	disk.Store(&diskSpace{free: 1 << 40, total: 1 << 40})
	saveAll(200, true)
	for _, bot := range []*Bot{a, b} {
		assert.Equal(t, 1, strings.Count(warned.String(), fmt.Sprintf("[%s] [video] %s", bot.config.ID, diskLowLine)))
		assert.Equal(t, 1, strings.Count(info.String(), fmt.Sprintf("[%s] [video] %s", bot.config.ID, diskRoomLine)))
	}
}

// When the disk's space cannot be read, or its file system gives no size,
// videos are kept, and the log says so once.
func TestSaveVideo_UnreadableDiskKeepsTheVideo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, read := range map[string]func(string) (diskSpace, error){
		"an error": func(string) (diskSpace, error) { return diskSpace{}, errors.New("not today") },
		"no size":  func(string) (diskSpace, error) { return diskSpace{}, nil },
	} {
		t.Run(name, func(t *testing.T) {
			b := videoTestBot(t)
			warned := captureWarnings(t)
			useVideoDisk(t, diskSpace{}) // puts the read back when the test ends
			readVideoDisk = read
			for id := range 3 {
				require.NoError(t, saveBytes(b, 10+id, 64))
			}
			assert.Equal(t, 1, strings.Count(warned.String(), "cannot be read, so videos are kept"))
			assert.NotContains(t, warned.String(), diskLowLine)
		})
	}
}

// A video whose message is deleted already is told as that, though the disk
// is nearly full, which is then not logged either.
func TestSaveVideo_DeletedMessageComesBeforeTheDisk(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	warned := captureWarnings(t)
	useVideoDisk(t, diskOf(0))
	b.buryMessages(shopChat, []int{21})
	_, err := b.saveVideo(shopChat, 21, "video", videoBytes(16), mp4Probe())
	assert.ErrorIs(t, err, errItemDeleted)
	assert.NotErrorIs(t, err, errVideoDiskLow)
	assert.NotContains(t, warned.String(), diskLowLine)
}

// The read is of the store's root, or of the nearest directory above it
// that is there, and gives what a disk can have. A name that is not there
// is told as such, which the walk up goes by.
func TestVideoDiskSpace_OfThisMachine(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := videoTestBot(t)
	there := b.videoRoot
	useVideoDisk(t, diskSpace{}) // puts the read back when the test ends
	var asked []string
	readVideoDisk = func(dir string) (diskSpace, error) {
		asked = append(asked, dir)
		return realVideoDisk(dir)
	}
	space, err := b.videoDiskSpace()
	require.NoError(t, err)
	assert.Equal(t, []string{there}, asked)
	assert.Greater(t, space.total, uint64(1<<20))
	assert.LessOrEqual(t, space.free, space.total)
	assert.Less(t, space.total, uint64(1<<60))
	assert.LessOrEqual(t, space.inodesFree, space.inodes)

	asked = nil
	b.videoRoot = filepath.Join(there, "data", "videos")
	missing, err := b.videoDiskSpace()
	require.NoError(t, err)
	assert.Equal(t, []string{b.videoRoot, filepath.Dir(b.videoRoot), there}, asked)
	assert.Equal(t, space.total, missing.total)
}

func TestBlocksBytes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assert.EqualValues(t, 3*4096, blocksBytes(3, 4096))
	assert.Equal(t, uint64(math.MaxUint64), blocksBytes(math.MaxUint64/2, 4096))
}
