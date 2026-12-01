package main

// Video Task 5, V4: a single media message's record write (recordMedia) is
// one compare-and-set onto its row as stored at its arrival, in place of
// recordPhotoUploads' blind write: a caption edited during the upload
// survives it (SPA9, scoped Task 3 r4 #5), a note that would not count is
// refused (the write-time tripwire, scoped Task 4 r2), and a read again
// that fails owes the deletions handled meanwhile (Task 3 r5's lesson).
// Video Task 6, A5: an album's record write (recordAlbum) is one too, in
// place of recordPhotoUploads, which is gone (album_record_test.go).

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// editDuringPreparation sends u, a Business media message of the
// customer's with the caption "OLD caption", waits until its preparation
// reached a held step (entered), edits its caption to "NEW caption", lets
// it go on (release), and checks that the edit survived the record write:
// the row keeps the new caption with the media recorded, and the model is
// asked about the new caption alone.
func editDuringPreparation(t *testing.T, b *Bot, stub *anthropicStub, u *models.Update, entered <-chan struct{}, release func(), id int) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, u)
	}()
	await(t, entered, "the held step of its preparation")
	b.handleUpdate(context.Background(), nil, &models.Update{EditedBusinessMessage: &models.Message{ID: id,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1", Caption: "NEW caption"}})
	release()
	await(t, done, "its update's end")
	waitAllIdle(t, b)
	var rows []Message
	require.NoError(t, b.db.Where("chat_id = ? AND telegram_message_id = ?", customer.ID, id).Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, "NEW caption", rows[0].Text, "the edit survives the record write")
	assert.Len(t, rows[0].ImageFileIDs, 1, "and the record is written")
	require.Len(t, stub.requestBetas(), 1)
	assert.True(t, requestHas(t, stub, 0, "NEW caption"))
	assert.False(t, requestHas(t, stub, 0, "OLD caption"), "the caption edited away is never sent")
}

// V4, SPA9 (scoped Task 3 r4 #5, its probe TestScopedT3R4_SPA9_ACaption
// EditedDuringItsUpload): a single photo's caption edited while its upload
// runs survives the record write. (At a40a5e6 recordPhotoUploads wrote the
// arrival's caption back over the edit, and the model read it.)
func TestRecordWrite_APhotosCaptionEditedDuringItsUploadSurvives(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	started, release := stub.holdUploads(t)
	entered := make(chan struct{})
	go func() { <-started; close(entered) }()
	editDuringPreparation(t, b, stub, &models.Update{BusinessMessage: shopPhoto(61, "", "OLD caption")}, entered, release, 61)
}

// storeArrival stores message 70's row in the owner's private chat as a
// single media message's is, at its arrival (storePhotoArrival).
func storeArrival(t *testing.T, b *Bot, id int) Message {
	t.Helper()
	row, err := b.storePhotoArrival(&models.Message{ID: id, Chat: models.Chat{ID: ownerChat, Type: models.ChatTypePrivate}, From: owner,
		Caption: "cap"}, replyTarget{chatID: ownerChat})
	require.NoError(t, err)
	return row
}

// V4: the record write puts a sheet's upload, its message as the row's item
// list, its label and its expiry onto the arrival row, through gorm's
// serializer, the caption as it is; one compare-and-set, holding on its
// first try.
func TestRecordMedia_WritesTheRecordOnItsFirstTry(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	row := storeArrival(t, b, 70)
	writes := countStatements(t, b, "update", "messages")

	written, recorded, err := b.recordMedia(row, mediaRecord{images: []string{"f70"}, items: []int{70}, labels: []string{"Video v1 (…)"}})

	require.NoError(t, err)
	require.True(t, recorded)
	assert.EqualValues(t, 1, writes.Load())
	got := albumRow(t, b, row.ID)
	for _, m := range []Message{written, got} {
		assert.Equal(t, []string{"f70"}, m.ImageFileIDs)
		assert.Equal(t, []int{70}, m.TelegramMessageIDs)
		assert.Equal(t, []string{"Video v1 (…)"}, m.ImageLabels)
		assert.Equal(t, "cap", m.Text)
		assert.Equal(t, 70, m.TelegramMessageID)
	}
	assert.True(t, isNull(t, b, row.ID, "media_notes"))
}

// V4, the write-time tripwire (scoped Task 4 r2): the record write refuses
// a note that would not count on the row as written, a writer's bug, and
// logs it by the row's id alone; nothing is written. It refuses a row that
// holds media already too. A note on the row's own message, which its row
// with no list stands for, is written, through gorm's serializer.
func TestRecordMedia_RefusesANoteThatWouldNotCount(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	logged := captureErrors(t)
	row := storeArrival(t, b, 70)
	for name, note := range map[string]MediaNote{"another message": {TelegramMessageID: 71, Note: "SECRET-NOTE"}, "item 0": {Note: "SECRET-NOTE"}} {
		t.Run(name, func(t *testing.T) {
			logged.Reset()
			_, recorded, err := b.recordMedia(row, mediaRecord{notes: []MediaNote{note}})
			assert.ErrorIs(t, err, errNoteWouldNotCount)
			assert.False(t, recorded)
			assert.True(t, isNull(t, b, row.ID, "media_notes"), "nothing is written")
			assert.Contains(t, logged.String(), fmt.Sprintf("message row %d: a media note would not count", row.ID))
			assert.NotContains(t, logged.String(), "SECRET")
		})
	}
	t.Run("a row holding media already", func(t *testing.T) {
		require.NoError(t, b.db.Model(&Message{}).Where("id = ?", row.ID).Update("image_labels", `["L"]`).Error)
		_, recorded, err := b.recordMedia(row, mediaRecord{notes: []MediaNote{{TelegramMessageID: 70, Note: "N"}}})
		assert.ErrorIs(t, err, errRowHoldsMedia, "its compare misses, and the row read again holds labels")
		assert.False(t, recorded)
	})
	t.Run("a note that counts", func(t *testing.T) {
		row := storeArrival(t, b, 72)
		written, recorded, err := b.recordMedia(row, mediaRecord{notes: []MediaNote{{TelegramMessageID: 72, Note: "N-72"}}})
		require.NoError(t, err)
		require.True(t, recorded)
		assert.Equal(t, []MediaNote{{TelegramMessageID: 72, Note: "N-72"}}, written.MediaNotes)
		assert.True(t, noteCounts(written, 72))
		var stored string
		require.NoError(t, b.db.Raw("SELECT media_notes FROM messages WHERE id = ?", row.ID).Scan(&stored).Error)
		assert.Equal(t, `[{"id":72,"note":"N-72"}]`, stored, "as gorm's serializer writes it")
	})
}

// V4: on a miss the record write reads the row again and writes onto that,
// never a copy read before the miss: what was written meanwhile (the text,
// as an edit writes it) stays.
func TestRecordMedia_AMissWritesOntoTheRowReadAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	row := storeArrival(t, b, 70)
	var fired atomic.Bool
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:edit_before_record", func(db *gorm.DB) {
		if _, ok := db.Statement.Dest.(*Message); ok && fired.CompareAndSwap(false, true) {
			require.NoError(t, b.db.Session(&gorm.Session{NewDB: true}).Exec("UPDATE messages SET text = 'edited' WHERE id = ?", row.ID).Error)
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:edit_before_record") })
	writes := countStatements(t, b, "update", "messages")

	written, recorded, err := b.recordMedia(row, mediaRecord{images: []string{"f70"}, items: []int{70}})

	require.NoError(t, err)
	require.True(t, recorded)
	require.True(t, fired.Load())
	assert.EqualValues(t, 2, writes.Load(), "the write that missed, and the write onto the row read again")
	assert.Equal(t, "edited", written.Text)
	got := albumRow(t, b, row.ID)
	assert.Equal(t, "edited", got.Text, "the edit stays")
	assert.Equal(t, []string{"f70"}, got.ImageFileIDs)
}

// V4 (Task 3 r5's lesson): a record write whose read again (after a miss)
// fails gives up, writing nothing, and owes the deletion of the row's
// message a deletion handled meanwhile left its tombstone for, so the debt
// takes the row later; a miss whose read again finds the row gone writes
// nothing and reports it not recorded.
func TestRecordMedia_AReadAgainThatFailsOwesTheDeletion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	row, err := b.storePhotoArrival(shopPhoto(72, "", "cap"), shopTarget)
	require.NoError(t, err)
	require.NoError(t, b.db.Exec("UPDATE messages SET text = 'edited' WHERE id = ?", row.ID).Error) // the first compare misses
	b.buryMessages(shopChat, []int{72})                                                             // a deletion handled meanwhile
	var failed atomic.Bool
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:fail_read_again", func(db *gorm.DB) {
		if db.Statement.Table == "messages" && failed.CompareAndSwap(false, true) {
			_ = db.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:fail_read_again") })

	_, recorded, err := b.recordMedia(row, mediaRecord{images: []string{"f72"}, items: []int{72}})

	require.Error(t, err)
	assert.False(t, recorded)
	assert.True(t, owes(b, shopChat), "the deletion is owed")
	b.payDebts()
	var left int64
	require.NoError(t, b.db.Unscoped().Model(&Message{}).Where("id = ?", row.ID).Count(&left).Error)
	assert.Zero(t, left, "and paid: the row goes")

	gone, err := b.storePhotoArrival(shopPhoto(73, "", "cap"), shopTarget)
	require.NoError(t, err)
	require.NoError(t, b.db.Unscoped().Delete(&Message{}, gone.ID).Error)
	_, recorded, err = b.recordMedia(gone, mediaRecord{images: []string{"f73"}, items: []int{73}})
	assert.NoError(t, err)
	assert.False(t, recorded, "a row gone is not recorded")
}

// V4: the record write compares the row's item list as read too, so a list
// written meanwhile (no writer of a single message's row does: a writer's
// bug) is never written over: the miss reads the row again, finds it
// holding media, and writes nothing.
func TestRecordMedia_NeverWritesOverAListWrittenMeanwhile(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureErrors(t)
	row := storeArrival(t, b, 70)
	var fired atomic.Bool
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:list_before_record", func(db *gorm.DB) {
		if _, ok := db.Statement.Dest.(*Message); ok && fired.CompareAndSwap(false, true) {
			require.NoError(t, b.db.Session(&gorm.Session{NewDB: true}).Exec("UPDATE messages SET telegram_message_ids = '[70,71]' WHERE id = ?", row.ID).Error)
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:list_before_record") })

	_, recorded, err := b.recordMedia(row, mediaRecord{images: []string{"f70"}, items: []int{70}})

	require.True(t, fired.Load())
	assert.ErrorIs(t, err, errRowHoldsMedia)
	assert.False(t, recorded)
	got := albumRow(t, b, row.ID)
	assert.Equal(t, []int{70, 71}, got.TelegramMessageIDs, "the list written meanwhile stays")
	assert.Nil(t, got.ImageFileIDs, "and nothing is written over it")
}

// V4, R1's reapply after the record write: a deletion of a single media
// message whose lookup missed its row left only its tombstone (a stand-in:
// buryMessages, during the upload, past the job's last check). The record
// write still finds the row; the reapply then applies the deletion, so the
// row goes for good, its caption and its upload with it, and nothing is
// answered. For a photo and for a video.
func TestRecordWrite_ADeletionThatMissedTheRowIsAppliedOnceItIsWritten(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, u := range map[string]*models.Update{
		"a photo": {BusinessMessage: shopPhoto(63, "", "SECRET caption")},
		"a video": {BusinessMessage: &models.Message{ID: 63, From: customer, Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate},
			BusinessConnectionID: "bc1", Caption: "SECRET caption", Video: &models.Video{FileID: "v63", Duration: 5}}},
	} {
		t.Run(name, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			stub.numberFiles = true
			b, _ := historyTestBot(t, stub)
			_ = captureInfo(t)
			_ = captureErrors(t)
			liftFilesPace(b)
			if u.BusinessMessage.Video != nil {
				cfg := VideoConfig{}.withDefaults()
				b.video = &cfg
				useVideoTempRoot(t)
				standInVideoTools(t)
				serveVideoFiles(t, b.tgBot.(*MockTelegramClient)).put("v63", standInClip)
			} else {
				serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
			}
			started, release := stub.holdUploads(t)
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(context.Background(), nil, u)
			}()
			await(t, started, "its upload")
			b.buryMessages(shopChat, []int{63})
			release()
			await(t, done, "its update's end")
			waitAllIdle(t, b)

			assert.Empty(t, stub.requestBetas(), "nothing is answered")
			assert.False(t, storedAnywhere(t, b, "SECRET caption"), "the row went for good, its caption with it")
			assert.Len(t, stub.deletedFiles(), 1, "and its upload")
		})
	}
}

// E5 (the scoped review's SM38, and its SP6 probe's notes case as an
// assertion): the record write compares the row's notes, images and labels
// as read too, so any written meanwhile (no writer of a single message's
// arrival row does: a writer's bug) is never written over: the miss reads
// the row again, finds it holding media, and writes nothing of the record.
func TestRecordMedia_NeverWritesOverMediaWrittenMeanwhile(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		column, value string
		stays         func(t *testing.T, got Message)
	}{
		{"media_notes", `'[{"id":70,"note":"N"}]'`, func(t *testing.T, got Message) {
			assert.Equal(t, []MediaNote{{TelegramMessageID: 70, Note: "N"}}, got.MediaNotes)
		}},
		{"image_labels", `'["L"]'`, func(t *testing.T, got Message) { assert.Equal(t, []string{"L"}, got.ImageLabels) }},
		{"image_file_ids", `'["other"]'`, func(t *testing.T, got Message) { assert.Equal(t, []string{"other"}, got.ImageFileIDs) }},
	} {
		t.Run(c.column, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureErrors(t)
			row := storeArrival(t, b, 70)
			var fired atomic.Bool
			require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:media_before_record", func(db *gorm.DB) {
				if _, ok := db.Statement.Dest.(*Message); ok && fired.CompareAndSwap(false, true) {
					require.NoError(t, b.db.Session(&gorm.Session{NewDB: true}).
						Exec("UPDATE messages SET "+c.column+" = "+c.value+" WHERE id = ?", row.ID).Error)
				}
			}))
			t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:media_before_record") })
			expire := time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC)

			_, recorded, err := b.recordMedia(row, mediaRecord{images: []string{"sheet"}, items: []int{70}, labels: []string{"label"}, expire: &expire})

			require.True(t, fired.Load())
			assert.ErrorIs(t, err, errRowHoldsMedia)
			assert.False(t, recorded)
			got := albumRow(t, b, row.ID)
			c.stays(t, got)
			assert.Nil(t, got.UploadsExpireAt, "nothing of the record is written")
			assert.Nil(t, got.TelegramMessageIDs)
		})
	}
}
