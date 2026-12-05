package main

// Video Task 6 r2, W (decision 2 of 2026-11-26): the wait for one of the
// process's video job slots has a deadline (videoSlotWait, 5 minutes). A
// video whose wait runs out is not watched, nor downloaded: a single
// video gets a note on its message, "the bot was busy", and its turn goes
// ahead; an album's item gets its not-watched picture with that label. No
// slot is left held, a cancelled wait still ends at once, and the slots go
// to their waiters first come, first served, up to each one's deadline.

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// shortSlotWait makes the slot wait's deadline d for the test.
func shortSlotWait(t *testing.T, d time.Duration) {
	t.Helper()
	prev := videoSlotWait
	videoSlotWait = d
	t.Cleanup(func() { videoSlotWait = prev })
}

// holdSlots takes every slot of slots for the test, as other chats' long
// videos would, and returns how to let them go (once, and never waiting:
// what is left of them then is let go; the test's end lets go of any still
// held).
func holdSlots(t *testing.T, slots chan struct{}) (release func()) {
	t.Helper()
	for range cap(slots) {
		slots <- struct{}{}
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			for range cap(slots) {
				select {
				case <-slots:
				default:
				}
			}
		})
	}
	t.Cleanup(release)
	return release
}

// W, both shapes: with every slot held past the deadline, a single video is
// noted "the bot was busy" and answered from its note; an album's video
// item is pictured with that label and the album answered. Neither is
// downloaded, and once the slots are let go none is left held.
func TestVideoJob_AWaitPastTheDeadlineIsBusy(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	busy := "[Video 0:05: not watched — the bot was busy]"
	t.Run("a single video", func(t *testing.T) {
		b, stub, _, files, _ := albumBot(t)
		shortSlotWait(t, 300*time.Millisecond)
		release := holdSlots(t, videoJobSlots)
		files.put("v40", standInClip)
		done := make(chan struct{})
		go func() {
			defer close(done)
			b.handleUpdate(context.Background(), nil, privateVideo(40, "what is this?", models.Video{Duration: 5}))
		}()
		await(t, done, "the busy video's update")
		waitAllIdle(t, b)

		row := rowOf(t, b, chatKey(ownerChat), 40)
		assert.Equal(t, []MediaNote{{TelegramMessageID: 40, Note: busy}}, row.MediaNotes, "a note on its message")
		assert.True(t, noteCounts(row, 40))
		assert.Nil(t, row.ImageFileIDs)
		assert.Zero(t, files.gotten("v40"), "nothing is downloaded")
		require.Len(t, stub.requestBetas(), 1, "its turn goes ahead")
		assert.Equal(t, []string{"text:" + busy, "text:what is this?"}, lastBlocks(t, stub, 0))
		release()
		requireJobsFree(t, b)
	})
	t.Run("an album's video item", func(t *testing.T) {
		b, stub, _, files, _ := albumBot(t, 30)
		shortSlotWait(t, 300*time.Millisecond)
		release := holdSlots(t, videoJobSlots)
		files.put("v31", standInClip)
		sendAlbum(t, b, stub, albumOf(false, 30, photoMedia(30, "and this?")), albumOf(false, 31, videoMedia(31, "", models.Video{Duration: 5})))

		row := albumRowOf(t, b, chatKey(ownerChat), 31)
		assert.Equal(t, []int{30, 31}, row.TelegramMessageIDs)
		assert.Equal(t, []string{"", busy}, row.ImageLabels, "its not-watched picture, so labelled")
		assert.Len(t, row.ImageFileIDs, 2)
		assert.Nil(t, row.MediaNotes, "never a note")
		assert.Zero(t, files.gotten("v31"), "nothing is downloaded")
		assert.True(t, uploadedWith(stub, placeholderJPEG()))
		release()
		requireJobsFree(t, b)
	})
}

// W: a wait for a slot whose update's context ends is over at once, long
// before its deadline, holding no slot, counting for no shutdown, and is no
// busy video.
func TestVideoJob_ACancelDuringTheSlotWaitEndsItAtOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	release := holdSlots(t, videoJobSlots)
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan error, 1)
	go func() {
		_, err := b.takeVideoSlot(ctx, chatKey(ownerChat), 1, false, videoPerson{id: owner.ID})
		got <- err
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	start := time.Now()
	err := await(t, got, "the cancelled wait")
	assert.Less(t, time.Since(start), time.Second, "at once")
	assert.ErrorIs(t, err, context.Canceled)
	assert.False(t, errors.Is(err, errVideoBusy))
	assert.Len(t, videoJobSlots, cap(videoJobSlots), "it took no slot")
	assert.Zero(t, b.videoJobsAtWork.open())
	release()
	requireJobsFree(t, b)
}

// W: the slots go to their waiters in the order they came, up to each one's
// deadline. With one slot, held, three waiters take it in turn, first come
// first served; and a waiter whose deadline passed leaves its place, so the
// slot let go just after goes to the one behind it, which came later.
func TestVideoJob_TheSlotsGoInOrderUpToTheDeadline(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	prev := videoJobSlots
	videoJobSlots = make(chan struct{}, 1)
	t.Cleanup(func() { videoJobSlots = prev })
	b, _ := setupBotForTest(t, 123)

	t.Run("in order", func(t *testing.T) {
		shortSlotWait(t, 20*time.Second)
		release := holdSlots(t, videoJobSlots)
		order := make(chan uint, 3)
		jobs := make(chan *videoJob, 3)
		for row := uint(1); row <= 3; row++ {
			go func() {
				j, err := b.takeVideoSlot(context.Background(), chatKey(int64(9300+row)), row, false, videoPerson{id: int64(9300 + row)})
				if err == nil {
					order <- row
					jobs <- j
				}
			}()
			time.Sleep(100 * time.Millisecond) // it waits before the next comes
		}
		release()
		for want := uint(1); want <= 3; want++ {
			assert.Equal(t, want, await(t, order, "the next waiter's slot"), "first come, first served")
			await(t, jobs, "its job").end()
		}
		requireJobsFree(t, b)
	})
	t.Run("up to the deadline", func(t *testing.T) {
		shortSlotWait(t, time.Second)
		release := holdSlots(t, videoJobSlots)
		got := make(chan uint, 2)
		jobs := make(chan *videoJob, 2)
		start := time.Now()
		for row := uint(1); row <= 2; row++ {
			go func() {
				j, err := b.takeVideoSlot(context.Background(), chatKey(int64(9400+row)), row, false, videoPerson{id: int64(9400 + row)})
				switch {
				case errors.Is(err, errVideoBusy):
					got <- 0
				case err == nil:
					got <- row
					jobs <- j
				}
			}()
			if row == 1 {
				time.Sleep(600 * time.Millisecond) // the second comes 0.6 s after the first
			}
		}
		assert.Equal(t, uint(0), await(t, got, "the first waiter's deadline"), "the first is busy at its deadline")
		elapsed := time.Since(start)
		assert.GreaterOrEqual(t, elapsed, 900*time.Millisecond)
		release() // let go after the first's deadline, before the second's (1.6 s)
		assert.Equal(t, uint(2), await(t, got, "the second waiter's slot"), "the slot goes to the waiter behind it")
		await(t, jobs, "its job").end()
		requireJobsFree(t, b)
	})
}

// W, E4 kept: a single video whose wait ran out holds its conversation's
// job until its note's record write ended, as a watched video holds it
// until its sheet's: the conversation's next video, sent while that write
// is held, waits for it, though a slot is free by then, so the two are
// recorded in the order they took the job.
func TestVideoJob_ABusyVideoHoldsItsConversationUntilItsNoteIsRecorded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, files, _ := albumBot(t)
	shortSlotWait(t, 300*time.Millisecond)
	releaseSlots := holdSlots(t, videoJobSlots)
	k := chatKey(ownerChat)
	files.put("v88", standInClip)
	files.put("v89", standInClip)
	hook, entered, release := blockOnce(t)
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:hold_note_write", func(db *gorm.DB) {
		if m, ok := db.Statement.Dest.(*Message); ok && slices.Contains(db.Statement.Selects, "MediaNotes") && len(m.MediaNotes) == 1 {
			hook()
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:hold_note_write") })
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		b.handleUpdate(context.Background(), nil, privateVideo(88, "first", models.Video{Duration: 5}))
	}()
	await(t, entered, "the busy video's note's record write")
	releaseSlots()
	go func() {
		defer wg.Done()
		b.handleUpdate(context.Background(), nil, privateVideo(89, "second", models.Video{Duration: 5}))
	}()
	requireQueued(t, b, k, 1)
	time.Sleep(200 * time.Millisecond)
	assert.Zero(t, files.gotten("v89"), "the next video waits for the busy one's record write")
	release()
	awaitGroup(t, &wg, "both videos' updates")
	waitAllIdle(t, b)

	assert.Len(t, rowOf(t, b, k, 88).MediaNotes, 1, "the first noted busy")
	assert.Len(t, rowOf(t, b, k, 89).ImageLabels, 1, "the second watched")
	assert.Zero(t, files.gotten("v88"))
	requireJobsFree(t, b)
}

// The scoped re-check of C1 round 2, finding 1 (its Q6): a job's wait for a
// slot, and its deadline (videoSlotWait), begin only once it holds its
// conversation's video job (takeJob); its wait for that job, behind its
// conversation's earlier videos, has no deadline (takeConversationJob). On
// a "2-CPU" sizing, the deadline 1 s, a member's video in a group is
// watched, its render held for one and a half deadlines, while another
// member's video sticker waits behind it for the conversation's job: once
// that job is its own, the sticker is watched, not busy, though it waited
// longer than a deadline in all.
func TestVideoJob_ADeadlineBeginsOnceTheJobHoldsItsConversation(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const wait = time.Second
	hostSizedFor(t, 2)
	shortSlotWait(t, wait)
	b, _, _, files := videoTurnBot(t)
	_ = captureInfoLocked(t)
	tools := standInVideoTools(t)
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	ctx := context.Background()
	p, m := &models.User{ID: 9997, Username: "p"}, &models.User{ID: 9998, Username: "m"}
	group := models.Chat{ID: -1009997, Type: models.ChatTypeSupergroup}
	k := chatKey(group.ID)
	files.put("v320", standInClip)
	files.put("s321", standInClip)

	video := sendIn(ctx, b, videoIn(group, p, 320))
	await(t, entered, "the member's video's render")
	sent := time.Now()
	sticker := sendIn(ctx, b, stickerIn(group, 0, m, 321))
	requireQueued(t, b, k, 1)
	time.Sleep(wait + wait/2)
	require.Equal(t, 1, queuedVideoJobs(b, k), "the sticker still waits for its conversation's job")
	release()
	await(t, video, "the video's update")
	await(t, sticker, "the sticker's update")
	waitAllIdle(t, b)

	require.Greater(t, time.Since(sent), wait, "it waited longer than a deadline in all")
	watchedNotBusy(t, b, k, 320)
	stickerSheetNoNote(t, rowOf(t, b, k, 321))
	requireJobsFree(t, b)
}
