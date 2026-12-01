package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// P1 (H-B2 r4, blind r3 #1): a Business deletion whose rows cannot be read
// (rowsOfMessages, or possiblyDeliveredRows) is never dropped. It leaves
// memory at once, as the deletion would have, and the conversation owes it
// by Telegram message id (owedUnread): the debt hides what it names from
// every load and join, pins the memory, and the tidy tick reads the rows
// again and applies the deletion.

// failRowsRead fails, while armed, the reads of messages whose WHERE
// clause holds want: the deletion's lookup of its rows.
func failRowsRead(t *testing.T, db *gorm.DB, want string) *atomic.Bool {
	t.Helper()
	arm := new(atomic.Bool)
	arm.Store(true)
	name := "test:fail_rows_read_" + want
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		if arm.Load() && tx.Statement.Table == "messages" && tx.Statement.Unscoped &&
			strings.Contains(fmt.Sprint(tx.Statement.Clauses["WHERE"].Expression), want) {
			_ = tx.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Query().Remove(name) })
	return arm
}

// Blind r3 BP4, inverted: the deleted message leaves memory, is owed, keeps
// its memory loaded, and goes for good once the tick reads its rows.
func TestDeletionDebt_ADeletionWhoseLookupFailsLeavesMemoryAndIsOwed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	storeTgIn(t, b, shopChat, 21, "CUSTOMER-SECRET: read fails")
	answerIn(t, b, shopChat, "BOT: noted")
	reads := failRowsRead(t, b.db, "json_each")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
	waitAllIdle(t, b)
	assert.Equal(t, []string{"BOT: noted"}, memoryIn(b, shopChat), "out of memory at once")
	assert.True(t, owes(b, shopChat), "owed by its Telegram id")
	advance(b, tombstoneTTL+time.Minute)
	idleAll(b)
	assert.True(t, loaded(b, shopChat), "owing it: kept loaded")
	b.chatMemoriesMu.Lock()
	delete(b.chatMemories, shopChat) // as a load would see it, the debt kept
	b.chatMemoriesMu.Unlock()
	assert.Equal(t, []string{"BOT: noted"}, memoryIn(b, shopChat), "a load leaves it out")
	b.payDebts() // its rows still cannot be read
	assert.True(t, owes(b, shopChat), "still owed")

	reads.Store(false)
	b.payDebts()
	assert.False(t, owes(b, shopChat), "paid")
	assert.False(t, storedAnywhere(t, b, "CUSTOMER-SECRET: read fails"), "deleted for good")
	idleAll(b)
	assert.False(t, loaded(b, shopChat))
	assert.Equal(t, []string{"BOT: noted"}, memoryIn(restarted(t, b), shopChat), "a restart loads nothing of it")
}

// The album variant: the deletion of one photo whose lookup fails cuts the
// album in memory and on every load, and the tick trims its row.
func TestDeletionDebt_AnAlbumsPhotoWhoseLookupFailsIsCutEverywhere(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, album := albumOwedIn(t)
	reads := failRowsRead(t, b.db, "json_each")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 11))
	waitAllIdle(t, b)
	assert.Equal(t, [][]string{{"f10", "f12"}}, memoryImages(b, shopChat), "cut in memory at once")
	b.chatMemoriesMu.Lock()
	delete(b.chatMemories, shopChat)
	b.chatMemoriesMu.Unlock()
	assert.Equal(t, [][]string{{"f10", "f12"}}, memoryImages(b, shopChat), "and on a load")
	reads.Store(false)
	b.payDebts()
	assert.False(t, owes(b, shopChat))
	assert.Equal(t, []int{10, 12}, albumRow(t, b, album.ID).TelegramMessageIDs, "the tick trimmed it")
}

// A join after the failed lookup is refused.
func TestDeletionDebt_AJoinAfterAFailedLookupIsRefused(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	m := asideCustomerRow(t, b, 41, "DELETED, ITS LOOKUP FAILED")
	failRowsRead(t, b.db, "json_each")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 41))
	waitAllIdle(t, b)
	advance(b, tombstoneTTL+time.Minute)
	_, joined := b.joinConversation(m)
	assert.False(t, joined)
	assert.NotContains(t, memoryIn(b, shopChat), "DELETED, ITS LOOKUP FAILED")
}

// A reply that may have gone out as a deleted message whose lookup of such
// replies fails (possiblyDeliveredRows): it leaves memory, is owed, and the
// tick deletes it for good.
func TestDeletionDebt_APossiblyDeliveredReplyWhoseLookupFailsIsOwed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	storeTgIn(t, b, shopChat, 31, "QUESTION")
	turn := filingTurn(t, b, shopChat)
	b.noteSent(turn, delivered{text: "REPLY THAT MAY HAVE GONE OUT", maybe: true})
	_, err := b.recordTurnReply(turn, shopChat, "REPLY THAT MAY HAVE GONE OUT")
	require.NoError(t, err)
	b.finishTurn(turn)
	require.Contains(t, memoryIn(b, shopChat), "REPLY THAT MAY HAVE GONE OUT")
	reads := failRowsRead(t, b.db, "possibly_delivered")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 900)) // no row stands for 900: maybe the reply
	waitAllIdle(t, b)
	assert.NotContains(t, memoryIn(b, shopChat), "REPLY THAT MAY HAVE GONE OUT", "out of memory at once")
	assert.True(t, owes(b, shopChat))
	b.chatMemoriesMu.Lock()
	delete(b.chatMemories, shopChat)
	b.chatMemoriesMu.Unlock()
	assert.NotContains(t, memoryIn(b, shopChat), "REPLY THAT MAY HAVE GONE OUT", "a load leaves it out")
	reads.Store(false)
	b.payDebts()
	assert.False(t, owes(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "REPLY THAT MAY HAVE GONE OUT"), "deleted for good")
}
