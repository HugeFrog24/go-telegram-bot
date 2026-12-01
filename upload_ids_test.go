package main

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// B1-3 (H-A carry): an upload deleted from the Files API, or found already
// gone there, leaves the row that held it, an aside row or a row kept for
// its uploads alike: no row keeps the id of an upload that is gone. One
// whose delete failed stays on its row until the cleanup job deletes it.

// An aside photo row whose uploads are compensated keeps only the one whose
// delete failed, with its message; once the cleanup job deletes that one,
// the row holds none, and stays, aside.
func TestUploads_ACompensatedRowKeepsOnlyWhatIsStillToDelete(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	liftFilesPace(b)
	_ = captureErrors(t)
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "an album aside", true)
	row.Aside, row.ImageFileIDs, row.TelegramMessageIDs, row.TelegramMessageID = true, []string{"f10", "f11"}, []int{10, 11}, 10
	require.NoError(t, b.storeMessage(&row))
	stub.failDeletesOf("f11")

	b.compensatingDelete(context.Background(), row.ID, []string{"f10", "f11"})

	got := albumRow(t, b, row.ID)
	assert.Equal(t, []string{"f11"}, got.ImageFileIDs, "the deleted upload left the row")
	assert.Equal(t, []int{11}, got.TelegramMessageIDs, "with its message")
	due := pendingDeletes(t, b)
	require.Len(t, due, 1)
	assert.Equal(t, row.ID, due[0].MessageID)
	assert.False(t, due[0].KeptRow, "an aside row is not kept for its uploads")

	stub.failDeletesOf()
	advance(b, cleanupBackoffMin)
	b.runFileCleanup(context.Background())
	got = albumRow(t, b, row.ID)
	assert.Empty(t, got.ImageFileIDs, "and the other once the job deleted it")
	assert.NotNil(t, got.FilesCleanedAt)
	stored, live := rowExists(t, b, row.ID)
	assert.True(t, stored && live, "the row itself stays, aside")
	assert.Equal(t, "an album aside", got.Text)
}

// An upload found already gone (404) leaves its row as one deleted does.
func TestUploads_AnUploadFoundGoneLeavesItsRow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	stub.goneFiles = true
	b, _ := historyTestBot(t, stub)
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "a photo aside", true)
	row.Aside, row.ImageFileIDs, row.TelegramMessageIDs = true, []string{"f20"}, []int{20}
	require.NoError(t, b.storeMessage(&row))

	b.compensatingDelete(context.Background(), row.ID, []string{"f20"})

	assert.Empty(t, albumRow(t, b, row.ID).ImageFileIDs)
	assert.Empty(t, pendingDeletes(t, b))
}

// A deleted album whose uploads could not all be deleted is kept, its row
// holding only the upload still to delete, and none of its messages.
func TestUploads_AKeptRowHoldsOnlyTheUploadsStillToDelete(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	_ = captureErrors(t)
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ALBUM-SECRET", true)
	row.ImageFileIDs, row.TelegramMessageIDs, row.TelegramMessageID = []string{"f30", "f31"}, []int{30, 31}, 30
	require.NoError(t, b.storeMessage(&row))
	stub.failDeletesOf("f31")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 30, 31))

	kept := albumRow(t, b, row.ID)
	require.Equal(t, row.ID, kept.ID, "kept for its upload")
	assert.True(t, kept.DeletedAt.Valid)
	assert.Empty(t, kept.Text)
	assert.Equal(t, []string{"f31"}, kept.ImageFileIDs, "only the upload still to delete")
	assert.Nil(t, kept.TelegramMessageIDs, "and none of the messages it stood for (blind H-B1 #3)")
}

// A photo a /clear deletes after its uploads were recorded, before it
// joins: its uploads are deleted and leave its row, soft-deleted with the
// clear.
func TestUploads_APhotoClearedBeforeItsJoinLosesItsUploadIDs(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := setupBotForTest(t, ownerChat)
	oneConnection(t, b)
	recordSends(tg)
	files := &recordingFiles{}
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL(files.serve(t)), option.WithAPIKey("test"), option.WithMaxRetries(0))
	serveTelegramFiles(t, tg, nil)
	var fired atomic.Bool
	require.NoError(t, b.db.Callback().Update().After("gorm:commit_or_rollback_transaction").Register("test:clear_before_join", func(db *gorm.DB) {
		if m, ok := db.Statement.Dest.(*Message); ok && len(m.ImageFileIDs) > 0 && fired.CompareAndSwap(false, true) {
			clearOwnChat(b, ownerChat, false)
		}
	}))

	b.handleUpdate(context.Background(), nil, photoUpdate(9420))
	waitIdle(t, b, ownerChat)

	require.True(t, fired.Load())
	require.Equal(t, []string{"file_rec_1"}, files.deletes())
	var photo Message
	require.NoError(t, b.db.Unscoped().Where("telegram_message_id = ?", 9420).First(&photo).Error)
	assert.True(t, photo.DeletedAt.Valid, "the clear deleted it, softly")
	assert.Empty(t, photo.ImageFileIDs, "and it names no upload that is gone")
}

// namesUpload reports whether a row of b's, deleted or not, names upload
// fileID.
func namesUpload(t *testing.T, b *Bot, fileID string) bool {
	t.Helper()
	var n int64
	require.NoError(t, b.db.Raw(`SELECT COUNT(*) FROM messages, json_each(messages.image_file_ids)
		WHERE messages.image_file_ids IS NOT NULL AND json_each.value = ?`, fileID).Scan(&n).Error)
	return n > 0
}
