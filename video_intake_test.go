package main

// Video Task 5: a single video's intake raced by deletions, clears and
// edits, the link and the record write's tripwires, the business owner's
// videos, and the video jobs. The probe and the render are stood in for
// (standInVideoTools), so no test here needs ffmpeg.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// videoRemoval is a way a video's message stops being wanted while its job
// runs, in the chat of k: a /clear in a private chat, and in a Business
// chat a deletion (its tombstone), a deletion owed (its rows' read failed:
// the debt, no tombstone) and a /clear.
type videoRemoval struct {
	name   string
	k      convKey
	update func(id int, caption string, v models.Video) *models.Update
	remove func(t *testing.T, b *Bot, id int)
	clear  bool
}

var videoRemovals = []videoRemoval{
	{"a private chat's /clear", chatKey(ownerChat), privateVideo, func(t *testing.T, b *Bot, id int) {
		b.handleUpdate(context.Background(), nil, privateCommand(owner, id+1, "/clear"))
	}, true},
	{"a Business deletion", shopChat, shopVideo, func(t *testing.T, b *Bot, id int) {
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, id))
	}, false},
	{"a Business deletion owed", shopChat, shopVideo, func(t *testing.T, b *Bot, id int) {
		deleteItem(b, "owed", id)
	}, false},
	{"a Business chat's /clear", shopChat, shopVideo, func(t *testing.T, b *Bot, id int) {
		b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, id+1, customer, "/clear"))
	}, true},
}

// videoStep holds a step of a video job until the test releases it, and
// tells when the job reached it.
type videoStep struct {
	name string
	hold func(t *testing.T, b *Bot, stub *anthropicStub, files *videoFiles, tools *standInTools, id int) (entered <-chan struct{}, release func())
}

// blockOnce is a hook that, the first time it runs, tells entered and waits
// for release.
func blockOnce(t *testing.T) (hook func(), entered <-chan struct{}, release func()) {
	t.Helper()
	in, gate := make(chan struct{}), make(chan struct{})
	var once, opened sync.Once
	release = func() { opened.Do(func() { close(gate) }) }
	t.Cleanup(release)
	hook = func() {
		first := false
		once.Do(func() { first = true; close(in) })
		if first {
			<-gate
		}
	}
	return hook, in, release
}

var videoSteps = []videoStep{
	{"its download", func(t *testing.T, _ *Bot, _ *anthropicStub, files *videoFiles, _ *standInTools, id int) (<-chan struct{}, func()) {
		release := files.holdFile(t, fmt.Sprintf("v%d", id))
		in := make(chan struct{})
		go func() { <-files.entered; close(in) }()
		return in, release
	}},
	{"its probe", func(t *testing.T, _ *Bot, _ *anthropicStub, _ *videoFiles, tools *standInTools, _ int) (<-chan struct{}, func()) {
		hook, in, release := blockOnce(t)
		tools.beforeProbe = hook
		return in, release
	}},
	{"its save", func(t *testing.T, b *Bot, _ *anthropicStub, _ *videoFiles, _ *standInTools, _ int) (<-chan struct{}, func()) {
		hook, in, release := blockOnce(t)
		require.NoError(t, b.db.Callback().Create().Before("gorm:begin_transaction").Register("test:hold_video_save", func(db *gorm.DB) {
			if _, ok := db.Statement.Dest.(*Video); ok {
				hook() // its record about to be stored, videoRefMu held
			}
		}))
		t.Cleanup(func() { _ = b.db.Callback().Create().Remove("test:hold_video_save") })
		return in, release
	}},
	{"its render", func(t *testing.T, _ *Bot, _ *anthropicStub, _ *videoFiles, tools *standInTools, _ int) (<-chan struct{}, func()) {
		hook, in, release := blockOnce(t)
		tools.inRender = hook
		return in, release
	}},
	{"its upload", func(t *testing.T, _ *Bot, stub *anthropicStub, _ *videoFiles, _ *standInTools, _ int) (<-chan struct{}, func()) {
		started, release := stub.holdUploads(t)
		in := make(chan struct{})
		go func() { <-started; close(in) }()
		return in, release
	}},
}

// V3, the brief's tests (Task 3 r1-r5, H-C1 notes): a video's message
// deleted, its deletion owed, or cleared, at each step of its job, in a
// private chat and in a Business chat, stops the job there: no video
// record and no file is left, no note is written, nothing is asked of the
// model, an upload already made is deleted again, and the job's temp
// directory, its slot and its hold on the conversation are gone. A deletion
// owed is paid by the debt: the row goes.
func TestVideoJob_ADeletionOrClearAtEachStepLeavesNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, step := range videoSteps {
		for _, rm := range videoRemovals {
			t.Run(step.name+", "+rm.name, func(t *testing.T) {
				b, stub, _, files := videoTurnBot(t)
				_ = captureInfo(t)
				_ = captureErrors(t)
				tools := standInVideoTools(t)
				const id = 60
				files.put(fmt.Sprintf("v%d", id), standInClip)
				b.getOrCreateChatMemory(rm.k)
				entered, release := step.hold(t, b, stub, files, tools, id)
				done := make(chan struct{})
				go func() {
					defer close(done)
					b.handleUpdate(context.Background(), nil, rm.update(id, "SECRET caption", models.Video{Duration: 5}))
				}()
				select {
				case <-entered:
				case <-time.After(10 * time.Second):
					t.Fatal("the job never reached the step")
				}

				rm.remove(t, b, id)
				release()
				await(t, done, "the update's end")
				waitAllIdle(t, b)
				b.payDebts()

				assert.Empty(t, liveVideos(t, b, rm.k), "no video record is left")
				var records int64
				require.NoError(t, b.db.Unscoped().Model(&Video{}).Count(&records).Error)
				if step.name == "its download" || step.name == "its probe" {
					assert.Zero(t, records, "checked before its save: never saved, not even a tombstone")
				}
				if step.name == "its download" {
					assert.Zero(t, tools.probes.Load(), "checked after its download: never probed")
				}
				if step.name != "its render" && step.name != "its upload" {
					assert.Zero(t, tools.renders.Load(), "checked before its render: never rendered")
				}
				if step.name != "its upload" {
					assert.Zero(t, stub.uploadCount(), "checked before its upload: nothing sent")
				}
				assert.Empty(t, storedFiles(t, b.videoRoot), "nor any file")
				assert.Zero(t, notedRows(t, b), "no note is written")
				assert.Empty(t, stub.requestBetas(), "nothing is asked of the model")
				assert.Len(t, stub.deletedFiles(), stub.uploadCount(), "an upload made is deleted again")
				assert.Empty(t, storedFiles(t, videoTempRoot), "the job's temp directory is gone")
				requireJobsFree(t, b)
				row := rowOf(t, b, rm.k, id)
				if rm.clear {
					assert.True(t, row.DeletedAt.Valid, "the clear deleted the row")
				} else {
					assert.Zero(t, row.ID, "the deletion took the row for good")
				}
				assert.False(t, storedAnywhere(t, b, "SECRET caption") && !rm.clear, "a deleted caption is nowhere")
			})
		}
	}
}

// V4, SPA9 for a video: its caption edited while it is prepared (its
// download, or its sheet's upload, held) survives the record write, as a
// photo's does (record_write_test.go).
func TestRecordWrite_AVideosCaptionEditedDuringItsPreparationSurvives(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, step := range []string{"download", "upload"} {
		t.Run("during its "+step, func(t *testing.T) {
			b, stub, _, files := videoTurnBot(t)
			_ = captureInfo(t)
			standInVideoTools(t)
			files.put("v62", standInClip)
			var entered <-chan struct{}
			var release func()
			if step == "download" {
				release = files.holdFile(t, "v62")
				in := make(chan struct{})
				go func() { <-files.entered; close(in) }()
				entered = in
			} else {
				started, rel := stub.holdUploads(t)
				in := make(chan struct{})
				go func() { <-started; close(in) }()
				entered, release = in, rel
			}
			editDuringPreparation(t, b, stub, shopVideo(62, "OLD caption", models.Video{Duration: 5}), entered, release, 62)
			assert.Len(t, rowOf(t, b, shopChat, 62).ImageLabels, 1)
		})
	}
}

// Task 3 r5: an edit of a watched video's caption racing the video's
// deletion, the deletion landing just before the edit's write or just
// after it: the row goes for good, with its caption, old and new; the
// video goes too, and a lookup refuses its ref.
func TestEditDeleted_AVideoCaptionEditRacingItsDeletion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, when := range []string{"before the edit's write", "after the edit's write"} {
		t.Run(when, func(t *testing.T) {
			b, _, _, files := videoTurnBot(t)
			_ = captureInfo(t)
			_ = captureErrors(t)
			standInVideoTools(t)
			files.put("v63", standInClip)
			b.handleUpdate(context.Background(), nil, shopVideo(63, "OLD caption", models.Video{Duration: 5}))
			waitAllIdle(t, b)
			videos := liveVideos(t, b, shopChat)
			require.Len(t, videos, 1)
			var fired atomic.Bool
			hook := func(db *gorm.DB) {
				if m, ok := db.Statement.Dest.(map[string]interface{}); ok && m["text"] == "NEW caption" && fired.CompareAndSwap(false, true) {
					b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 63))
				}
			}
			if when == "before the edit's write" {
				require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:race_edit", hook))
			} else {
				require.NoError(t, b.db.Callback().Update().After("gorm:commit_or_rollback_transaction").Register("test:race_edit", hook))
			}
			t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:race_edit") })

			b.handleUpdate(context.Background(), nil, &models.Update{EditedBusinessMessage: &models.Message{ID: 63,
				Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1", Caption: "NEW caption"}})
			waitAllIdle(t, b)

			require.True(t, fired.Load(), "the deletion raced the edit")
			assert.Zero(t, rowOf(t, b, shopChat, 63).ID, "the row went for good")
			assert.False(t, storedAnywhere(t, b, "OLD caption"))
			assert.False(t, storedAnywhere(t, b, "NEW caption"), "the edit put no caption back")
			requireVideoGone(t, b, videos[0])
			_, err := b.findVideo(shopChat, videos[0].Ref)
			assert.Error(t, err, "a lookup refuses it")
			assert.NotContains(t, requestNow(t, b), "caption")
		})
	}
}

// V3 step 6 (Task 3 r4/r5 notes): the link refuses a row that does not
// stand for the video's message (errRowLacksItem), a writer's bug: the
// video is dropped, file and all, the bug logged content-free; the note
// that follows would not count on the row as it now is, so the record
// write's tripwire refuses it too, and no note is written.
func TestVideoJob_ALinkRefusedDropsTheVideo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	logged := captureErrors(t)
	tools := standInVideoTools(t)
	files.put("v64", standInClip)
	tools.beforeProbe = func() { // a writer's bug: the row made to stand for another message
		require.NoError(t, b.db.Session(&gorm.Session{NewDB: true}).
			Exec("UPDATE messages SET telegram_message_id = 99 WHERE telegram_message_id = 64").Error)
	}

	b.handleUpdate(context.Background(), nil, privateVideo(64, "SECRET", models.Video{Duration: 5}))
	waitAllIdle(t, b)

	assert.Empty(t, liveVideos(t, b, chatKey(ownerChat)), "the video is dropped")
	assert.Empty(t, storedFiles(t, b.videoRoot))
	assert.Zero(t, notedRows(t, b), "no note that would not count is written")
	assert.Contains(t, logged.String(), "does not stand for its message, a writer's bug")
	assert.Contains(t, logged.String(), "would not count on it, a writer's bug")
	assert.NotContains(t, logged.String(), "SECRET")
	assert.Zero(t, stub.uploadCount())
}

// Task 3 r4/r5: a video's row with the list [30,30], [30] or none, its
// images aligned or not, links the video of message 30, and stands for it
// through every order of strips of its images: a lookup finds the video,
// and the sweep of gone rows keeps it.
func TestLinkVideo_SingleVideoRowsLinkAndSurviveEveryStrip(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, c := range map[string]struct {
		items  []int
		images []string
		orders [][]string
	}{
		"[30,30]": {[]int{30, 30}, []string{"a", "b"}, [][]string{{"a", "b"}, {"b", "a"}}},
		"[30]":    {[]int{30}, []string{"a"}, [][]string{{"a"}}},
		"NULL":    {nil, []string{"a"}, [][]string{{"a"}}},
	} {
		for _, order := range c.orders {
			t.Run(name+" "+strings.Join(order, ","), func(t *testing.T) {
				b := videoTestBot(t)
				_ = captureInfo(t)
				_ = captureErrors(t)
				row := b.createMessage(privateChat, customer.ID, "customer", "user", "clip", true)
				row.TelegramMessageID, row.TelegramMessageIDs, row.ImageFileIDs = 30, c.items, c.images
				require.NoError(t, b.storeMessage(&row))
				v := saveTestVideo(t, b, privateChat, 30, 64)
				require.NoError(t, b.linkVideoToMessage(v.ID, row.ID), "it links")
				for _, fid := range order {
					_, err := b.stripUploads(row.ID, map[string]bool{fid: true})
					require.NoError(t, err)
					b.sweepGoneVideos()
					found, err := b.findVideo(privateChat, v.Ref)
					require.NoError(t, err, "found after the strip of %s", fid)
					assert.Equal(t, v.ID, found.ID)
					requireVideoKept(t, b, v)
				}
				assert.True(t, standsForItem(albumRow(t, b, row.ID), 30))
			})
		}
	}
}

// V1 (settled): the business owner's videos are never watched: a video the
// owner sends the customer, with a caption or without one, is kept as the
// business side of the conversation (its caption, or nothing), never
// downloaded, and gets no note.
func TestOwner_AVideoIsNeverDownloaded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, caption := range []string{"OWNER: here is how it works", ""} {
		t.Run(fmt.Sprintf("caption %q", caption), func(t *testing.T) {
			b, stub, tg, files := videoTurnBot(t)
			tools := standInVideoTools(t)
			files.put("v74", standInClip)
			b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 74,
				Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: shop, BusinessConnectionID: "bc1",
				Caption: caption, Video: &models.Video{FileID: "v74", Duration: 5}}})
			waitAllIdle(t, b)

			assert.Zero(t, files.gotten("v74"), "never downloaded")
			assert.Zero(t, tools.probes.Load())
			assert.Zero(t, notedRows(t, b), "no note")
			assert.Empty(t, liveVideos(t, b, shopChat))
			assert.Empty(t, stub.requestBetas())
			assert.Empty(t, tg.sent())
		})
	}
}

// V1 (settled; Task B's D1): the owner's hand reply that is a video stands
// the bot down on the customer's video sent before it, as it does on a
// photo: the customer's video, its download held, is not answered.
func TestStandDown_AnOwnersVideoReplyWhileAVideoIsPrepared(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, tg, files := videoTurnBot(t)
	_ = captureInfo(t)
	standInVideoTools(t)
	files.put("v75", standInClip)
	release := files.holdFile(t, "v75")
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, shopVideo(75, "VIDEO: does it work like this?", models.Video{Duration: 5}))
	}()
	await(t, files.entered, "the customer's video's download")

	b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 76,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: shop, BusinessConnectionID: "bc1",
		Caption: "OWNER: yes, like that", Video: &models.Video{FileID: "v76", Duration: 3}}})
	release()
	await(t, done, "the customer's video's update")
	waitAllIdle(t, b)

	assert.Empty(t, stub.requestBetas(), "the owner already answered it")
	assert.Empty(t, tg.sent())
	row := rowOf(t, b, shopChat, 75)
	assert.Equal(t, 76, row.StoodDownBy, "by the owner's video")
	assert.Zero(t, files.gotten("v76"), "the owner's video is never downloaded")
}

// V3, the video jobs (Ruling 12): a second video of a conversation waits
// for the first's job, holding no slot meanwhile, and runs once it ends;
// with no new user-facing text.
func TestVideoJob_ASecondVideoOfAConversationWaits(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, tg, files := videoTurnBot(t)
	_ = captureInfo(t)
	standInVideoTools(t)
	files.put("v80", standInClip)
	files.put("v81", standInClip)
	release := files.holdFile(t, "v80")
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		b.handleUpdate(context.Background(), nil, privateVideo(80, "first", models.Video{Duration: 5}))
	}()
	await(t, files.entered, "the first video's download")
	go func() {
		defer wg.Done()
		b.handleUpdate(context.Background(), nil, privateVideo(81, "second", models.Video{Duration: 5}))
	}()

	time.Sleep(300 * time.Millisecond)
	assert.Zero(t, files.gotten("v81"), "the second waits for the first's job")
	assert.Equal(t, 1, len(videoJobSlots), "holding no slot")
	release()
	awaitGroup(t, &wg, "both videos' updates")
	waitAllIdle(t, b)

	assert.Equal(t, 1, files.gotten("v81"), "then it runs")
	assert.Len(t, rowOf(t, b, chatKey(ownerChat), 81).ImageLabels, 1)
	assert.Len(t, stub.requestBetas(), 2)
	for _, sent := range sentTexts(tg.sent) {
		assert.Equal(t, "Open the Farm tab.", sent, "nothing but the model's answers")
	}
	requireJobsFree(t, b)
}

// await receives from ch, failing the test with what it waited for if
// nothing comes within 10 s: a regression fails the test at once rather
// than hanging it until the test binary's timeout.
func await[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
	var zero T
	return zero
}

// awaitGroup waits for wg, failing the test with what it waited for if it
// does not end within 10 s, as await does.
func awaitGroup(t *testing.T, wg *sync.WaitGroup, what string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	await(t, done, what)
}

// takeVideoJobWithin takes conversation k's video job (takeVideoJob, on a
// context that never ends), failing the test if it does not have it within
// 10 s, as await does.
func takeVideoJobWithin(t *testing.T, b *Bot, k convKey) *videoJob {
	t.Helper()
	got := make(chan *videoJob, 1)
	go func() {
		job, err := b.takeVideoJob(context.Background(), k, 0, videoPerson{id: owner.ID})
		assert.NoError(t, err)
		got <- job
	}()
	return await(t, got, "the conversation's video job")
}

// queuedVideoJobs is how many video jobs of conversation k wait for the one
// that runs; -1 when none runs.
func queuedVideoJobs(b *Bot, k convKey) int {
	b.videoJobsMu.Lock()
	defer b.videoJobsMu.Unlock()
	if q := b.videoJobs[k]; q != nil {
		return len(q.waiting)
	}
	return -1
}

// requireQueued waits until n video jobs of conversation k wait for the one
// that runs.
func requireQueued(t *testing.T, b *Bot, k convKey, n int) {
	t.Helper()
	require.Eventually(t, func() bool { return queuedVideoJobs(b, k) == n }, 5*time.Second, time.Millisecond, "%d waiting", n)
}

// E4 (scoped F2): a conversation's video job goes to the oldest waiter, in
// the order the waiters asked (takeVideoJob), never to whichever wakes
// first: four waiters, each asking once the one before it waits, have the
// job in turn, round after round.
func TestVideoJob_AConversationsJobGoesToTheOldestWaiter(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	k := chatKey(ownerChat)
	const waiters = 4
	for round := range 10 {
		hold := takeVideoJobWithin(t, b, k)
		var mu sync.Mutex
		var got []int
		var wg sync.WaitGroup
		for i := range waiters {
			wg.Add(1)
			go func() {
				defer wg.Done()
				job, err := b.takeVideoJob(context.Background(), k, 0, videoPerson{id: owner.ID})
				if !assert.NoError(t, err) {
					return
				}
				mu.Lock()
				got = append(got, i)
				mu.Unlock()
				job.end()
			}()
			requireQueued(t, b, k, i+1)
		}
		hold.end()
		awaitGroup(t, &wg, "the waiters")
		assert.Equal(t, []int{0, 1, 2, 3}, got, "round %d: in the order they asked", round)
		requireJobsFree(t, b)
	}
}

// E4: a waiter whose update's context ends leaves the queue at once, and
// the waiters behind it keep their places: the job goes to the next one in
// turn. A waiter whose context ends just as the job is handed to it hands
// it on, so nothing is held after any number of such races.
func TestVideoJob_AWaiterWhoseContextEndsLeavesTheQueue(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	k := chatKey(ownerChat)
	hold := takeVideoJobWithin(t, b, k)
	ctx, cancel := context.WithCancel(context.Background())
	gone := make(chan error, 1)
	go func() {
		_, err := b.takeVideoJob(ctx, k, 0, videoPerson{id: owner.ID})
		gone <- err
	}()
	requireQueued(t, b, k, 1)
	got := make(chan *videoJob, 1)
	go func() {
		job, err := b.takeVideoJob(context.Background(), k, 0, videoPerson{id: owner.ID})
		assert.NoError(t, err)
		got <- job
	}()
	requireQueued(t, b, k, 2)

	cancel()
	select {
	case err := <-gone:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("the cancelled waiter did not leave")
	}
	assert.Equal(t, 1, queuedVideoJobs(b, k), "it left the queue; the one behind it waits on")
	hold.end()
	select {
	case job := <-got:
		job.end()
	case <-time.After(time.Second):
		t.Fatal("the job did not go to the waiter behind the cancelled one")
	}
	requireJobsFree(t, b)

	for range 200 {
		hold := takeVideoJobWithin(t, b, k)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			if job, err := b.takeVideoJob(ctx, k, 0, videoPerson{id: owner.ID}); err == nil {
				job.end()
			}
		}()
		requireQueued(t, b, k, 1)
		go cancel()
		hold.end()
		await(t, done, "the waiter's end")
		requireJobsFree(t, b)
	}
}

// E4 (the scoped review's SP8, Ruling 12): three videos in one
// conversation, every download held. While the first runs, the other two
// wait, and neither is asked for; once it ends, exactly one starts, the one
// that asked first, never both; then the last.
func TestVideoJob_OneJobAConversationWithThreeVideos(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	_ = standInVideoTools(t)
	k := chatKey(ownerChat)
	b.getOrCreateChatMemory(k)
	releases := map[string]func(){}
	for _, id := range []int{85, 86, 87} {
		name := fmt.Sprintf("v%d", id)
		files.put(name, standInClip)
		releases[name] = files.holdFile(t, name)
	}
	var wg sync.WaitGroup
	for i, id := range []int{85, 86, 87} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.handleUpdate(context.Background(), nil, privateVideo(id, "", models.Video{Duration: 5}))
		}()
		if i == 0 {
			require.Equal(t, "v85", await(t, files.entered, "a download"))
		} else {
			requireQueued(t, b, k, i) // each asks once the one before it waits
		}
	}
	time.Sleep(100 * time.Millisecond)
	select {
	case got := <-files.entered:
		t.Fatalf("%s started while v85's job ran", got)
	default:
	}

	releases["v85"]()
	assert.Equal(t, "v86", await(t, files.entered, "a download"), "the job goes to the oldest waiter")
	time.Sleep(300 * time.Millisecond)
	select {
	case third := <-files.entered:
		t.Fatalf("%s ran at once with v86 in one conversation", third)
	default:
	}
	releases["v86"]()
	assert.Equal(t, "v87", await(t, files.entered, "a download"))
	releases["v87"]()
	awaitGroup(t, &wg, "the three videos' updates")
	waitAllIdle(t, b)
	for _, id := range []int{85, 86, 87} {
		assert.Len(t, rowOf(t, b, k, id).ImageLabels, 1, "v%d is watched", id)
	}
	requireJobsFree(t, b)
}

// V3 step 2: a video whose message is deleted, or cleared, while it waits
// for its conversation's earlier job is checked once it gets the job,
// before its download: it is never asked for, and nothing of it is kept.
func TestVideoJob_AVideoGoneWhileItWaitsIsNeverAskedFor(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, rm := range videoRemovals {
		t.Run(rm.name, func(t *testing.T) {
			b, stub, _, files := videoTurnBot(t)
			_ = captureInfo(t)
			_ = captureErrors(t)
			tools := standInVideoTools(t)
			files.put("v82", standInClip)
			files.put("v83", standInClip)
			release := files.holdFile(t, "v82")
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				b.handleUpdate(context.Background(), nil, rm.update(82, "first", models.Video{Duration: 5}))
			}()
			await(t, files.entered, "the first's download")
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(context.Background(), nil, rm.update(83, "SECOND", models.Video{Duration: 5}))
			}()
			require.Eventually(t, func() bool { return rowOf(t, b, rm.k, 83).ID != 0 }, 5*time.Second, time.Millisecond, "stored at arrival")
			time.Sleep(100 * time.Millisecond) // waiting for the first's job
			rm.remove(t, b, 83)
			release()
			await(t, done, "the second's update")
			awaitGroup(t, &wg, "the first's update")
			waitAllIdle(t, b)
			b.payDebts()

			assert.Zero(t, files.gotten("v83"), "never asked for")
			assert.LessOrEqual(t, tools.probes.Load(), int32(1), "the first's probe alone (a clear may stop the first too)")
			for _, v := range liveVideos(t, b, rm.k) {
				assert.Equal(t, 82, v.TelegramMessageID, "nothing of the second is kept")
			}
			for i := range stub.requestBetas() {
				assert.False(t, requestHas(t, stub, i, "SECOND"), "nor asked of the model")
			}
			requireJobsFree(t, b)
		})
	}
}

// V3, the process-wide cap (the controller's addition): many chats' videos
// at once run maxVideoJobs jobs at a time, the rest waiting for a slot.
func TestVideoJob_TheProcessWideCapHolds(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	standInVideoTools(t)
	gate := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	})
	var running, most atomic.Int32
	tg := b.tgBot.(*MockTelegramClient)
	inner := tg.GetFileFunc
	tg.GetFileFunc = func(ctx context.Context, p *bot.GetFileParams) (*models.File, error) {
		n := running.Add(1)
		defer running.Add(-1)
		raiseTo(&most, n)
		select {
		case <-gate:
		case <-time.After(10 * time.Second): // bounded: the test fails on what it finds, never hangs
			return nil, errors.New("held past 10 s")
		}
		return inner(ctx, p)
	}
	const chats = 6
	var wg sync.WaitGroup
	for i := range chats {
		user := &models.User{ID: int64(9100 + i), Username: fmt.Sprintf("u%d", i)}
		id := 90 + i
		files.put(fmt.Sprintf("v%d", id), standInClip)
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: id,
				Chat: models.Chat{ID: user.ID, Type: models.ChatTypePrivate}, From: user, Video: &models.Video{FileID: fmt.Sprintf("v%d", id), Duration: 5}}})
		}()
	}
	require.Eventually(t, func() bool { return int(running.Load()) == maxVideoJobs }, 5*time.Second, time.Millisecond)
	time.Sleep(300 * time.Millisecond)
	assert.EqualValues(t, maxVideoJobs, running.Load(), "the others wait for a slot")
	close(gate)
	awaitGroup(t, &wg, "every chat's update")
	waitAllIdle(t, b)

	assert.EqualValues(t, maxVideoJobs, most.Load(), "never more than the cap at once")
	for i := range chats {
		assert.Len(t, rowOf(t, b, chatKey(int64(9100+i)), 90+i).ImageLabels, 1, "every video is watched in the end")
	}
	requireJobsFree(t, b)
}

// V3: a wait that ends with its update's context, for its conversation's
// earlier job or for a slot, leaves nothing: no slot, no hold on the
// conversation, no temp directory, no note, nothing asked of the model.
func TestVideoJob_ACancelledWaitLeavesNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, wait := range []string{"for its conversation", "for a slot"} {
		t.Run(wait, func(t *testing.T) {
			b, stub, _, files := videoTurnBot(t)
			_ = captureInfo(t)
			standInVideoTools(t)
			busy := []int{100}
			if wait == "for a slot" {
				busy = nil // other chats' jobs hold every slot: the host's count (videoJobsFor)
				for i := range maxVideoJobs {
					busy = append(busy, 100+i)
				}
			}
			var holders sync.WaitGroup
			var releases []func()
			for i, id := range busy {
				user := owner
				if i > 0 {
					user = &models.User{ID: int64(9199 + i), Username: fmt.Sprintf("other%d", i)}
				}
				name := fmt.Sprintf("v%d", id)
				files.put(name, standInClip)
				releases = append(releases, files.holdFile(t, name))
				holders.Add(1)
				go func() {
					defer holders.Done()
					b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: id,
						Chat: models.Chat{ID: user.ID, Type: models.ChatTypePrivate}, From: user, Video: &models.Video{FileID: name, Duration: 5}}})
				}()
				await(t, files.entered, "a busy job's download")
			}
			waiter := owner
			if wait == "for a slot" {
				waiter = &models.User{ID: 9201, Username: "third"}
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(ctx, nil, &models.Update{Message: &models.Message{ID: 105,
					Chat: models.Chat{ID: waiter.ID, Type: models.ChatTypePrivate}, From: waiter, Caption: "waiting",
					Video: &models.Video{FileID: "v105", Duration: 5}}})
			}()
			time.Sleep(200 * time.Millisecond)
			cancel()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("the cancelled wait did not end within 1 s (E1)")
			}

			assert.Equal(t, len(busy), len(videoJobSlots), "the cancelled job took no slot")
			b.videoJobsMu.Lock()
			_, held := b.videoJobs[chatKey(waiter.ID)]
			b.videoJobsMu.Unlock()
			assert.Equal(t, wait == "for its conversation", held, "only the earlier job holds its conversation")
			assert.Zero(t, files.gotten("v105"))
			for _, release := range releases {
				release()
			}
			awaitGroup(t, &holders, "the busy jobs' updates")
			waitAllIdle(t, b)

			row := rowOf(t, b, chatKey(waiter.ID), 105)
			assert.True(t, isNull(t, b, row.ID, "media_notes"), "no note")
			assert.True(t, row.Aside, "it stays aside, unanswered")
			assert.Len(t, stub.requestBetas(), len(busy), "only the jobs that ran are answered")
			assert.Empty(t, storedFiles(t, videoTempRoot))
			requireJobsFree(t, b)
		})
	}
}

// E1 (scoped F1 = blind #1; the blind check's TestBlindT5_TempDirOutlives
// ItsUpdateDuringTheUpload, its expectation inverted): once its render
// returned, a video job's download is gone with its temp directory, and
// its process slot is free, before its sheet's upload, which needs the
// JPEG alone; its conversation's job is held on through the upload and the
// record write. Its update's context ending during the upload (a shutdown:
// main waits shutdownGrace at most) changes none of that; once the upload
// returns the record is not written, the upload is deleted again, and the
// row stays aside, unanswered. In a private chat and in a Business chat.
func TestVideoJob_TheDownloadAndTheSlotGoBeforeTheSheetsUpload(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range videoChats {
		t.Run(c.name, func(t *testing.T) {
			b, stub, _, files := videoTurnBot(t)
			_ = captureInfo(t)
			_ = captureErrors(t)
			standInVideoTools(t)
			files.put("v71", standInClip)
			started, release := stub.holdUploads(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(ctx, nil, c.update(71, "SECRET caption", models.Video{Duration: 5}))
			}()
			await(t, started, "the sheet's upload")

			assert.Empty(t, videoTempFiles(), "the download is gone before the upload")
			assert.Empty(t, videoJobDirs(), "and its directory")
			assert.Zero(t, len(videoJobSlots), "and its slot is free")
			assert.Zero(t, queuedVideoJobs(b, c.k), "its conversation's job is held through the upload")
			cancel() // the bot's shutdown: every update's context ends
			time.Sleep(200 * time.Millisecond)
			assert.Empty(t, videoTempFiles())
			assert.Zero(t, len(videoJobSlots))
			select {
			case <-done:
				t.Fatal("the update ended before its upload")
			default:
			}
			release()
			await(t, done, "the update's end")
			waitAllIdle(t, b)

			assert.Empty(t, stub.requestBetas(), "its update ended: no turn")
			assert.Len(t, stub.deletedFiles(), stub.uploadCount(), "its upload is deleted again")
			row := rowOf(t, b, c.k, 71)
			assert.True(t, row.Aside, "its row stays aside")
			assert.Nil(t, row.ImageFileIDs, "with no record written")
			assert.Empty(t, liveVideos(t, b, c.k), "and no video kept")
			requireJobsFree(t, b)
		})
	}
}

// E1 (blind #2; the blind check's TestBlindT5_SlotsAreHeldThroughTheSheets
// Upload, inverted): a sheet's upload holds no process slot, so two chats'
// uploads, held, leave both slots free, and a third chat's video is
// fetched, probed, rendered and sent to its upload meanwhile.
func TestVideoJob_AThirdChatsVideoIsFetchedWhileTwoSheetsUpload(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	standInVideoTools(t)
	started, release := stub.holdUploads(t)
	var wg sync.WaitGroup
	send := func(user int64, id int) {
		u := &models.User{ID: user, Username: fmt.Sprintf("u%d", user)}
		name := fmt.Sprintf("v%d", id)
		files.put(name, standInClip)
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: id,
				Chat: models.Chat{ID: u.ID, Type: models.ChatTypePrivate}, From: u, Video: &models.Video{FileID: name, Duration: 5}}})
		}()
	}
	send(9301, 130)
	send(9302, 131)
	await(t, started, "an upload")
	await(t, started, "an upload")
	assert.Zero(t, len(videoJobSlots), "neither upload holds a slot")

	send(9303, 132)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the third chat's sheet never reached its upload")
	}
	assert.Equal(t, 1, files.gotten("v132"), "fetched while two uploads are held")
	release()
	awaitGroup(t, &wg, "the three chats' updates")
	waitAllIdle(t, b)
	for i, id := range []int{130, 131, 132} {
		assert.Len(t, rowOf(t, b, chatKey(int64(9301+i)), id).ImageLabels, 1, "v%d is watched", id)
	}
	requireJobsFree(t, b)
}

// E1, E4: a conversation's video job is held through its sheet's upload
// and its record write, written or not, and only then handed on, so one
// conversation's videos are recorded in the order they took the job; the
// slot is not held for either. The second video of the conversation waits,
// never fetched, while the first's record write is held.
func TestVideoJob_TheConversationIsHeldUntilTheRecordWriteEnded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	standInVideoTools(t)
	k := chatKey(ownerChat)
	b.getOrCreateChatMemory(k)
	files.put("v88", standInClip)
	files.put("v89", standInClip)
	hook, entered, release := blockOnce(t)
	var mu sync.Mutex
	var written []string
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:hold_record_write", func(db *gorm.DB) {
		if m, ok := db.Statement.Dest.(*Message); ok && slices.Contains(db.Statement.Selects, "MediaNotes") && len(m.ImageLabels) == 1 {
			mu.Lock()
			written = append(written, m.Text) // the caption as recorded
			mu.Unlock()
			hook()
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:hold_record_write") })
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		b.handleUpdate(context.Background(), nil, privateVideo(88, "first", models.Video{Duration: 5}))
	}()
	await(t, entered, "the first's record write")
	wg.Add(1)
	go func() {
		defer wg.Done()
		b.handleUpdate(context.Background(), nil, privateVideo(89, "second", models.Video{Duration: 5}))
	}()
	requireQueued(t, b, k, 1)

	time.Sleep(200 * time.Millisecond)
	assert.Zero(t, files.gotten("v89"), "the second waits while the first's record write is held")
	assert.Zero(t, len(videoJobSlots), "and the first holds no slot")
	release()
	awaitGroup(t, &wg, "both videos' updates")
	waitAllIdle(t, b)

	assert.Len(t, rowOf(t, b, k, 88).ImageLabels, 1)
	assert.Len(t, rowOf(t, b, k, 89).ImageLabels, 1)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"first", "second"}, written, "recorded in the order they took the job")
	requireJobsFree(t, b)
}

// E1: an update's context ending (a shutdown) while its video job is held
// at a step (its download, its probe, its save, its render) frees the
// job's process slot, and removes its temp directory with the download in
// it, within 1 s, though the step is still held; once the step returns the
// job stops: no note, no video kept, no file, no upload, nothing asked of
// the model, its row aside, and its conversation's job handed on.
func TestVideoJob_ACancelledUpdateFreesItsSlotAndDirectoryWithinASecond(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, step := range videoSteps {
		if step.name == "its upload" {
			continue // the slot and the directory are gone before it (TestVideoJob_TheDownloadAndTheSlotGoBeforeTheSheetsUpload)
		}
		t.Run(step.name, func(t *testing.T) {
			b, stub, _, files := videoTurnBot(t)
			_ = captureInfo(t)
			_ = captureErrors(t)
			tools := standInVideoTools(t)
			const id = 60
			files.put(fmt.Sprintf("v%d", id), standInClip)
			entered, release := step.hold(t, b, stub, files, tools, id)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(ctx, nil, privateVideo(id, "SECRET caption", models.Video{Duration: 5}))
			}()
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("the job never reached the step")
			}
			require.Equal(t, 1, len(videoJobSlots), "the job holds its slot")

			cancel()
			require.Eventually(t, func() bool {
				return len(videoJobSlots) == 0 && len(videoJobDirs()) == 0 && len(videoTempFiles()) == 0
			}, time.Second, time.Millisecond, "the slot and the directory are freed within 1 s of the cancellation")
			release()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the update did not end")
			}
			waitAllIdle(t, b)

			assert.Zero(t, notedRows(t, b), "no note")
			assert.Empty(t, liveVideos(t, b, chatKey(ownerChat)), "no video kept")
			assert.Empty(t, storedFiles(t, b.videoRoot), "nor any file")
			assert.Zero(t, stub.uploadCount(), "nothing uploaded")
			assert.Empty(t, stub.requestBetas(), "nothing asked of the model")
			assert.True(t, rowOf(t, b, chatKey(ownerChat), id).Aside, "its row stays aside")
			requireJobsFree(t, b)
		})
	}
}

// E1: a video its job does not watch (here its probe refuses it) frees its
// slot and has its temp directory removed as it leaves its work with the
// download, before its note's record write, as a watched video's do once
// its render returned; only its conversation's job is held to the record
// write.
func TestVideoJob_ANoteFreesTheSlotAndTheDirectoryBeforeItsRecordWrite(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	tools := standInVideoTools(t)
	tools.probeErr = fmt.Errorf("%w: codec %q", errUnsupportedMedia, "x")
	files.put("v97", standInClip)
	k := chatKey(ownerChat)
	hook, entered, release := blockOnce(t)
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:hold_note_record", func(db *gorm.DB) {
		if m, ok := db.Statement.Dest.(*Message); ok && slices.Contains(db.Statement.Selects, "MediaNotes") && len(m.MediaNotes) == 1 {
			hook()
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:hold_note_record") })
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, privateVideo(97, "", models.Video{Duration: 5}))
	}()
	await(t, entered, "the note's record write")

	assert.Zero(t, len(videoJobSlots), "its slot is free before its record write")
	assert.Empty(t, videoJobDirs(), "and its directory gone")
	assert.Empty(t, videoTempFiles())
	assert.Zero(t, queuedVideoJobs(b, k), "its conversation's job is held to the record write")
	release()
	await(t, done, "the update's end")
	waitAllIdle(t, b)
	assert.Len(t, rowOf(t, b, k, 97).MediaNotes, 1)
	requireJobsFree(t, b)
}

// E1, E4: a conversation's video job goes on once the record write ended,
// not once the turn did: the conversation's second video is fetched and
// recorded while the first's turn is still asking the model.
func TestVideoJob_TheNextVideoGoesOnWhileTheFirstsTurnRuns(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	stub.numberFiles = true
	b, _ := historyTestBot(t, stub)
	cfg := VideoConfig{}.withDefaults()
	b.video = &cfg
	liftFilesPace(b)
	useVideoTempRoot(t)
	files := serveVideoFiles(t, b.tgBot.(*MockTelegramClient))
	_ = captureInfo(t)
	standInVideoTools(t)
	k := chatKey(ownerChat)
	b.getOrCreateChatMemory(k)
	files.put("v98", standInClip)
	files.put("v99", standInClip)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		b.handleUpdate(context.Background(), nil, privateVideo(98, "first", models.Video{Duration: 5}))
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, time.Millisecond, "the first's turn asks the model")
	wg.Add(1)
	go func() {
		defer wg.Done()
		b.handleUpdate(context.Background(), nil, privateVideo(99, "second", models.Video{Duration: 5}))
	}()

	require.Eventually(t, func() bool { return files.gotten("v99") == 1 && len(rowOf(t, b, k, 99).ImageLabels) == 1 },
		5*time.Second, time.Millisecond, "the second is fetched and recorded while the first's turn is held")
	open()
	awaitGroup(t, &wg, "both videos' updates")
	waitAllIdle(t, b)
	assert.Len(t, stub.requestBetas(), 2, "both are answered")
	requireJobsFree(t, b)
}

// E6 (scoped F6): a video whose row a clear or a deletion took while its
// sheet uploaded (a private chat's /clear, a Business deletion) is dropped
// at its record write, and the log says so truly for either, by its row's
// id alone: no chat, no caption.
func TestRecordWrite_ARowTakenDuringTheUploadIsLoggedByItsIDAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, rm := range videoRemovals {
		if rm.name == "a Business deletion owed" {
			continue // its row stays until the debt is paid: the record is written, and the reapply takes it
		}
		t.Run(rm.name, func(t *testing.T) {
			b, stub, _, files := videoTurnBot(t)
			logged := captureInfo(t)
			_ = captureErrors(t)
			standInVideoTools(t)
			files.put("v96", standInClip)
			b.getOrCreateChatMemory(rm.k)
			started, release := stub.holdUploads(t)
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(context.Background(), nil, rm.update(96, "SECRET caption", models.Video{Duration: 5}))
			}()
			await(t, started, "the sheet's upload")
			row := rowOf(t, b, rm.k, 96)
			rm.remove(t, b, 96)
			release()
			await(t, done, "the update's end")
			waitAllIdle(t, b)

			line := fmt.Sprintf("video message row %d dropped: a clear or a deletion took it before its record was written", row.ID)
			assert.Contains(t, logged.String(), line)
			assert.NotContains(t, logged.String(), "a clear deleted it")
			for _, l := range strings.Split(logged.String(), "\n") {
				if strings.Contains(l, line) {
					assert.NotContains(t, l, "chat", "by its row's id alone")
				}
			}
			assert.NotContains(t, logged.String(), "SECRET")
			assert.Empty(t, stub.requestBetas())
			assert.Len(t, stub.deletedFiles(), stub.uploadCount(), "its upload is deleted again")
		})
	}
}

// E1: a job's work with its download done frees its slot whatever befalls
// the directory's removal; a removal that fails is logged by the row's id
// and its cause (never the download's content), and tried again at the
// job's end. Once its work with the download is done, no directory is made
// and nothing is written any more, so nothing lands in a directory removed.
func TestVideoJob_ARemovalThatFailsIsLoggedAndTriedAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	useVideoTempRoot(t)
	logged := captureErrors(t)
	job, err := b.takeVideoJob(context.Background(), chatKey(ownerChat), 77, videoPerson{id: owner.ID})
	require.NoError(t, err)
	require.NoError(t, job.makeDir())
	path, err := job.writeDownload([]byte("SECRET video bytes"))
	require.NoError(t, err)
	prev := removeVideoJobDir
	t.Cleanup(func() { removeVideoJobDir = prev })
	failed := false
	removeVideoJobDir = func(parent *os.Root, name string) error {
		if !failed {
			failed = true
			return errors.New("simulated: the file is in use")
		}
		return prev(parent, name)
	}

	job.workDone()
	assert.Zero(t, len(videoJobSlots), "the slot is free all the same")
	assert.Contains(t, logged.String(), "removing the temp directory of video message 77: simulated: the file is in use")
	assert.NotContains(t, logged.String(), "SECRET")
	assert.FileExists(t, path, "left for the next try")
	_, err = job.writeDownload([]byte("again"))
	assert.ErrorIs(t, err, errVideoJobDone, "nothing is written once the work is done")
	assert.ErrorIs(t, job.makeDir(), errVideoJobDone, "nor a directory made")

	job.end()
	assert.NoFileExists(t, path, "the job's end tries again, and removes it")
	assert.Empty(t, videoJobDirs())
	requireJobsFree(t, b)
}

// E5 (the scoped review's SM1): a watched video's record carries its
// sheet's upload's expiry, the backstop for an upload no row would hold:
// counted from before the video's job wait (a conservative start), as a
// photo's is; a note, which uploads nothing, carries none.
func TestRecordWrite_AWatchedVideosSheetRecordsItsUploadsExpiry(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	tools := standInVideoTools(t)
	one := 1
	b.config.RetentionDays = &one // the uploads expire, two days on
	want := b.uploadsExpireAt(b.guardedNow())
	require.NotNil(t, want)
	files.put("v91", standInClip)
	b.handleUpdate(context.Background(), nil, privateVideo(91, "", models.Video{Duration: 5}))
	waitAllIdle(t, b)

	row := rowOf(t, b, chatKey(ownerChat), 91)
	require.Len(t, row.ImageFileIDs, 1)
	require.NotNil(t, row.UploadsExpireAt, "the sheet's upload's expiry is recorded")
	assert.WithinDuration(t, *want, *row.UploadsExpireAt, time.Minute)

	tools.mu.Lock()
	tools.probeErr = fmt.Errorf("%w: codec %q", errUnsupportedMedia, "x")
	tools.mu.Unlock()
	files.put("v92", standInClip)
	b.handleUpdate(context.Background(), nil, privateVideo(92, "", models.Video{Duration: 5}))
	waitAllIdle(t, b)
	noted := rowOf(t, b, chatKey(ownerChat), 92)
	require.Len(t, noted.MediaNotes, 1)
	assert.Nil(t, noted.UploadsExpireAt, "a note uploads nothing, and records no expiry")
}

// E5 (the scoped review's SM9): a video whose message is deleted while it
// is saved (saveVideo looks again once its record is stored, and refuses it
// with errItemDeleted) is stopped, not failed: no note is ever written for
// it, not even while its deletion is owed and not yet paid, nothing is asked
// of the model, and nothing of it is kept.
func TestVideoJob_ADeletionDuringItsSaveStopsItWithNoNote(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, how := range []string{"buried", "owed"} {
		t.Run(how, func(t *testing.T) {
			b, stub, _, files := videoTurnBot(t)
			logged := captureInfo(t)
			_ = captureErrors(t)
			standInVideoTools(t)
			files.put("v93", standInClip)
			b.getOrCreateChatMemory(shopChat)
			var fired atomic.Bool
			require.NoError(t, b.db.Callback().Create().Before("gorm:begin_transaction").Register("test:delete_during_save", func(db *gorm.DB) {
				if _, ok := db.Statement.Dest.(*Video); ok && fired.CompareAndSwap(false, true) {
					deleteItem(b, how, 93) // past the save's first look, before its second
				}
			}))
			t.Cleanup(func() { _ = b.db.Callback().Create().Remove("test:delete_during_save") })

			b.handleUpdate(context.Background(), nil, shopVideo(93, "SECRET caption", models.Video{Duration: 5}))
			waitAllIdle(t, b)

			require.True(t, fired.Load())
			assert.Zero(t, notedRows(t, b), "no note, before the debt is paid as after")
			assert.Contains(t, logged.String(), "not watched: it was deleted as it was saved")
			assert.NotContains(t, logged.String(), "its save failed")
			assert.NotContains(t, logged.String(), "its save had failed too", "R2-3: its save had not failed")
			assert.Empty(t, stub.requestBetas(), "nothing is asked of the model")
			assert.Zero(t, stub.uploadCount(), "nothing is uploaded")
			b.payDebts()
			assert.Empty(t, liveVideos(t, b, shopChat), "nothing of it is kept")
			assert.Zero(t, notedRows(t, b))
			requireJobsFree(t, b)
		})
	}
}

// HC2-44: a video whose message's deletion lands just before the save
// writes its file (the deletion's tombstone, then its drop of the message's
// videos, which takes the record and removes the video's directory, so the
// write fails) is logged as deleted as it was saved, with the bot's prefix
// (the failed write's error carried in its text: R2-3), never as a save
// that failed; it is stopped, with no note, and nothing of it is kept.
func TestVideoJob_ADeletionJustBeforeItsFileIsWrittenIsLoggedAsOne(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	logged := captureInfo(t)
	_ = captureErrors(t)
	standInVideoTools(t)
	files.put("v93", standInClip)
	b.getOrCreateChatMemory(shopChat)
	write := writeStoredVideo
	t.Cleanup(func() { writeStoredVideo = write })
	var landed atomic.Bool
	var rowID atomic.Uint64
	writeStoredVideo = func(dir *os.Root, name string, data []byte) error {
		if landed.CompareAndSwap(false, true) {
			var row Message
			if b.db.Where("telegram_message_id = ?", 93).Limit(1).Find(&row).Error == nil {
				rowID.Store(uint64(row.ID)) // the row the job logs by
			}
			b.buryMessages(shopChat, []int{93})
			b.dropVideosOfItems(shopChat, map[int]bool{93: true}, "its message was deleted")
		}
		return write(dir, name, data)
	}

	b.handleUpdate(context.Background(), nil, shopVideo(93, "SECRET caption", models.Video{Duration: 5}))
	waitAllIdle(t, b)

	require.True(t, landed.Load(), "the deletion landed before the write")
	require.NotZero(t, rowID.Load())
	assert.Contains(t, logged.String(), fmt.Sprintf("[%s] video message %d in chat %v not watched: it was deleted as it was saved", b.config.ID, rowID.Load(), shopChat))
	assert.NotContains(t, logged.String(), "its save failed")
	assert.Zero(t, notedRows(t, b), "no note")
	assert.Empty(t, stub.requestBetas(), "nothing is asked of the model")
	assert.Empty(t, liveVideos(t, b, shopChat), "nothing of it is kept")
	requireJobsFree(t, b)
}

// R2-3 (blind F5): a save that fails for its own reason (here its write,
// on a full disk) as its message's deletion lands is still the deletion's,
// and carries that failure too: the job's log line, IDs and the error's
// text alone, shows both. It is stopped, with no note, and nothing of it is
// kept.
func TestVideoJob_ASaveThatFailsAsItsMessageIsDeletedLogsItsOwnFailureToo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	logged := captureInfo(t)
	_ = captureErrors(t)
	standInVideoTools(t)
	files.put("v93", standInClip)
	b.getOrCreateChatMemory(shopChat)
	write := writeStoredVideo
	t.Cleanup(func() { writeStoredVideo = write })
	full := errors.New("no space left on the device (test)")
	var landed atomic.Bool
	var rowID atomic.Uint64
	writeStoredVideo = func(*os.Root, string, []byte) error {
		if landed.CompareAndSwap(false, true) {
			var row Message
			if b.db.Where("telegram_message_id = ?", 93).Limit(1).Find(&row).Error == nil {
				rowID.Store(uint64(row.ID))
			}
			b.buryMessages(shopChat, []int{93})
			b.dropVideosOfItems(shopChat, map[int]bool{93: true}, "its message was deleted")
		}
		return full // its own failure: nothing written
	}

	b.handleUpdate(context.Background(), nil, shopVideo(93, "SECRET caption", models.Video{Duration: 5}))
	waitAllIdle(t, b)

	require.True(t, landed.Load(), "the deletion landed as the save failed")
	require.NotZero(t, rowID.Load())
	var line string
	for l := range strings.SplitSeq(logged.String(), "\n") {
		if strings.Contains(l, "not watched: it was deleted as it was saved") {
			line = l
		}
	}
	assert.True(t, strings.HasPrefix(line, fmt.Sprintf("[%s] video message %d in chat %v not watched: it was deleted as it was saved: ", b.config.ID, rowID.Load(), shopChat)), line)
	assert.True(t, strings.HasSuffix(line, errItemDeleted.Error()+"; its save had failed too: "+full.Error()), line)
	assert.NotContains(t, logged.String(), "SECRET")
	assert.Zero(t, notedRows(t, b), "no note")
	assert.Empty(t, stub.requestBetas(), "nothing is asked of the model")
	assert.Empty(t, liveVideos(t, b, shopChat), "nothing of it is kept")
	requireJobsFree(t, b)
}

// E5 (the scoped review's SM11): a video's live checks read its row from
// the database, which is what tells of a deletion whose tombstone expired
// while the video waited for its conversation's job: its message deleted
// (its row gone), then tombstoneTTL passed, so no tombstone, no clear and no
// debt is left to tell. Once it has the job it is never asked for, and
// nothing of it is kept.
func TestVideoJob_ADeletionWhoseTombstoneExpiredWhileItWaitedIsFound(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	tools := standInVideoTools(t)
	files.put("v94", standInClip)
	files.put("v95", standInClip)
	b.getOrCreateChatMemory(shopChat)
	release := files.holdFile(t, "v94")
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		b.handleUpdate(context.Background(), nil, shopVideo(94, "first", models.Video{Duration: 5}))
	}()
	await(t, files.entered, "the first's download")
	go func() {
		defer wg.Done()
		b.handleUpdate(context.Background(), nil, shopVideo(95, "SECOND", models.Video{Duration: 5}))
	}()
	requireQueued(t, b, shopChat, 1)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 95))
	require.Zero(t, rowOf(t, b, shopChat, 95).ID, "the deletion took its row")
	b.clock.(*MockClock).Advance(tombstoneTTL) // its tombstone expires while it waits
	require.False(t, b.buried(shopChat, 95))

	release()
	awaitGroup(t, &wg, "both videos' updates")
	waitAllIdle(t, b)

	assert.Zero(t, files.gotten("v95"), "never asked for")
	assert.Equal(t, int32(1), tools.probes.Load(), "the first's probe alone")
	for _, v := range liveVideos(t, b, shopChat) {
		assert.Equal(t, 94, v.TelegramMessageID, "nothing of the second is kept")
	}
	for i := range stub.requestBetas() {
		assert.False(t, requestHas(t, stub, i, "SECOND"), "nor asked of the model")
	}
	requireJobsFree(t, b)
}

// How go-telegram/bot dispatches updates (Task 5's check): its worker hands
// each update to its handler on a goroutine of its own (the bot's options
// do not make handlers synchronous), so a video waiting for its job, or
// held in its download, never blocks another chat's update.
func TestTelegramOptions_AWaitingVideoBlocksNoOtherChat(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	standInVideoTools(t)
	files.put("v110", standInClip)
	release := files.holdFile(t, "v110")
	lib, err := bot.New("123:not-a-real-token", b.telegramOptions()...)
	require.NoError(t, err)

	lib.ProcessUpdate(context.Background(), privateVideo(110, "held", models.Video{Duration: 5}))
	await(t, files.entered, "the held video's download")
	lib.ProcessUpdate(context.Background(), businessText("bc1", 111, customer, "is the shop open?"))

	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, time.Millisecond,
		"the other chat's text is answered while the video is held")
	assert.True(t, requestHas(t, stub, 0, "is the shop open?"))
	release()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 2 }, 5*time.Second, time.Millisecond)
	waitAllIdle(t, b)
	assert.True(t, slices.ContainsFunc([]int{0, 1}, func(i int) bool { return requestHas(t, stub, i, "held") }))
}

// V5, I2: a video stored before the bot watched videos (with video off:
// aside, its caption lost, no note) is never answered once video is on:
// after a restart's reload, a later turn reads nothing of it, no note is
// written for it, and it is never downloaded.
func TestUpgrade_AVideoStoredWithVideoOffIsNeverAnswered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	video := b.video
	b.video = nil
	files.put("v120", standInClip)
	b.handleUpdate(context.Background(), nil, privateVideo(120, "old clip", models.Video{Duration: 5}))
	waitAllIdle(t, b)
	b.video = video // video on, as after an upgrade and a restart
	b.chatMemoriesMu.Lock()
	delete(b.chatMemories, chatKey(ownerChat))
	b.chatMemoriesMu.Unlock()

	b.handleUpdate(context.Background(), nil, directText(121, owner, "hello"))
	waitAllIdle(t, b)

	require.Len(t, stub.requestBetas(), 1)
	assert.Equal(t, []string{"text:hello"}, lastBlocks(t, stub, 0), "the old video is nowhere in the request")
	assert.Zero(t, notedRows(t, b), "and gets no note")
	assert.Zero(t, files.gotten("v120"))
}

// raiseTo raises v to n, if n is higher.
func raiseTo(v *atomic.Int32, n int32) {
	for {
		m := v.Load()
		if n <= m || v.CompareAndSwap(m, n) {
			return
		}
	}
}

// V2 (Task 3 r3): a single video's row, listing [30,30], [30] or nothing,
// goes whole with its message's deletion, before any strip of its images,
// after one, or after all: the row, its caption and its video go for good.
func TestDeletion_ASingleVideoRowGoesWithItsMessageAfterAnyStrips(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, c := range map[string]struct {
		items  []int
		images []string
	}{
		"[30,30]": {[]int{30, 30}, []string{"a", "b"}},
		"[30]":    {[]int{30}, []string{"a"}},
		"NULL":    {nil, []string{"a"}},
	} {
		for strips := 0; strips <= len(c.images); strips++ {
			t.Run(fmt.Sprintf("%s after %d strip(s)", name, strips), func(t *testing.T) {
				b, _ := businessVideoBot(t)
				_ = captureInfo(t)
				_ = captureErrors(t)
				row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "SECRET caption", true)
				row.TelegramMessageID, row.TelegramMessageIDs, row.ImageFileIDs = 30, c.items, c.images
				require.NoError(t, b.storeMessage(&row))
				v := saveTestVideo(t, b, shopChat, 30, 64)
				require.NoError(t, b.linkVideoToMessage(v.ID, row.ID))
				b.getOrCreateChatMemory(shopChat)
				for _, fid := range c.images[:strips] {
					_, err := b.stripUploads(row.ID, map[string]bool{fid: true})
					require.NoError(t, err)
				}

				b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 30))
				waitAllIdle(t, b)

				assert.Zero(t, rowOf(t, b, shopChat, 30).ID, "the row goes for good")
				assert.False(t, storedAnywhere(t, b, "SECRET caption"))
				requireVideoGone(t, b, v)
			})
		}
	}
}

// Scoped Task 5 r2 F5 (its probe SR3, adopted): a panic at a step of a
// video job (in the probe, in the render, at the live check after the
// render, at the record write) is recovered by handleUpdate, and the job
// lets go of everything it held: its slot, its directory with the download
// in it, and its conversation, so the conversation's next video is watched.
// The panic's log line holds no caption.
func TestVideoJob_APanicAtAnyStepFreesTheJob(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	steps := []struct {
		name string
		arm  func(t *testing.T, b *Bot, tools *standInTools)
	}{
		{"in the probe", func(t *testing.T, _ *Bot, tools *standInTools) {
			var once atomic.Bool
			tools.beforeProbe = func() {
				if once.CompareAndSwap(false, true) {
					panic("simulated: the probe")
				}
			}
		}},
		{"in the render", func(t *testing.T, _ *Bot, tools *standInTools) {
			var once atomic.Bool
			tools.inRender = func() {
				if once.CompareAndSwap(false, true) {
					panic("simulated: the render")
				}
			}
		}},
		{"at the live check after the render", func(t *testing.T, b *Bot, tools *standInTools) {
			var rendered, once atomic.Bool
			tools.inRender = func() { rendered.Store(true) }
			require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("panic:after_render", func(db *gorm.DB) {
				if rendered.Load() && once.CompareAndSwap(false, true) {
					panic("simulated: the live check")
				}
			}))
			t.Cleanup(func() { _ = b.db.Callback().Query().Remove("panic:after_render") })
		}},
		{"at the record write", func(t *testing.T, b *Bot, _ *standInTools) {
			var once atomic.Bool
			require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("panic:record", func(db *gorm.DB) {
				if _, ok := db.Statement.Dest.(*Message); ok && slices.Contains(db.Statement.Selects, "MediaNotes") && once.CompareAndSwap(false, true) {
					panic("simulated: the record write")
				}
			}))
			t.Cleanup(func() { _ = b.db.Callback().Update().Remove("panic:record") })
		}},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			b, _, _, files := videoTurnBot(t)
			logged := captureErrorsLocked(t)
			_ = captureInfo(t)
			tools := standInVideoTools(t)
			k := chatKey(ownerChat)
			b.getOrCreateChatMemory(k)
			files.put("v62", standInClip)
			files.put("v63", standInClip)
			step.arm(t, b, tools)
			first := make(chan struct{})
			go func() {
				defer close(first)
				b.handleUpdate(context.Background(), nil, privateVideo(62, "SECRET caption", models.Video{Duration: 5}))
			}()
			await(t, first, "the first update's end")
			waitAllIdle(t, b)
			assert.Contains(t, logged.String(), "PANIC recovered")
			assert.NotContains(t, logged.String(), "SECRET")
			assert.Empty(t, videoJobDirs(), "no directory left")
			assert.Empty(t, videoTempFiles(), "no download left")
			requireJobsFree(t, b)

			second := make(chan struct{})
			go func() {
				defer close(second)
				b.handleUpdate(context.Background(), nil, privateVideo(63, "", models.Video{Duration: 5}))
			}()
			await(t, second, "the conversation's next video")
			waitAllIdle(t, b)
			assert.Len(t, rowOf(t, b, k, 63).ImageLabels, 1, "the conversation's next video is watched")
			requireJobsFree(t, b)
		})
	}
}
