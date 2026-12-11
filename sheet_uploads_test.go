package main

// HC2-23 (batch C3, rulings 1 to 3; per bot since batch D2, rulings 1 and
// 2): each bot has at most maxSheetUploads uploads of video sheets in
// flight at once, in a pool of its own (sheetUploadPool); an album video's
// not-watched picture is uploaded outside it, as a photo is (batch D2,
// ruling 3), and an album's sheets wait out sheetUploadWait once at most
// (ruling 4). A sheet asks for its token once its render returned, so a
// waiting one holds no job slot; the wait ends with its update's context
// or once sheetUploadWait runs out, and its message is checked again after
// it. A photo's upload never waits for it.

import (
	"context"
	"errors"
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
	assert.Equal(t, 4, len(b.sheetUploadPool()), "the four uploads hold the four tokens")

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
	release := holdSlots(t, b.sheetUploadPool())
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

	<-b.sheetUploadPool() // one of the uploads in flight ends
	await(t, done, "the waiter's update")
	waitAllIdle(t, b)
	assert.Equal(t, 1, stub.uploadCount(), "its upload went once a token was given back")
	assert.Len(t, rowOf(t, b, chatKey(ownerChat), 150).ImageLabels, 1, "and it is watched")
	assert.Equal(t, maxSheetUploads-1, len(b.sheetUploadPool()), "its token went back once its upload returned")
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
			release := holdSlots(t, b.sheetUploadPool())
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

			assert.Equal(t, maxSheetUploads, len(b.sheetUploadPool()), "it gave back no token it never took")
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
			release := holdSlots(t, b.sheetUploadPool())
			files.put("v152", standInClip)
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(context.Background(), nil, rm.update(152, "SECRET", models.Video{Duration: 5}))
			}()
			awaitUploadWait(t, logged, 152)
			rm.remove(t, b, 152)
			<-b.sheetUploadPool() // one of the uploads in flight ends: the waiter takes its token
			await(t, done, "the update's end")
			waitAllIdle(t, b)
			b.payDebts()

			assert.Zero(t, stub.uploadCount(), "not uploaded")
			assert.Equal(t, maxSheetUploads-1, len(b.sheetUploadPool()), "its token went back")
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
	assert.Zero(t, len(b.sheetUploadPool()), "its token went back")
	requireJobsFree(t, b)
}

// An upload that panics while it holds its token, after a wait for it
// (here in its message's check, asked again once the wait ended with a
// token), gives the token back as it unwinds, as every other way out does,
// and uploads nothing (batch C3's scoped review, S2 and survivor M1).
func TestSheetUploads_APanicAfterTheWaitGivesItsTokenBack(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, _ := videoTurnBot(t)
	logged := captureInfoLocked(t)
	release := holdSlots(t, b.sheetUploadPool())
	checks := 0
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		_, _ = b.uploadLimited(context.Background(), Message{ID: 8}, 903, []byte{0xFF, 0xD8, 0xFF, 0xD9}, false, func() error {
			checks++
			if checks == 2 { // the check asked again after the wait
				panic("simulated: the check after the wait")
			}
			return nil
		})
	}()
	awaitUploadWait(t, logged, 903)
	<-b.sheetUploadPool() // one of the uploads in flight ends: the waiter takes its token
	r := await(t, (<-chan any)(done), "the waiter's panic")

	require.NotNil(t, r, "it panicked")
	assert.Equal(t, 2, checks, "in the check asked again after the wait")
	assert.Zero(t, stub.uploadCount(), "nothing uploaded")
	assert.Equal(t, maxSheetUploads-1, len(b.sheetUploadPool()), "its token went back: only the 3 still held here are")
	release()
	requireJobsFree(t, b)
}

// An album video's not-watched picture never waits for the sheet upload
// tokens (batch D2, ruling 3; batch C3 had it take the same limit): with
// every one of the bot's tokens held, its picture uploads at once, as a
// photo's would, and its album is answered.
func TestSheetUploads_ANotWatchedPictureNeverWaitsForThem(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files, _ := albumBot(t)
	logged := captureInfoLocked(t)
	release := holdSlots(t, b.sheetUploadPool())
	b.handleUpdate(context.Background(), nil, albumOf(false, 160, notWatchedItem(160, false)))
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond,
		"the album is answered while every token is held")
	waitAlbumsDone(t, b)
	assert.Zero(t, uploadWaits(logged.String(), 160), "its picture never waits")
	assert.Equal(t, 1, stub.uploadCount())
	assert.True(t, uploadedWith(stub, placeholderJPEG()), "its picture, the placeholder")
	assert.Less(t, len(placeholderJPEG()), 1000, "which is under 1 kB, as notWatchedPicture's comment says")
	assert.Zero(t, files.gotten("v160"), "the video itself is never asked for")
	assert.Equal(t, maxSheetUploads, len(b.sheetUploadPool()), "no token taken or given back")
	release()
	requireJobsFree(t, b)
}

// An album video whose sheet's wait for a token runs out is labelled "could
// not be processed" and gets its not-watched picture with no second wait,
// as that picture takes no token (batch D2, ruling 3; blind C3's P2 and
// scoped C3's S3, adopted and inverted: before, the picture waited again,
// and its wait running out too failed the whole album, its photo's upload
// deleted again and the user told). The album is answered: its photo, and
// the video's picture labelled with its note.
func TestSheetUploads_AnAlbumVideoWhoseSheetsWaitRunsOutGetsItsPictureWithNoSecondWait(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, tg, files, _ := albumBot(t, 800)
	logged := captureInfoLocked(t)
	release := holdSlots(t, b.sheetUploadPool())
	shortenUploadWait(t, 400*time.Millisecond)
	files.put("v801", standInClip)
	sendAlbum(t, b, stub,
		albumOf(false, 800, photoMedia(800, "cap")),
		albumOf(false, 801, videoMedia(801, "", models.Video{Duration: 5})))

	assert.Equal(t, 1, uploadWaits(logged.String(), 801), "the sheet's wait alone: none for its picture")
	row := albumRowOf(t, b, chatKey(ownerChat), 800)
	assert.Equal(t, []int{800, 801}, row.TelegramMessageIDs, "the album is answered whole")
	note := "[Video 0:05, " + videoSizeMB(int64(len(standInClip))) + " MB: not watched — " + videoFailed + "]"
	assert.Equal(t, []string{"", note}, row.ImageLabels, "the video's picture labelled with its note")
	assert.Equal(t, 2, stub.uploadCount(), "the photo and the video's picture")
	assert.True(t, uploadedWith(stub, placeholderJPEG()), "its picture, the placeholder: it has no preview frame")
	assert.Empty(t, stub.deletedFiles(), "nothing uploaded is deleted again")
	assert.Empty(t, liveVideos(t, b, chatKey(ownerChat)), "its video is not kept")
	assert.NotContains(t, sentTexts(tg.sent), "Sorry, I couldn't process one of your images.")
	assert.Equal(t, maxSheetUploads, len(b.sheetUploadPool()), "no token taken or given back")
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
				release := holdSlots(t, b.sheetUploadPool())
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
				assert.Equal(t, maxSheetUploads, len(b.sheetUploadPool()), "no token taken or given back")
				release()
				requireJobsFree(t, b)
			})
		}
	}
}

// uploadWaits is how many times item id's picture is logged waiting for a
// sheet upload token (takeSheetUpload).
func uploadWaits(logged string, id int) int {
	item := fmt.Sprintf("item %d of message row ", id)
	n := 0
	for line := range strings.SplitSeq(logged, "\n") {
		if strings.Contains(line, item) && strings.Contains(line, "waits for an upload") {
			n++
		}
	}
	return n
}

// One bot's slow Files API holds that bot's 4 tokens alone (batch D2,
// rulings 1 and 2; blind C3's P1, adopted): with bot A's 4 sheets' uploads
// held at its Files API, bot B's video, its own Files API healthy, has its
// sheet uploaded at once, with no wait, and is watched. Before D2 the 4
// tokens were the process's, and bot B's sheet waited for bot A's uploads
// and failed ("could not be processed"). The wait is shortened, so one
// that waited for bot A's tokens would run out within the test.
func TestSheetUploads_OneBotsHeldUploadsLeaveAnotherBotsSheetToUploadAtOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	bA, stubA, _, filesA := videoTurnBot(t)
	bB, stubB, _, filesB := videoTurnBot(t)
	logged := captureInfoLocked(t)
	_ = captureErrors(t)
	standInVideoTools(t)
	shortenUploadWait(t, 2*time.Second)
	started, release := stubA.holdUploads(t)
	var wg sync.WaitGroup
	for i := range maxSheetUploads {
		u := &models.User{ID: int64(9700 + i), Username: fmt.Sprintf("a%d", i)}
		name := fmt.Sprintf("v%d", 700+i)
		filesA.put(name, standInClip)
		wg.Add(1)
		go func() {
			defer wg.Done()
			bA.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: 700 + i,
				Chat: models.Chat{ID: u.ID, Type: models.ChatTypePrivate}, From: u, Video: &models.Video{FileID: name, Duration: 5}}})
		}()
	}
	for range maxSheetUploads {
		await(t, started, "bot A's upload")
	}
	assert.Equal(t, maxSheetUploads, len(bA.sheetUploadPool()), "bot A's uploads hold its 4 tokens")

	filesB.put("v750", standInClip)
	bB.handleUpdate(context.Background(), nil, privateVideo(750, "", models.Video{Duration: 5}))
	waitAllIdle(t, bB)
	row := rowOf(t, bB, chatKey(ownerChat), 750)
	assert.Equal(t, 1, stubB.uploadCount(), "bot B's sheet is uploaded")
	assert.Len(t, row.ImageLabels, 1, "and its video watched")
	assert.Empty(t, row.MediaNotes, "with no note")
	assert.Zero(t, uploadWaits(logged.String(), 750), "and no wait")
	assert.Equal(t, maxSheetUploads, len(bA.sheetUploadPool()), "bot A's 4 tokens are still its uploads'")

	release()
	awaitGroup(t, &wg, "bot A's updates")
	waitAllIdle(t, bA)
	assert.Equal(t, maxSheetUploads, stubA.uploadCount(), "bot A's 4 uploads went once let go")
	requireJobsFree(t, bA)
	requireJobsFree(t, bB)
}

// Each bot's pool is its own (batch D2, ruling 2): with bot A's 4 tokens
// held, its fifth take waits, here until the shortened wait runs out
// (errSheetUploadWait), while bot B's first upload goes at once, and its
// token goes back to bot B's pool, none to bot A's.
func TestSheetUploads_ABotsFifthWaitsWhileAnotherBotsFirstDoesNot(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	bA, _, _, _ := videoTurnBot(t)
	bB, stubB, _, _ := videoTurnBot(t)
	logged := captureInfoLocked(t)
	shortenUploadWait(t, 300*time.Millisecond)
	release := holdSlots(t, bA.sheetUploadPool())

	waited, err := bA.takeSheetUpload(context.Background(), Message{ID: 1, ChatID: ownerChat}, 911, false)
	assert.True(t, waited, "bot A's fifth waits")
	require.ErrorIs(t, err, errSheetUploadWait, "until its wait runs out")
	assert.Equal(t, 1, uploadWaits(logged.String(), 911), "its wait is logged")

	fileID, err := bB.uploadLimited(context.Background(), Message{ID: 2, ChatID: ownerChat}, 912, []byte{0xFF, 0xD8, 0xFF, 0xD9},
		false, func() error { return nil })
	require.NoError(t, err, "bot B's first uploads")
	assert.NotEmpty(t, fileID)
	assert.Equal(t, 1, stubB.uploadCount())
	assert.Zero(t, uploadWaits(logged.String(), 912), "with no wait")
	assert.Equal(t, maxSheetUploads, len(bA.sheetUploadPool()), "bot A's 4 are still held: no token went back to its pool")
	assert.Zero(t, len(bB.sheetUploadPool()), "bot B's token went back to its own pool")
	release()
	requireJobsFree(t, bA)
	requireJobsFree(t, bB)
}

// Every Bot has a sheet upload pool of its own however it was made (batch
// D2, ruling 2: made on its first use under a sync.Once, sheetUploadPool):
// a bot from NewBot (videoTurnBot's), the stand-in a sweep makes for a bot
// the process does not run (orphan), and one made bare, as tests make
// theirs. Each holds maxSheetUploads, is the same pool each time it is asked
// for, and is no other bot's; a bare bot's first take goes at once (a nil
// pool would block it for ever); and many first asks at once make one pool.
func TestSheetUploads_EveryBotHasAPoolOfItsOwnHoweverItWasMade(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	made, _, _, _ := videoTurnBot(t)
	bots := []struct {
		name string
		b    *Bot
	}{
		{"NewBot's", made},
		{"an orphan's stand-in", made.orphan(orphanBot{id: 77, identifier: "gone"}, 30)},
		{"a bare one", &Bot{config: BotConfig{ID: "bare"}}},
	}
	seen := map[chan struct{}]string{}
	for _, c := range bots {
		pool := c.b.sheetUploadPool()
		require.NotNil(t, pool, c.name)
		assert.Equal(t, maxSheetUploads, cap(pool), "%s pool holds maxSheetUploads", c.name)
		assert.True(t, pool == c.b.sheetUploadPool(), "%s pool is the same each time", c.name)
		other, dup := seen[pool]
		assert.False(t, dup, "%s pool is %s too", c.name, other)
		seen[pool] = c.name
	}

	fresh := &Bot{config: BotConfig{ID: "fresh"}}
	taken := make(chan error, 1)
	go func() {
		waited, err := fresh.takeSheetUpload(context.Background(), Message{ID: 3}, 913, false)
		if err == nil && waited {
			err = errors.New("it waited")
		}
		taken <- err
	}()
	require.NoError(t, await(t, (<-chan error)(taken), "a bare bot's first take"), "a bare bot's first take goes at once")
	assert.Equal(t, 1, len(fresh.sheetUploadPool()), "and holds one of its own tokens")

	again := &Bot{}
	got := make([]chan struct{}, 8)
	var wg sync.WaitGroup
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i] = again.sheetUploadPool()
		}()
	}
	awaitGroup(t, &wg, "the first asks")
	for i := range got {
		assert.True(t, got[i] == got[0], "ask %d got the one pool", i)
	}
}

// videoAlbum sends ids, an album of the owner's of stand-in videos of 5 s,
// one item each, without waiting for its answer.
func videoAlbum(b *Bot, files *videoFiles, ids ...int) {
	for _, id := range ids {
		files.put(fmt.Sprintf("v%d", id), standInClip)
	}
	for _, id := range ids {
		b.handleUpdate(context.Background(), nil, albumOf(false, id, videoMedia(id, "", models.Video{Duration: 5})))
	}
}

// failedNote is the label, or note, of a stand-in video whose sheet was not
// sent: "could not be processed".
func failedNote() string {
	return "[Video 0:05, " + videoSizeMB(int64(len(standInClip))) + " MB: not watched — " + videoFailed + "]"
}

// One upload deadline per album (batch D2's ruling 4, the shape of
// av.busy's): with every one of the bot's tokens held, an album's first
// video item's sheet waits for one until sheetUploadWait runs out, and is
// "could not be processed"; its second item still takes its slot and is
// rendered, but its sheet only tries for a token, finds none, and is
// "could not be processed" at once, with no wait, logged or not: from the
// end of its render to its picture's upload takes a small part of a wait
// (scoped D2's F4: a try that waited unlogged for most of a wait passed
// the bound on the whole album alone). The wait is several seconds long,
// so that part leaves a wide margin under -race and load. So the album's
// waits for the pool come to one sheetUploadWait in all, not one for each
// item. Each item gets its not-watched picture, and the album is answered.
func TestSheetUploads_AnAlbumWaitsOutOneUploadDeadlineNotOneForEachItem(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files, tools := albumBot(t)
	logged := captureInfoLocked(t)
	release := holdSlots(t, b.sheetUploadPool())
	const wait = 4 * time.Second
	shortenUploadWait(t, wait)
	rendered := make(chan time.Time, 1)
	tools.mu.Lock()
	tools.inRender = func() {
		if tools.renders.Load() == 2 {
			rendered <- time.Now() // the second item's render ends: its sheet's try for a token follows
		}
	}
	tools.mu.Unlock()
	videoAlbum(b, files, 921, 922)
	awaitUploadWait(t, logged, 921)
	waited := time.Now()
	renderEnd := await(t, rendered, "the second item's render")
	require.Eventually(t, func() bool { return stub.uploadCount() == 2 }, 10*time.Second, time.Millisecond, "the second item's picture is uploaded")
	tried := time.Since(renderEnd)
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond, "the album is answered")
	took := time.Since(waited)
	waitAlbumsDone(t, b)

	assert.Equal(t, 1, uploadWaits(logged.String(), 921), "the first item's sheet waits")
	assert.Zero(t, uploadWaits(logged.String(), 922), "the second's never does")
	assert.Less(t, tried, wait/4, "from the second item's render to its picture's upload: its sheet's try for a token waits for none")
	assert.Less(t, took, 2*wait, "from the first item's wait to the album's answer: one sheetUploadWait, not one for each item")
	assert.Equal(t, int32(2), tools.renders.Load(), "both items are rendered")
	row := albumRowOf(t, b, chatKey(ownerChat), 921)
	assert.Equal(t, []int{921, 922}, row.TelegramMessageIDs, "the album is answered whole")
	assert.Equal(t, []string{failedNote(), failedNote()}, row.ImageLabels, "each \"could not be processed\"")
	assert.Equal(t, 2, stub.uploadCount(), "their not-watched pictures alone")
	assert.Empty(t, liveVideos(t, b, chatKey(ownerChat)), "no video is kept")
	assert.Equal(t, maxSheetUploads, len(b.sheetUploadPool()), "no token taken or given back")
	release()
	requireJobsFree(t, b)
}

// Once an album item's sheet's wait ran out, a later item's sheet that finds
// a token free takes it and is sent, with no wait; and the album's next
// item still only tries for one: a token found free does not give the
// album its deadline back (batch D2's ruling 4). Here a token is freed as
// the second item is rendered, and held again as the third is.
func TestSheetUploads_ALaterItemsSheetIsSentWhenATokenIsFreeAndTheNextStillDoesNotWait(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files, tools := albumBot(t)
	logged := captureInfoLocked(t)
	pool := b.sheetUploadPool()
	release := holdSlots(t, pool)
	shortenUploadWait(t, 400*time.Millisecond)
	tools.mu.Lock()
	tools.inRender = func() {
		switch tools.renders.Load() {
		case 2:
			<-pool // an upload in flight ends: one token is free
		case 3:
			pool <- struct{}{} // and another upload takes it again
		}
	}
	tools.mu.Unlock()
	videoAlbum(b, files, 921, 922, 923)
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond, "the album is answered")
	waitAlbumsDone(t, b)

	assert.Equal(t, 1, uploadWaits(logged.String(), 921), "the first item's sheet waits, and its wait runs out")
	assert.Zero(t, uploadWaits(logged.String(), 922), "the second's takes the free token, with no wait")
	assert.Zero(t, uploadWaits(logged.String(), 923), "the third's finds none and does not wait")
	row := albumRowOf(t, b, chatKey(ownerChat), 921)
	assert.Equal(t, []int{921, 922, 923}, row.TelegramMessageIDs)
	require.Len(t, row.ImageLabels, 3)
	assert.Equal(t, failedNote(), row.ImageLabels[0])
	assert.NotContains(t, row.ImageLabels[1], "not watched", "the second item's sheet is sent, with its label")
	assert.Equal(t, failedNote(), row.ImageLabels[2])
	assert.Len(t, liveVideos(t, b, chatKey(ownerChat)), 1, "the second item's video is kept")
	assert.Equal(t, 3, stub.uploadCount(), "the first's and the third's pictures, and the second's sheet")
	assert.Equal(t, maxSheetUploads, len(pool), "the second's token went back")
	release()
	requireJobsFree(t, b)
}

// Only a wait that runs out spends the album's deadline (batch D2's ruling
// 4): an item's sheet whose upload fails, having taken a token with no
// wait, is "could not be processed" as before, and the album's next item's
// sheet still waits for a token, the whole sheetUploadWait. Here three of
// the bot's tokens are held, the first item's sheet takes the fourth and
// its upload fails, and the fourth is held again as the second is
// rendered.
func TestSheetUploads_AnAlbumItemsFailedUploadLeavesTheNextItemToWait(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files, tools := albumBot(t)
	logged := captureInfoLocked(t)
	pool := b.sheetUploadPool()
	release := holdSlots(t, pool)
	<-pool // three held: the first item's sheet takes the fourth
	shortenUploadWait(t, 400*time.Millisecond)
	stub.mu.Lock()
	stub.failNextUploads = 1 // the first item's sheet's
	stub.mu.Unlock()
	tools.mu.Lock()
	tools.inRender = func() {
		if tools.renders.Load() == 2 {
			pool <- struct{}{} // the fourth held again
		}
	}
	tools.mu.Unlock()
	videoAlbum(b, files, 921, 922)
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond, "the album is answered")
	waitAlbumsDone(t, b)

	assert.Zero(t, uploadWaits(logged.String(), 921), "the first item's sheet took a token with no wait")
	assert.Equal(t, 1, uploadWaits(logged.String(), 922), "the second's still waits")
	row := albumRowOf(t, b, chatKey(ownerChat), 921)
	assert.Equal(t, []int{921, 922}, row.TelegramMessageIDs, "the album is answered whole")
	assert.Equal(t, []string{failedNote(), failedNote()}, row.ImageLabels, "both \"could not be processed\"")
	assert.Equal(t, 2, stub.uploadCount(), "their pictures alone: the failed upload is not counted")
	assert.Equal(t, maxSheetUploads, len(pool), "the first's token went back")
	release()
	requireJobsFree(t, b)
}

// Nor does a deletion spend the album's deadline (batch D2's ruling 4;
// scoped D2's F6): an album item deleted while its sheet waits for a token
// leaves the album once its wait ends with one (errItemDeleted), and the
// album's next item's sheet still waits for a token. Here every token is
// held; the first item's sheet waits, its message is deleted, and one
// upload in flight ends, so its wait ends with that token, which goes back
// at once; the token is held again as the second item is rendered, its
// sheet waits too, and one more upload in flight ends for it: it is sent.
func TestSheetUploads_AnAlbumItemDeletedDuringItsSheetsWaitLeavesTheNextItemToWait(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files, tools := albumBot(t)
	logged := captureInfoLocked(t)
	pool := b.sheetUploadPool()
	release := holdSlots(t, pool)
	shortenUploadWait(t, 5*time.Second) // a bound alone: each wait here ends with a token
	tools.mu.Lock()
	tools.inRender = func() {
		if tools.renders.Load() == 2 {
			pool <- struct{}{} // the token the first item's sheet gave back is held again
		}
	}
	tools.mu.Unlock()
	for _, id := range []int{941, 942} {
		files.put(fmt.Sprintf("v%d", id), standInClip)
	}
	for _, id := range []int{941, 942} {
		b.handleUpdate(context.Background(), nil, albumOf(true, id, videoMedia(id, "", models.Video{Duration: 5})))
	}
	awaitUploadWait(t, logged, 941)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 941))
	<-pool // an upload in flight ends: the first item's sheet takes its token, finds its item deleted and gives it back
	awaitUploadWait(t, logged, 942)
	<-pool // another one ends: the second item's sheet takes its token
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond, "the album is answered")
	waitAlbumsDone(t, b)

	assert.Equal(t, 1, uploadWaits(logged.String(), 941), "the first item's sheet waits")
	assert.Equal(t, 1, uploadWaits(logged.String(), 942), "the second's still waits: the first's deletion did not spend the album's deadline")
	row := albumRowOf(t, b, shopChat, 942)
	assert.Equal(t, []int{942}, row.TelegramMessageIDs, "the first item left the album")
	require.Len(t, row.ImageLabels, 1)
	assert.NotContains(t, row.ImageLabels[0], "not watched", "the second item's sheet is sent, with its label")
	assert.Equal(t, 1, stub.uploadCount(), "the second item's sheet alone")
	assert.Len(t, liveVideos(t, b, shopChat), 1, "the second item's video is kept")
	assert.Equal(t, maxSheetUploads-1, len(pool), "each sheet's token went back: two were freed, one held again")
	release()
	requireJobsFree(t, b)
}

// A single video's sheet, and a video sticker's, still waits the whole
// sheetUploadWait for a token (batch D2's ruling 4 is an album's alone):
// with every one of the bot's tokens held, each is "could not be
// processed" no sooner than that.
func TestSheetUploads_ASingleVideoAndAVideoStickerStillWaitTheWholeWait(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const wait = 500 * time.Millisecond
	for _, c := range []struct {
		name   string
		id     int
		file   string
		k      convKey
		update *models.Update
	}{
		{"a video", 930, "v930", chatKey(ownerChat), privateVideo(930, "", models.Video{Duration: 5})},
		{"a video sticker", 931, "s931", shopChat, stickerUpdate(931, len(standInClip))},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, stub, _, files := videoTurnBot(t)
			logged := captureInfoLocked(t)
			_ = captureErrors(t)
			standInVideoTools(t)
			release := holdSlots(t, b.sheetUploadPool())
			shortenUploadWait(t, wait)
			files.put(c.file, standInClip)
			sent := time.Now()
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(context.Background(), nil, c.update)
			}()
			awaitUploadWait(t, logged, c.id)
			await(t, done, "its update")
			took := time.Since(sent)
			waitAllIdle(t, b)

			assert.Equal(t, 1, files.gotten(c.file), "its file is fetched")
			assert.GreaterOrEqual(t, took, wait, "it waited the whole sheetUploadWait")
			assert.Equal(t, 1, uploadWaits(logged.String(), c.id))
			notes := rowOf(t, b, c.k, c.id).MediaNotes
			require.Len(t, notes, 1)
			assert.Contains(t, notes[0].Note, videoFailed, "\"could not be processed\"")
			assert.Zero(t, stub.uploadCount())
			release()
			requireJobsFree(t, b)
		})
	}
}
