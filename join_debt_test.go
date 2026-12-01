package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// N1 (H-B2 r3, blind r2 #1, scoped SR2-3): a join applies the debt as a
// load does. A message whose deletion is owed never joins, by any path
// (joinConversation, joinText, joinMedia, a hand reply's rejoin), with or
// without a tombstone; an album owed a trim joins without the photos it
// owes; nothing of it reaches a turn, and its row stays as the debt leaves
// it.

// asideCustomerRow stores a customer message of shopChat aside, as at
// intake before it joins (a photo uploading, a voice note transcribing).
func asideCustomerRow(t *testing.T, b *Bot, tg int, text string) Message {
	t.Helper()
	b.getOrCreateChatMemory(shopChat)
	m := b.createMessage(shopChat, customer.ID, customer.Username, "user", text, true)
	m.TelegramMessageID = tg
	m.Aside = true
	require.NoError(t, b.storeMessage(&m))
	return m
}

// owedDeletionOf has the customer delete message tg while every delete
// fails: the conversation owes it. The returned arm lets deletes through
// again.
func owedDeletionOf(t *testing.T, b *Bot, tg int) func() {
	t.Helper()
	arm := failMessageDeletes(t, b.db, true, true)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, tg))
	waitAllIdle(t, b)
	require.True(t, owes(b, shopChat), "the failed deletion is owed")
	return func() { arm.Store(false) }
}

// Blind r2 probe 1, inverted: the tombstone gone, a message owed its
// delete does not join; paying the debt leaves it out too.
func TestJoinDebt_AMessageOwedItsDeleteDoesNotJoinOnceItsTombstoneIsGone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	m := asideCustomerRow(t, b, 41, "DELETED-SECRET: card 4111")
	pass := owedDeletionOf(t, b, 41)
	advance(b, tombstoneTTL+time.Minute)
	_, joined := b.joinConversation(m)
	assert.False(t, joined)
	assert.NotContains(t, memoryIn(b, shopChat), "DELETED-SECRET: card 4111")
	assert.True(t, albumRow(t, b, m.ID).Aside, "its row stays aside")
	pass()
	b.payDebts()
	assert.False(t, owes(b, shopChat))
	assert.NotContains(t, memoryIn(b, shopChat), "DELETED-SECRET: card 4111")
}

// Blind r2 probe 1b, inverted: the deletion handled before the message
// joins, its connection's lookup failing (no tombstone): the message does
// not join.
func TestJoinDebt_AMessageOwedItsDeleteWithNoTombstoneDoesNotJoin(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.tgBot.(*MockTelegramClient).GetBusinessConnectionFunc = func(context.Context, *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		return nil, errors.New("telegram: 502 Bad Gateway")
	}
	m := asideCustomerRow(t, b, 51, "DELETED-NO-TOMBSTONE")
	owedDeletionOf(t, b, 51)
	require.False(t, b.buried(shopChat, 51), "no tombstone: the lookup failed")
	_, joined := b.joinConversation(m)
	assert.False(t, joined)
	assert.NotContains(t, memoryIn(b, shopChat), "DELETED-NO-TOMBSTONE")
}

// joinText: the text owed its delete does not join, lands (it is no longer
// on its way), and no batch or turn is made of it.
func TestJoinDebt_ATextOwedItsDeleteDoesNotJoinNorWait(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	m := asideCustomerRow(t, b, 61, "DELETED-TEXT")
	owedDeletionOf(t, b, 61)
	advance(b, tombstoneTTL+time.Minute)
	_, outcome := b.joinText(m)
	assert.Equal(t, joinCleared, outcome)
	assert.NotContains(t, memoryIn(b, shopChat), "DELETED-TEXT")
	b.intakeBuffersMu.Lock()
	assert.Empty(t, b.textsOnWay[shopChat], "no longer on its way")
	assert.Empty(t, b.intakeBuffers, "no batch")
	b.intakeBuffersMu.Unlock()
	assert.True(t, chatIdle(b, shopChat.chatID), "no turn")
}

// Blind r2 probe 2, inverted: the media turn's join of an album owed a trim,
// once the tombstone is gone, joins without the deleted photo, and its row
// keeps its photos as the debt leaves it.
func TestJoinDebt_AMediaJoinOfAnAlbumOwedATrimShowsNoDeletedPhoto(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.getOrCreateChatMemory(shopChat)
	album := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ALBUM", true)
	album.ImageFileIDs, album.TelegramMessageIDs, album.TelegramMessageID = []string{"f10", "f11", "f12"}, []int{10, 11, 12}, 10
	album.Aside = true
	require.NoError(t, b.storeMessage(&album))
	arm := failTrims(t, b.db)
	defer arm.Store(false)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 11))
	waitAllIdle(t, b)
	require.True(t, owes(b, shopChat), "the failed trim is owed")
	advance(b, tombstoneTTL+time.Minute)
	held, outcome := b.joinMedia(album, &mediaTurn{ctx: context.Background(), ticket: b.reserveSeq()})
	assert.Equal(t, joinOK, outcome)
	assert.Equal(t, []string{"f10", "f12"}, held.ImageFileIDs, "the deleted photo does not join")
	assert.Equal(t, [][]string{{"f10", "f12"}}, memoryImages(b, shopChat))
	assert.Equal(t, []string{"f10", "f11", "f12"}, albumRow(t, b, album.ID).ImageFileIDs, "the row as the debt leaves it")
}

// A media message owed its delete is not pinned in the window, and does
// not join.
func TestJoinDebt_AMediaMessageOwedItsDeleteIsNotPinned(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	m := asideCustomerRow(t, b, 71, "DELETED-PHOTO-CAPTION")
	owedDeletionOf(t, b, 71)
	advance(b, tombstoneTTL+time.Minute)
	_, outcome := b.joinMedia(m, &mediaTurn{ctx: context.Background(), ticket: b.reserveSeq()})
	assert.Equal(t, joinCleared, outcome)
	mem := b.getOrCreateChatMemory(shopChat)
	assert.Zero(t, mem.pinnedSeq.Load(), "not pinned")
	assert.NotContains(t, memoryIn(b, shopChat), "DELETED-PHOTO-CAPTION")
}

// Scoped SR2-P3, inverted: a stood-down customer message, deleted while
// deletes fail (owed), rejoins nowhere once its tombstone is gone and the
// owner's hand reply that stood it down is deleted: no model call is made
// on it.
func TestJoinDebt_AHandReplysDeletionRejoinsNoRowOwedItsDelete(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.handleUpdate(context.Background(), nil, ownerText(42, "OWNER: hello"))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 41, customer, "CUSTOMER-SECRET: sent before the owner's reply"))
	waitAllIdle(t, b)
	pass := owedDeletionOf(t, b, 41)
	defer pass()
	advance(b, tombstoneTTL+time.Minute)
	before := len(stub.requestBetas())
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 42))
	waitAllIdle(t, b)
	assert.NotContains(t, memoryIn(b, shopChat), "CUSTOMER-SECRET: sent before the owner's reply")
	assert.Equal(t, before, len(stub.requestBetas()), "no model call on it")
	var row Message
	require.NoError(t, b.db.Unscoped().Where("text = ?", "CUSTOMER-SECRET: sent before the owner's reply").Take(&row).Error)
	assert.True(t, row.Aside, "its row stays aside")
}

// A deletion owed between the join's placement and its row's write: the
// join's second step refuses the message, and it leaves memory.
func TestJoinDebt_ADeletionOwedAsTheRowIsWrittenTakesTheMessageOut(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	m := asideCustomerRow(t, b, 81, "DELETED-AS-IT-JOINS")
	var once sync.Once
	name := "test:owe_mid_join"
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if set, ok := tx.Statement.Dest.(map[string]any); ok && set["aside"] == false {
			if _, joining := set["timestamp"]; joining {
				once.Do(func() { b.owe(shopChat, owedDelete, []uint{m.ID}, owedWrite{}) })
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
	_, joined := b.joinConversation(m)
	assert.False(t, joined)
	assert.NotContains(t, memoryIn(b, shopChat), "DELETED-AS-IT-JOINS")
}

// A copy in memory of a message owed its delete leaves memory as the
// message is refused.
func TestJoinDebt_ARefusedMessageLeavesMemory(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	m := storeTgIn(t, b, shopChat, 91, "IN MEMORY, THEN OWED")
	b.owe(shopChat, owedDelete, []uint{m.ID}, owedWrite{})
	_, joined := b.joinConversation(m)
	assert.False(t, joined)
	assert.NotContains(t, memoryIn(b, shopChat), "IN MEMORY, THEN OWED")
}

// P4 (H-B2 r4, blind r3 #4, scoped SR3-1): the deletion owed as the join's
// row was written: the second step refuses the message and puts the row
// back aside, so a restart before the delete is paid loads it nowhere.
// Blind r3 BP3 and scoped RP2, inverted.
func TestJoinDebt_ARefusalAfterTheRowsWritePutsItBackAside(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	m := asideCustomerRow(t, b, 82, "DELETED-AS-IT-JOINS")
	var once sync.Once
	name := "test:owe_mid_join_back"
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if set, ok := tx.Statement.Dest.(map[string]any); ok && set["aside"] == false {
			if _, joining := set["timestamp"]; joining {
				once.Do(func() { b.owe(shopChat, owedDelete, []uint{m.ID}, owedWrite{}) })
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
	_, joined := b.joinConversation(m)
	assert.False(t, joined)
	assert.True(t, albumRow(t, b, m.ID).Aside, "back aside")
	assert.NotContains(t, memoryIn(restarted(t, b), shopChat), "DELETED-AS-IT-JOINS", "a restart loads it nowhere")
}
