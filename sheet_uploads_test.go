package main

// HC2-23 (batch C3, rulings 1 to 3): the process has at most
// maxSheetUploads uploads of video sheets and of album videos' not-watched
// pictures in flight at once. A sheet asks for its token once its render
// returned, so a waiting one holds no job slot; the wait ends with its
// update's context or once sheetUploadWait runs out, and its message is
// checked again after it. A photo's upload never waits for it.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// awaitUploadWait waits until item id's picture is logged waiting for a
// sheet upload token (takeSheetUpload), failing the test after 10 s.
func awaitUploadWait(t *testing.T, logged *lockedBuffer, id int) {
	t.Helper()
	item := fmt.Sprintf("item %d of message row ", id)
	require.Eventually(t, func() bool {
		for line := range strings.SplitSeq(logged.String(), "\n") {
			if strings.Contains(line, item) && strings.Contains(line, "waits for an upload") {
				return true
			}
		}
		return false
	}, 10*time.Second, time.Millisecond, "item %d waits for an upload token", id)
}

// shortenUploadWait makes a wait for a sheet upload token run out after d.
func shortenUploadWait(t *testing.T, d time.Duration) {
	t.Helper()
	prev := sheetUploadWait
	sheetUploadWait = d
	t.Cleanup(func() { sheetUploadWait = prev })
}

// With 4 sheets' uploads held at the Files API, a fifth chat's video is
// fetched and rendered, and its sheet then waits for a token holding no
// job slot; a sixth chat's video is fetched and rendered meanwhile, and
// waits too. Once the uploads are let go, all six are watched.
func TestSheetUploads_AFifthSheetWaitsHoldingNoSlotWhileASixthIsRendered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	logged := captureInfoLocked(t)
	tools := standInVideoTools(t)
	started, release := stub.holdUploads(t)
	var wg sync.WaitGroup
	send := func(i int) {
		u := &models.User{ID: int64(9400 + i), Username: fmt.Sprintf("u%d", i)}
		name := fmt.Sprintf("v%d", 140+i)
		files.put(name, standInClip)
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: 140 + i,
				Chat: models.Chat{ID: u.ID, Type: models.ChatTypePrivate}, From: u, Video: &models.Video{FileID: name, Duration: 5}}})
		}()
	}
	for i := range 4 { // the limit's size, ruling 2
		send(i)
	}
	for range 4 {
		await(t, started, "an upload")
	}
	assert.Equal(t, 4, len(sheetUploadTokens), "the four uploads hold the four tokens")

	send(4)
	awaitUploadWait(t, logged, 144)
	assert.Equal(t, int32(5), tools.renders.Load(), "the fifth sheet is rendered before it waits")
	assert.Zero(t, len(videoJobSlots), "and waits holding no slot")
	select {
	case <-started:
		t.Fatal("a fifth upload started while four were held")
	case <-time.After(200 * time.Millisecond):
	}

	send(5)
	awaitUploadWait(t, logged, 145)
	assert.Equal(t, 1, files.gotten("v145"), "the sixth chat's video is fetched meanwhile")
	assert.Equal(t, int32(6), tools.renders.Load(), "and rendered")
	assert.Zero(t, len(videoJobSlots))

	release()
	awaitGroup(t, &wg, "the six chats' updates")
	waitAllIdle(t, b)
	for i := range 6 {
		assert.Len(t, rowOf(t, b, chatKey(int64(9400+i)), 140+i).ImageLabels, 1, "v%d is watched", 140+i)
	}
	assert.Equal(t, 6, stub.uploadCount())
	requireJobsFree(t, b)
}

// A sheet waiting while every token is held uploads once one is given
// back, and gives its own back once its upload returned.
func TestSheetUploads_AWaiterUploadsOnceATokenIsGivenBack(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	logged := captureInfoLocked(t)
	standInVideoTools(t)
	release := holdSlots(t, sheetUploadTokens)
	files.put("v150", standInClip)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, privateVideo(150, "", models.Video{Duration: 5}))
	}()
	awaitUploadWait(t, logged, 150)
	select {
	case <-done:
		t.Fatal("its update ended while every token was held")
	case <-time.After(200 * time.Millisecond):
	}
	assert.Zero(t, stub.uploadCount(), "nothing is uploaded while every token is held")

	<-sheetUploadTokens // one of the uploads in flight ends
	await(t, done, "the waiter's update")
	waitAllIdle(t, b)
	assert.Equal(t, 1, stub.uploadCount(), "its upload went once a token was given back")
	assert.Len(t, rowOf(t, b, chatKey(ownerChat), 150).ImageLabels, 1, "and it is watched")
	assert.Equal(t, maxSheetUploads-1, len(sheetUploadTokens), "its token went back once its upload returned")
	release()
	requireJobsFree(t, b)
}

// A wait for a token that ends with its update's context, or runs out,
// uploads nothing and gives back no token, as it took none: the update's
// end stops the video (no note, the row stays aside); a wait that runs out
// fails as a failed upload does ("could not be processed").
func TestSheetUploads_AWaitThatEndsUploadsNothingAndTakesNoToken(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, runsOut := range []bool{false, true} {
		t.Run(map[bool]string{false: "its update ends", true: "it runs out"}[runsOut], func(t *testing.T) {
			b, stub, _, files := videoTurnBot(t)
			logged := captureInfoLocked(t)
			_ = captureErrors(t)
			standInVideoTools(t)
			release := holdSlots(t, sheetUploadTokens)
			if runsOut {
				shortenUploadWait(t, 300*time.Millisecond)
			}
			files.put("v151", standInClip)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(ctx, nil, privateVideo(151, "", models.Video{Duration: 5}))
			}()
			awaitUploadWait(t, logged, 151)
			if !runsOut {
				cancel()
			}
			await(t, done, "the update's end")
			waitAllIdle(t, b)

			assert.Equal(t, maxSheetUploads, len(sheetUploadTokens), "it gave back no token it never took")
			assert.Zero(t, stub.uploadCount(), "nothing is uploaded")
			assert.Empty(t, liveVideos(t, b, chatKey(ownerChat)), "no video is kept")
			row := rowOf(t, b, chatKey(ownerChat), 151)
			if runsOut {
				note := "[Video 0:05, " + videoSizeMB(int64(len(standInClip))) + " MB: not watched — " + videoFailed + "]"
				assert.Equal(t, []MediaNote{{TelegramMessageID: 151, Note: note}}, row.MediaNotes, "it fails as a failed upload does")
				assert.Len(t, stub.requestBetas(), 1, "and is answered from its note")
			} else {
				assert.True(t, row.Aside, "its update ended: the row stays aside")
				assert.True(t, isNull(t, b, row.ID, "media_notes"), "with no note")
				assert.Empty(t, stub.requestBetas(), "and no turn")
			}
			release()
			requireJobsFree(t, b)
		})
	}
}

// A sheet whose message is deleted or cleared while it waits for a token is
// checked again once it has one: it is not uploaded, and its token goes
// back at once.
func TestSheetUploads_ASheetWhoseMessageGoesDuringTheWaitIsNotUploaded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, rm := range videoRemovals {
		t.Run(rm.name, func(t *testing.T) {
			b, stub, _, files := videoTurnBot(t)
			logged := captureInfoLocked(t)
			_ = captureErrors(t)
			standInVideoTools(t)
			release := holdSlots(t, sheetUploadTokens)
			files.put("v152", standInClip)
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(context.Background(), nil, rm.update(152, "SECRET", models.Video{Duration: 5}))
			}()
			awaitUploadWait(t, logged, 152)
			rm.remove(t, b, 152)
			<-sheetUploadTokens // one of the uploads in flight ends: the waiter takes its token
			await(t, done, "the update's end")
			waitAllIdle(t, b)
			b.payDebts()

			assert.Zero(t, stub.uploadCount(), "not uploaded")
			assert.Equal(t, maxSheetUploads-1, len(sheetUploadTokens), "its token went back")
			assert.Empty(t, liveVideos(t, b, rm.k), "no video is kept")
			for i := range stub.requestBetas() {
				assert.False(t, requestHas(t, stub, i, "SECRET"), "nor asked of the model")
			}
			release()
			requireJobsFree(t, b)
		})
	}
}

// A sheet whose upload fails gives its token back, and is "could not be
// processed", as before.
func TestSheetUploads_AFailedUploadGivesItsTokenBack(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	standInVideoTools(t)
	stub.mu.Lock()
	stub.failUploads = true
	stub.mu.Unlock()
	files.put("v153", standInClip)
	b.handleUpdate(context.Background(), nil, privateVideo(153, "", models.Video{Duration: 5}))
	waitAllIdle(t, b)

	note := "[Video 0:05, " + videoSizeMB(int64(len(standInClip))) + " MB: not watched — " + videoFailed + "]"
	assert.Equal(t, []MediaNote{{TelegramMessageID: 153, Note: note}}, rowOf(t, b, chatKey(ownerChat), 153).MediaNotes)
	assert.Zero(t, len(sheetUploadTokens), "its token went back")
	requireJobsFree(t, b)
}

// An upload that panics while it holds its token, after a wait for it
// (here in its message's check, asked again once the wait ended with a
// token), gives the token back as it unwinds, as every other way out does,
// and uploads nothing (batch C3's scoped review, S2 and survivor M1).
func TestSheetUploads_APanicAfterTheWaitGivesItsTokenBack(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, _ := videoTurnBot(t)
	logged := captureInfoLocked(t)
	release := holdSlots(t, sheetUploadTokens)
	checks := 0
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		_, _ = b.uploadLimited(context.Background(), Message{ID: 8}, 903, []byte{0xFF, 0xD8, 0xFF, 0xD9}, func() error {
			checks++
			if checks == 2 { // the check asked again after the wait
				panic("simulated: the check after the wait")
			}
			return nil
		})
	}()
	awaitUploadWait(t, logged, 903)
	<-sheetUploadTokens // one of the uploads in flight ends: the waiter takes its token
	r := await(t, (<-chan any)(done), "the waiter's panic")

	require.NotNil(t, r, "it panicked")
	assert.Equal(t, 2, checks, "in the check asked again after the wait")
	assert.Zero(t, stub.uploadCount(), "nothing uploaded")
	assert.Equal(t, maxSheetUploads-1, len(sheetUploadTokens), "its token went back: only the 3 still held here are")
	release()
	requireJobsFree(t, b)
}

// An album video's not-watched picture waits for the same tokens, and
// uploads once one is given back.
func TestSheetUploads_ANotWatchedPictureTakesTheSameLimit(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files, _ := albumBot(t)
	logged := captureInfoLocked(t)
	release := holdSlots(t, sheetUploadTokens)
	b.handleUpdate(context.Background(), nil, albumOf(false, 160, notWatchedItem(160, false)))
	awaitUploadWait(t, logged, 160)
	time.Sleep(200 * time.Millisecond)
	assert.Zero(t, stub.uploadCount(), "its picture waits while every token is held")
	assert.Empty(t, stub.requestBetas(), "and the album with it")

	<-sheetUploadTokens // one of the uploads in flight ends
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond, "the album is answered")
	waitAlbumsDone(t, b)
	assert.Equal(t, 1, stub.uploadCount())
	assert.True(t, uploadedWith(stub, placeholderJPEG()), "its picture, the placeholder")
	assert.Zero(t, files.gotten("v160"), "the video itself is never asked for")
	assert.Equal(t, maxSheetUploads-1, len(sheetUploadTokens), "its token went back")
	release()
	requireJobsFree(t, b)
}

// A photo's upload, a single photo's or an album's, never waits for the
// sheet upload tokens, on a bot with video on or off.
func TestSheetUploads_APhotosUploadNeverWaitsForThem(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, on := range []bool{true, false} {
		for _, album := range []bool{false, true} {
			t.Run(fmt.Sprintf("video on %t, album %t", on, album), func(t *testing.T) {
				b, stub, _, _, _ := albumBot(t, 170, 171, 172)
				if !on {
					b.video = nil
				}
				release := holdSlots(t, sheetUploadTokens)
				if album {
					sendAlbum(t, b, stub, albumOf(false, 171, photoMedia(171, "two")), albumOf(false, 172, photoMedia(172, "")))
					assert.Equal(t, 2, stub.uploadCount(), "both photos uploaded at once")
				} else {
					m := photoMedia(170, "one")
					m.ID, m.Chat, m.From = 170, models.Chat{ID: ownerChat, Type: models.ChatTypePrivate}, owner
					done := make(chan struct{})
					go func() {
						defer close(done)
						b.handleUpdate(context.Background(), nil, &models.Update{Message: &m})
					}()
					await(t, done, "the photo's update")
					waitAllIdle(t, b)
					assert.Equal(t, 1, stub.uploadCount(), "the photo uploaded at once")
					assert.Len(t, stub.requestBetas(), 1, "and answered")
				}
				assert.Equal(t, maxSheetUploads, len(sheetUploadTokens), "no token taken or given back")
				release()
				requireJobsFree(t, b)
			})
		}
	}
}
