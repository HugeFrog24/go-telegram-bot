package main

// HC2-19: a caption edited before its album's record is written is not
// lost. Telegram sends an album's items as updates of their own, which the
// bot handles at once, so an edit of an item's caption can come before the
// album's row names the item its caption is on: that is its record write's
// to say (recordAlbum), and the row names it sooner only when the first
// update handled came with that caption (storeAlbumArrival). The album keeps
// such edits until its record write (keepAlbumEdit), which applies the edit
// of the item it makes the row's own message (the item whose caption it
// keeps, unless a deletion took that item meanwhile:
// album_edit_fallback_test.go) and logs any other of an item the row lists
// as not applied: the row then holds what it would hold had each edit come
// just after the record write, on a bot with video on or off, whichever
// item was handled first.

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// earlyEditBot is a bot that answers the customer's Business albums of the
// photos p20 and p21, with video on (albumBot) or off (historyTestBot,
// every file served), and its info log.
func earlyEditBot(t *testing.T, video bool) (*Bot, *anthropicStub, *lockedBuffer) {
	t.Helper()
	var b *Bot
	var stub *anthropicStub
	if video {
		b, stub, _, _, _ = albumBot(t, 20, 21)
	} else {
		stub = newAnthropicStub(t, candleFarmStream())
		b, _ = historyTestBot(t, stub)
		_ = captureErrors(t)
		b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
		serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	}
	return b, stub, captureInfoLocked(t)
}

// photosOfAlbum hands b the customer's photos ids of album "alb", in that
// order, each with its caption in captions.
func photosOfAlbum(b *Bot, captions map[int]string, ids ...int) {
	for _, id := range ids {
		b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: shopPhoto(id, "alb", captions[id])})
	}
}

// handledOrder is the order of items 20 and 21, item 21 handled first or
// last.
func handledOrder(first bool) []int {
	if first {
		return []int{21, 20}
	}
	return []int{20, 21}
}

// albumAnswered waits for the album's one request to the model, and until
// no album is in flight and no turn runs.
func albumAnswered(t *testing.T, b *Bot, stub *anthropicStub) {
	t.Helper()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 15*time.Second, 5*time.Millisecond, "the album is answered")
	waitAlbumsDone(t, b)
}

// captionEditedAt is captionEdited, the edit dated date (edit_date).
func captionEditedAt(from *models.User, id int, caption string, date int) *models.Update {
	u := captionEdited(from, id, caption)
	u.EditedBusinessMessage.EditDate = date
	return u
}

// atAlbumRecordWrite runs also once, just before the first try of an album's
// record write (recordAlbum's, gorm's Updates with a *Message and its
// columns), on the write's goroutine.
func atAlbumRecordWrite(t *testing.T, b *Bot, also func()) *atomic.Bool {
	t.Helper()
	var fired atomic.Bool
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:at_album_record_write", func(db *gorm.DB) {
		if _, ok := db.Statement.Dest.(*Message); ok && slices.Contains(db.Statement.Selects, "UploadsExpireAt") && fired.CompareAndSwap(false, true) {
			also()
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:at_album_record_write") })
	return &fired
}

// atJoinRead runs also once, just before a media row is read as it joins
// memory (asStored), after its record write, on its goroutine.
func atJoinRead(t *testing.T, b *Bot, also func()) *atomic.Bool {
	t.Helper()
	var fired atomic.Bool
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:at_join_read", func(db *gorm.DB) {
		if db.Statement.Table == "messages" && slices.Contains(db.Statement.Selects, "media_notes") &&
			slices.Contains(db.Statement.Selects, "telegram_message_ids") && fired.CompareAndSwap(false, true) {
			also()
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:at_join_read") })
	return &fired
}

// The twin of TestRecordWrite_AnAlbumsCaptionEditedDuringItsUploadSurvives,
// the caption on the album's later item, edited while the photos upload, on
// a bot with video on and off, the captioned item handled first or last:
// the row holds the new caption, on that item, with both photos recorded,
// and the model is asked about it alone. (At 9aabe21 the captioned item
// handled last lost the edit: the row named no item as its own, and the
// record write wrote the caption as it arrived.)
func TestAlbumEdit_ACaptionEditedDuringItsUploadIsApplied(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, video := range []bool{true, false} {
		for _, first := range []bool{true, false} {
			t.Run(fmt.Sprintf("video on %v, the captioned item handled first %v", video, first), func(t *testing.T) {
				b, stub, logged := earlyEditBot(t, video)
				started, release := stub.holdUploads(t)

				photosOfAlbum(b, map[int]string{21: "OLD caption"}, handledOrder(first)...)
				await(t, started, "the album's uploads")
				b.handleUpdate(context.Background(), nil, captionEdited(customer, 21, "NEW caption"))
				release()
				albumAnswered(t, b, stub)

				row := albumRow(t, b, rowOfAlbum(t, b))
				assert.Equal(t, "NEW caption", row.Text, "the edit is the album's caption")
				assert.Equal(t, 21, row.TelegramMessageID, "on the item it is on")
				assert.Equal(t, []int{20, 21}, row.TelegramMessageIDs)
				assert.Len(t, row.ImageFileIDs, 2, "and the record is written")
				assert.True(t, requestHas(t, stub, 0, "NEW caption"), "the model is asked about the edit")
				assert.False(t, requestHas(t, stub, 0, "OLD caption"), "never about the caption edited away")
				assert.NotContains(t, logged.String(), "not applied")
			})
		}
	}
}

// The same with a video item, its caption edited while it is watched (the
// stand-in render held): the row holds the new caption, on the video's
// item, and the video is linked to it.
func TestAlbumEdit_AVideoItemsCaptionEditedDuringItsRenderIsApplied(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, first := range []bool{true, false} {
		t.Run(fmt.Sprintf("the video handled first %v", first), func(t *testing.T) {
			b, stub, _, files, tools := albumBot(t, 30)
			files.put("v31", standInClip)
			hold, entered, release := blockOnce(t)
			tools.inRender = hold
			items := []*models.Update{albumOf(true, 30, photoMedia(30, "")), albumOf(true, 31, videoMedia(31, "OLD caption", models.Video{Duration: 5}))}
			if first {
				slices.Reverse(items)
			}

			for _, u := range items {
				b.handleUpdate(context.Background(), nil, u)
			}
			await(t, entered, "the video item's render")
			b.handleUpdate(context.Background(), nil, captionEdited(customer, 31, "NEW caption"))
			release()
			albumAnswered(t, b, stub)

			row := albumRowOf(t, b, shopChat, 31)
			assert.Equal(t, "NEW caption", row.Text, "the edit is the album's caption")
			assert.Equal(t, 31, row.TelegramMessageID, "on the video's item")
			assert.Equal(t, []int{30, 31}, row.TelegramMessageIDs)
			assert.Len(t, row.ImageFileIDs, 2)
			videos := liveVideos(t, b, shopChat)
			require.Len(t, videos, 1)
			assert.Equal(t, row.ID, videos[0].MessageID, "the video is linked to the album's row")
			assert.True(t, requestHas(t, stub, 0, "NEW caption"))
			assert.False(t, requestHas(t, stub, 0, "OLD caption"))
		})
	}
}

// Two items with captions: the album keeps the later one's
// (keptUploads). An edit of that caption is applied; an edit of the other is
// not, alone or beside it, and is logged so, as for a recorded album
// (TestEdit_AnotherAlbumItemsCaptionEditIsLogged), by the row's id and the
// message's alone.
func TestAlbumEdit_AnEarlyEditOfACaptionTheAlbumDoesNotKeepIsLogged(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name  string
		edits map[int]string
		text  string
	}{
		{"the other's edit alone", map[int]string{20: "SECRET first, edited"}, "SECOND caption"},
		{"both edited", map[int]string{20: "SECRET first, edited", 21: "SECOND, edited"}, "SECOND, edited"},
	} {
		for _, video := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, video on %v", c.name, video), func(t *testing.T) {
				b, stub, logged := earlyEditBot(t, video)
				started, release := stub.holdUploads(t)

				photosOfAlbum(b, map[int]string{20: "FIRST caption", 21: "SECOND caption"}, 20, 21)
				await(t, started, "the album's uploads")
				for _, id := range []int{20, 21} {
					if text, ok := c.edits[id]; ok {
						b.handleUpdate(context.Background(), nil, captionEdited(customer, id, text))
					}
				}
				release()
				albumAnswered(t, b, stub)

				row := albumRow(t, b, rowOfAlbum(t, b))
				assert.Equal(t, c.text, row.Text, "the caption the album keeps, the later item's, as last edited")
				assert.Equal(t, 21, row.TelegramMessageID)
				assert.False(t, storedAnywhere(t, b, "SECRET first, edited"), "the other item's edit is not applied")
				assert.False(t, requestHas(t, stub, 0, "SECRET first, edited"))
				assert.True(t, requestHas(t, stub, 0, c.text))
				assert.Contains(t, logged.String(), "edit to the caption of message 20 in chat")
				assert.Contains(t, logged.String(), fmt.Sprintf("not applied: it is an item of album row %d other than the row's own message", row.ID))
				assert.NotRegexp(t, `message 21 in chat .* not applied`, logged.String(), "the kept caption's edit is applied")
				assert.NotContains(t, logged.String(), "SECRET")
			})
		}
	}
}

// The captioned item deleted after its caption's edit, while the photos
// upload or as the record is written: the row is as for a recorded album
// whose captioned item is deleted, without the caption, as edited or not,
// with the photo left. An edit never restores a deleted caption.
func TestAlbumEdit_AnEarlyEditDoesNotRestoreADeletedCaption(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, atWrite := range []bool{false, true} {
		for _, first := range []bool{true, false} {
			t.Run(fmt.Sprintf("deleted as the record is written %v, the captioned item handled first %v", atWrite, first), func(t *testing.T) {
				b, stub, _ := earlyEditBot(t, true)
				started, release := stub.holdUploads(t)
				var fired *atomic.Bool
				if atWrite {
					fired = atAlbumRecordWrite(t, b, func() {
						b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
					})
				}

				photosOfAlbum(b, map[int]string{21: "OLD caption"}, handledOrder(first)...)
				await(t, started, "the album's uploads")
				b.handleUpdate(context.Background(), nil, captionEdited(customer, 21, "NEW caption"))
				if !atWrite {
					b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
				}
				release()
				albumAnswered(t, b, stub)

				if atWrite {
					require.True(t, fired.Load(), "the deletion landed as the record was written")
				}
				row := albumRow(t, b, rowOfAlbum(t, b))
				assert.Empty(t, row.Text, "the deleted caption is not restored")
				assert.Equal(t, []int{20}, row.TelegramMessageIDs, "the photo left")
				assert.Len(t, row.ImageFileIDs, 1)
				assert.False(t, storedAnywhere(t, b, "NEW caption"))
				assert.False(t, requestHas(t, stub, 0, "NEW caption"))
				assert.False(t, requestHas(t, stub, 0, "OLD caption"))
			})
		}
	}
}

// An edit handled twice before the record write, the older one (by
// Telegram's edit_date) after the newer: the newer stays, in the row and in
// the model's request, and the older is logged as not kept. (At 9aabe21 the
// captioned item handled first took the older one; handled last, neither.)
func TestAlbumEdit_AnOlderEditHandledAfterANewerOneIsNotKept(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, first := range []bool{true, false} {
		t.Run(fmt.Sprintf("the captioned item handled first %v", first), func(t *testing.T) {
			b, stub, logged := earlyEditBot(t, true)
			started, release := stub.holdUploads(t)

			photosOfAlbum(b, map[int]string{21: "OLD caption"}, handledOrder(first)...)
			await(t, started, "the album's uploads")
			b.handleUpdate(context.Background(), nil, captionEditedAt(customer, 21, "NEWER caption", 1_800_000_200))
			b.handleUpdate(context.Background(), nil, captionEditedAt(customer, 21, "OLDER caption", 1_800_000_100))
			release()
			albumAnswered(t, b, stub)

			row := albumRow(t, b, rowOfAlbum(t, b))
			assert.Equal(t, "NEWER caption", row.Text, "the newer edit stays")
			assert.Equal(t, 21, row.TelegramMessageID)
			assert.False(t, storedAnywhere(t, b, "OLDER caption"))
			assert.True(t, requestHas(t, stub, 0, "NEWER caption"))
			assert.False(t, requestHas(t, stub, 0, "OLDER caption"))
			assert.Contains(t, logged.String(), "edit to the caption of message 21 in chat")
			assert.Contains(t, logged.String(), "not kept: a later edit of it is kept for its album's record")
			assert.NotContains(t, logged.String(), "OLDER")
		})
	}
}

// An album that fails (a photo's download fails) is never recorded, and its
// row stays aside, as before: an edit of its caption kept meanwhile, the
// captioned item handled first, is on that row, as it was at 9aabe21.
func TestAlbumEdit_AnAlbumNeverRecordedKeepsAnEarlyEditOnItsRow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, tg, files, _ := albumBot(t, 20, 21)
	release := files.holdFile(t, "p20")
	files.fail["p20"] = fmt.Errorf("telegram: Bad Request: file is temporarily unavailable")

	photosOfAlbum(b, map[int]string{21: "OLD caption"}, 21, 20)
	await(t, files.entered, "photo 20's download")
	b.handleUpdate(context.Background(), nil, captionEdited(customer, 21, "NEW caption"))
	release()
	require.Eventually(t, func() bool {
		return slices.Contains(sentTexts(tg.sent), "Sorry, I couldn't process one of your images.")
	}, 15*time.Second, 5*time.Millisecond, "the album fails with today's notice")
	waitAlbumsDone(t, b)

	row := albumRowOf(t, b, shopChat, 21)
	assert.True(t, row.Aside, "its row stays aside")
	assert.Equal(t, "NEW caption", row.Text, "with the edit on it, as before")
	assert.Empty(t, row.ImageFileIDs)
	assert.False(t, storedAnywhere(t, b, "OLD caption"))
	assert.Empty(t, stub.requestBetas(), "nothing is asked of the model")
}

// An edit handled just after the album's record write, before the row joins
// memory, is as before: one of the caption the album keeps is applied to the
// row, and the model is asked about it; one of another item's is logged and
// not applied. The album keeps no edit once its record is written.
func TestAlbumEdit_AnEditJustAfterTheRecordWriteIsAsBefore(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name    string
		item    int
		text    string
		applied bool
	}{
		{"the caption the album keeps", 21, "NEW caption", true},
		{"another item's", 20, "SECRET item caption", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, stub, logged := earlyEditBot(t, true)
			fired := atJoinRead(t, b, func() {
				b.handleUpdate(context.Background(), nil, captionEdited(customer, c.item, c.text))
			})

			photosOfAlbum(b, map[int]string{21: "OLD caption"}, 20, 21)
			albumAnswered(t, b, stub)

			require.True(t, fired.Load(), "the edit came as the recorded row joined memory")
			row := albumRow(t, b, rowOfAlbum(t, b))
			assert.Equal(t, 21, row.TelegramMessageID)
			assert.Len(t, row.ImageFileIDs, 2)
			if c.applied {
				assert.Equal(t, "NEW caption", row.Text)
				assert.True(t, requestHas(t, stub, 0, "NEW caption"))
				assert.False(t, requestHas(t, stub, 0, "OLD caption"))
			} else {
				assert.Equal(t, "OLD caption", row.Text)
				assert.False(t, storedAnywhere(t, b, c.text))
				assert.Contains(t, logged.String(), "edit to the caption of message 20 in chat")
				assert.Contains(t, logged.String(), fmt.Sprintf("not applied: it is an item of album row %d other than the row's own message", row.ID))
			}
			assert.NotContains(t, logged.String(), "kept for its album's record", "a recorded album keeps no edit")
		})
	}
}
