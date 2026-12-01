package main

// Video Task 6 r2, P (decision 2 of 2026-11-26; blind Task 6 #1 and #4):
// video stickers take a job pool of their own, of one slot
// (stickerJobSlots), so a sticker never waits behind the long videos that
// hold the video jobs' slots; its wait has the same deadline, ending in
// the sticker's note. A video sticker is held to 512 KB (Telegram's are at
// most 256 KB): one Telegram says is larger is never asked for, and one
// whose download runs past the bound is refused; a note either way.

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Blind Task 6 P4, inverted: other conversations' video renders hold
// every video slot (the host's count: videoJobsFor); a video sticker in a
// third conversation is fetched, watched and answered meanwhile, and the
// videos keep their slots.
func TestVideoSticker_IsWatchedWhileVideosHoldEveryVideoSlot(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := stickerBot(t)
	tools := standInVideoTools(t)
	first, entered1, release1 := blockOnce(t)
	second, entered2, release2 := blockOnce(t)
	var renders atomic.Int32
	tools.inRender = func() {
		switch renders.Add(1) {
		case 1:
			first()
		case 2:
			second()
		}
	}
	files.put("v70", standInClip)
	files.put("v71", standInClip)
	var videos sync.WaitGroup
	videos.Add(1)
	go func() {
		defer videos.Done()
		b.handleUpdate(context.Background(), nil, privateVideo(70, "A", models.Video{Duration: 5}))
	}()
	await(t, entered1, "conversation A's render")
	if maxVideoJobs > 1 {
		videos.Add(1)
		go func() {
			defer videos.Done()
			b.handleUpdate(context.Background(), nil, shopVideo(71, "B", models.Video{Duration: 5}))
		}()
		await(t, entered2, "conversation B's render")
	} else {
		release2() // with one video job, the next render is the sticker's: it goes on
	}
	require.Len(t, videoJobSlots, maxVideoJobs, "every video slot is held")

	other := &models.User{ID: 5555, Username: "other", FirstName: "Other"}
	files.put("s72", standInClip)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 72,
			Chat: models.Chat{ID: other.ID, Type: models.ChatTypePrivate}, From: other, BusinessConnectionID: "bc1",
			Sticker: &models.Sticker{FileID: "s72", IsVideo: true, Emoji: "🙂", FileSize: len(standInClip)}}})
	}()
	await(t, done, "the sticker's update, while every video slot is held")

	assert.Equal(t, 1, files.gotten("s72"), "the sticker is fetched")
	assert.Equal(t, []string{"Video sticker (0:05, 6 frames; no lookups)"}, rowOf(t, b, convKey{businessConnectionID: "bc1", chatID: other.ID}, 72).ImageLabels,
		"and watched")
	assert.Len(t, stub.requestBetas(), 1, "and answered")
	assert.Len(t, videoJobSlots, maxVideoJobs, "the videos still hold their slots")
	release1()
	release2()
	awaitGroup(t, &videos, "the videos' updates")
	waitAllIdle(t, b)
	assert.Len(t, stub.requestBetas(), 1+maxVideoJobs)
	requireJobsFree(t, b)
}

// P: a video sticker is held to 512 KB. One Telegram says is larger is
// never asked for; one getFile names as larger is not downloaded; one
// whose download runs past the bound, though getFile named it small, is
// refused; each is a note on its message, and is answered from it. One at
// the bound is watched.
func TestVideoSticker_IsHeldTo512KB(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	big := bytes.Repeat([]byte{0x1A}, 600<<10)
	for _, c := range []struct {
		name     string
		size     int    // Telegram's word, on the sticker
		served   []byte // the download's bytes
		getFile  int64  // getFile's word, when not the bytes' length
		fetched  int
		note     string
		watching bool
	}{
		{"by Telegram's size", 600 << 10, standInClip, 0, 0, "[Video sticker 0.6 MB: not watched — over the 0.5 MB limit]", false},
		{"by getFile's size", 100, big, 0, 1, "[Video sticker 0.1 MB: not watched — over the 0.5 MB limit]", false},
		{"by the download itself", 100, big, 100, 1, "[Video sticker 0.1 MB: not watched — over the 0.5 MB limit]", false},
		{"at the bound", maxStickerDownloadBytes, bytes.Repeat([]byte{0x1A}, maxStickerDownloadBytes), 0, 1, "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, stub, _, files := stickerBot(t)
			standInVideoTools(t)
			files.put("s80", c.served)
			if c.getFile != 0 {
				files.mu.Lock()
				files.size["s80"] = c.getFile
				files.mu.Unlock()
			}
			b.handleUpdate(context.Background(), nil, stickerUpdate(80, c.size))
			waitAllIdle(t, b)

			row := rowOf(t, b, shopChat, 80)
			assert.Equal(t, c.fetched, files.gotten("s80"))
			require.Len(t, stub.requestBetas(), 1, "it is answered")
			if c.watching {
				assert.Equal(t, []string{"Video sticker (0:05, 6 frames; no lookups)"}, row.ImageLabels)
				assert.Nil(t, row.MediaNotes)
			} else {
				assert.Equal(t, []MediaNote{{TelegramMessageID: 80, Note: c.note}}, row.MediaNotes)
				assert.Nil(t, row.ImageFileIDs)
				assert.Equal(t, []string{"text:" + c.note, "text:Sent a sticker: 🙂"}, lastBlocks(t, stub, 0))
			}
			assert.Empty(t, storedFiles(t, videoTempRoot))
			requireJobsFree(t, b)
		})
	}
}

// P, W: a video sticker's wait for its pool's slot has the video jobs'
// deadline: past it, the sticker is noted "the bot was busy", never
// fetched, and answered from its note.
func TestVideoSticker_AWaitPastTheDeadlineIsANote(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := stickerBot(t)
	standInVideoTools(t)
	shortSlotWait(t, 300*time.Millisecond)
	release := holdSlots(t, stickerJobSlots)
	files.put("s73", standInClip)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, stickerUpdate(73, len(standInClip)))
	}()
	await(t, done, "the sticker's update")
	waitAllIdle(t, b)

	note := "[Video sticker 0.1 MB: not watched — the bot was busy]"
	row := rowOf(t, b, shopChat, 73)
	assert.Equal(t, []MediaNote{{TelegramMessageID: 73, Note: note}}, row.MediaNotes)
	assert.Zero(t, files.gotten("s73"), "never fetched")
	require.Len(t, stub.requestBetas(), 1, "answered")
	assert.Equal(t, []string{"text:" + note, "text:Sent a sticker: 🙂"}, lastBlocks(t, stub, 0))
	release()
	requireJobsFree(t, b)
}
