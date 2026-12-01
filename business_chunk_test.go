package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// T10 (blind r3 F8, scoped r3 F9): lists of ids a deletion or a clear can
// make any length of are bound deletionChunk at a time.

// overVariableLimit is more ids than SQLite binds in one statement
// (SQLITE_MAX_VARIABLE_NUMBER, 32766): a list that long fails whole unless
// it is bound deletionChunk at a time.
const overVariableLimit = 33000

// storeRowsInBulk stores n rows, each made by build from its index, in
// batches, and returns them.
func storeRowsInBulk(t *testing.T, b *Bot, n int, build func(i int) Message) []Message {
	t.Helper()
	rows := make([]Message, n)
	for i := range rows {
		rows[i] = build(i)
		rows[i].BotID = b.botID
	}
	require.NoError(t, b.db.CreateInBatches(&rows, 1000).Error)
	return rows
}

// T10: a row kept for its uploads loses its text however many rows a
// deletion or clear keeps (keepForFileCleanup binds its ids in chunks).
func TestDeleted_ManyKeptRowsAllLoseTheirText(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	errs := captureErrors(t)
	rows := storeRowsInBulk(t, b, overVariableLimit, func(i int) Message {
		m := b.createMessage(shopChat, customer.ID, customer.Username, "user", "KEPT-SECRET", true)
		m.ImageFileIDs = []string{"f"}
		return m
	})
	ids := make([]uint, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}

	b.keepForFileCleanup(ids)

	assert.False(t, storedAnywhere(t, b, "KEPT-SECRET"), "every kept row's text is gone")
	assert.NotContains(t, errs.String(), "too many SQL variables")
}

// T10: a deletion that takes more of the owner's hand replies than SQLite
// binds in one statement still brings back what they answered (the rows
// they stood down are read in chunks).
func TestHandReply_AHugeDeletionOfHandRepliesBringsBackWhatTheyAnswered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	errs := captureErrors(t)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 5, customer, "CUSTOMER: price?"))
	storeRowsInBulk(t, b, overVariableLimit, func(i int) Message {
		m := b.createMessage(shopChat, shop.ID, shop.Username, roleBusinessOwner, "OWNER: an old hand reply", false)
		m.UserID, m.TelegramMessageID, m.HandReply, m.Aside = shop.ID, 10+i, true, true
		return m
	})
	last := 10 + overVariableLimit
	b.handleUpdate(context.Background(), nil, ownerText(last, "OWNER: it's $5"))
	require.Equal(t, last, storedRow(t, b, customer.ID, "CUSTOMER: price?").StoodDownBy)

	ids := make([]int, 0, overVariableLimit+1)
	for id := 10; id <= last; id++ {
		ids = append(ids, id)
	}
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, ids...)) // the customer cleared the chat's history
	settle(t, b)

	assert.NotContains(t, errs.String(), "too many SQL variables")
	require.Len(t, stub.requestBetas(), 1, "the question is answered")
	assert.Equal(t, "CUSTOMER: price?", lastText(t, stub, 0))
	assert.Len(t, tg.sent(), 1)
}

// Scoped r4 concern 4: a /clear_hard deletes for good the rows whose uploads
// went by their ids, deletionChunk at a time, rather than all the rows of its
// scope but those kept for their uploads, by one NOT IN list of them all,
// which fails past SQLite's limit on a statement's variables.
func TestClear_AHardClearBindsTheRowsItKeepsInChunks(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	stub.failDeletes = true // every row is kept for its upload
	b, _ := historyTestBot(t, stub)
	k := chatKey(8401)
	storeRowsInBulk(t, b, deletionChunk+100, func(int) Message {
		m := b.createMessage(k, 8401, "manyphotos", "user", "PHOTO-KEPT-SECRET", true)
		m.ImageFileIDs = []string{"f"}
		return m
	})
	var most atomic.Int64
	require.NoError(t, b.db.Callback().Delete().After("gorm:delete").Register("test:bound_vars", func(db *gorm.DB) {
		for n := int64(len(db.Statement.Vars)); n > most.Load(); {
			if most.CompareAndSwap(most.Load(), n) {
				break
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Delete().Remove("test:bound_vars") })

	_, _, err := b.clearChat(context.Background(), true, k, clearMark{})
	require.NoError(t, err)

	assert.LessOrEqual(t, most.Load(), int64(deletionChunk+8), "no delete binds more than a chunk of ids")
	assert.False(t, storedAnywhere(t, b, "PHOTO-KEPT-SECRET"), "the rows kept for their uploads lose their text")
	var kept int64
	require.NoError(t, b.db.Unscoped().Model(&Message{}).Where("chat_id = ? AND deleted_at IS NOT NULL", k.chatID).Count(&kept).Error)
	assert.Equal(t, int64(deletionChunk+100), kept, "and stay, soft-deleted, with their uploads' ids")
}
