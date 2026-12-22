package main

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"math/bits"
	"path/filepath"
	"sync"
)

// minVideoDiskFree is what a kept video leaves free, at least, on the file
// system the video store is on, which as a rule is the database's too: once
// that is full, the bots store no message either.
const minVideoDiskFree uint64 = 1 << 30

// minVideoInodesFree is the free inodes, at least, a video is kept with. A
// video takes two, its directory and its file, and its conversation's first
// up to three more; the database, its journals and the bot's logs take a
// few. So 1024 is room for hundreds of files more, and under 2% of the
// 65,536 that ext4 gives a disk of only 1 GiB: it refuses nothing on a disk
// that is not running out.
const minVideoInodesFree uint64 = 1024

// errVideoDiskLow: a video not kept as the store's disk is nearly full.
var errVideoDiskLow = errors.New("the video store's disk is nearly full")

// diskSpace is what a file system has: bytes free to this process, and all
// its bytes; inodes free, and all of them, 0 where it counts none.
type diskSpace struct{ free, total, inodesFree, inodes uint64 }

// readVideoDisk reads the space of the file system that holds a directory
// (readDiskSpace, each platform's own): a variable, so a test can say what
// is free.
var readVideoDisk = readDiskSpace

// videoDiskLog is what a bot has logged of its store's disk (roomForVideo).
type videoDiskLog struct {
	mu          sync.Mutex
	low, unread bool
}

// roomForVideo is errVideoDiskLow when a video of size bytes would leave
// under minVideoDiskFree free on the store's disk, or when under
// minVideoInodesFree of its inodes are free; a file system that counts no
// inodes has no such floor. When the space cannot be read there is room, as
// far as the bot can tell.
//
// It reserves nothing, so the videos being saved at once may together go
// under the floor by their sizes: each is maxVideoFileBytes at most, and
// the process saves maxVideoJobs at a time, a small part of the floor.
//
// The log says once that the disk is low, and once that there is room
// again, which is room for a video of any size: else, near the floor, large
// videos refused and small ones kept would each log a line in turn. That
// the space cannot be read it says once.
func (b *Bot) roomForVideo(size int64) error {
	space, err := b.videoDiskSpace()
	l := &b.videoDisk
	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil {
		if !l.unread {
			l.unread = true
			WarnLogger.Printf("[%s] [video] the free space of the video store's disk cannot be read, so videos are kept without that check: %v", b.config.ID, err)
		}
		return nil
	}
	inodesLow := space.inodes != 0 && space.inodesFree < minVideoInodesFree
	if inodesLow || space.free < minVideoDiskFree+uint64(size) {
		if !l.low {
			l.low = true
			has := fmt.Sprintf("%d MiB free, and a video is kept only if it leaves %d MiB", space.free>>20, minVideoDiskFree>>20)
			if inodesLow {
				has = fmt.Sprintf("%d inodes free, and a video is kept only with %d", space.inodesFree, minVideoInodesFree)
			}
			WarnLogger.Printf("[%s] [video] the video store's disk is nearly full: %s; videos are not kept until there is room", b.config.ID, has)
		}
		return errVideoDiskLow
	}
	if l.low && space.free >= minVideoDiskFree+maxVideoFileBytes {
		l.low = false
		InfoLogger.Printf("[%s] [video] the video store's disk has room again (%d MiB free): videos are kept", b.config.ID, space.free>>20)
	}
	return nil
}

// videoDiskSpace reads the space of the disk the store is on: at its root,
// or, before the first save has made that, at the nearest directory above
// it that is there. A file system that gives its size as 0 does not tell.
func (b *Bot) videoDiskSpace() (diskSpace, error) {
	dir, err := filepath.Abs(b.videoRootDir())
	if err != nil {
		return diskSpace{}, err
	}
	for {
		space, err := readVideoDisk(dir)
		if up := filepath.Dir(dir); errors.Is(err, fs.ErrNotExist) && up != dir {
			dir = up
			continue
		}
		if err == nil && space.total == 0 {
			err = errors.New("its file system reports no size")
		}
		return space, err
	}
}

// blocksBytes is n blocks of size bytes each, in bytes, or the most a
// uint64 holds: a network file system with no limit may report that many.
func blocksBytes(n, size uint64) uint64 {
	if over, sum := bits.Mul64(n, size); over == 0 {
		return sum
	}
	return math.MaxUint64
}
