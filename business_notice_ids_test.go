package main

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// I-7 (G2 R3-N1, blind G2 N2, N4): what a Business notice goes out as is
// the bot's own from the moment each send returns until its row records it,
// or the row is gone; when that record cannot be written it stays so, in
// the bot's bounded memory of them; and a notice whose send panics is
// marked possibly delivered.

// The blind G2 r2 P8: a two-part Business notice; while its second part
// goes out, the customer deletes its first part (4400), already on screen.
// No row stands for 4400 yet, but it is the bot's own from the moment its
// send returned: the deletion takes no possibly delivered reply, and the
// notice's row, once it records 4400, finds its tombstone and goes.
func TestBusiness_ADeletionOfANoticesSentPartDuringItsSendTakesNoUncertainReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeRow(t, b, shopChat, uncertainReply, 1)
	mock := b.tgBot.(*MockTelegramClient)
	installSends(mock, nil)
	var calls atomic.Int32
	mock.SendMessageFunc = func(ctx context.Context, _ *bot.SendMessageParams) (*models.Message, error) {
		n := calls.Add(1)
		if n == 2 {
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4400))
		}
		return &models.Message{ID: 4399 + int(n)}, nil
	}
	require.NoError(t, sendLongNotice(b))
	require.Equal(t, int32(2), calls.Load(), "it went out in two parts")
	waitAllIdle(t, b)
	assert.True(t, storedAnywhere(t, b, uncertainReply), "4400 is the bot's own notice's part: the uncertain reply stays")
	assert.Zero(t, noticeRowsLeft(t, b), "its row, recording 4400, finds its tombstone and goes")
}

// The scoped G2 r3 P3, inverted: a deletion of 4401 (the second part's real
// id, which the bot never learned) handled just before recordSentIDs writes
// 4400 onto the notice's row takes the row, marked possibly delivered, on a
// guess. 4400, still on screen, is noted as the bot's own then, from the
// notice's registration: a later deletion of it takes no uncertain reply.
func TestBusiness_ANoticeTakenOnAGuessBeforeItsIDsAreRecordedLeavesThemTheBotsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	var fired atomic.Bool
	name := "test:deletion_before_recordSentIDs"
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == "messages" && slices.Contains(tx.Statement.Selects, "TelegramMessageIDs") &&
			slices.Contains(tx.Statement.Selects, "TelegramMessageID") && fired.CompareAndSwap(false, true) {
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4401))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })

	maybeNoticeIn4400And4401(t, b)
	waitAllIdle(t, b)
	require.True(t, fired.Load(), "the deletion was handled just before recordSentIDs")
	require.Zero(t, noticeRowsLeft(t, b), "the guess took the notice")

	maybeRow(t, b, shopChat, uncertainReply, 1)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4400))
	waitAllIdle(t, b)
	assert.Empty(t, b.notOwn(shopChat, []int{4400}), "4400 is noted as the bot's own")
	assert.True(t, storedAnywhere(t, b, uncertainReply), "the deletion of the notice's 4400 takes no uncertain reply")
}

// maybeNoticeIn4400And4401 sends longNotice in two parts, the first out as
// 4400, the second timing out once its request is out: the notice is
// marked possibly delivered, and recordSentIDs then records 4400 on its row
// (the scoped G2 r3 review's scopedR3MaybeNotice).
func maybeNoticeIn4400And4401(t *testing.T, b *Bot) {
	t.Helper()
	mock := b.tgBot.(*MockTelegramClient)
	installSends(mock, nil)
	var calls atomic.Int32
	mock.SendMessageFunc = func(ctx context.Context, _ *bot.SendMessageParams) (*models.Message, error) {
		if calls.Add(1) == 1 {
			return &models.Message{ID: 4400}, nil
		}
		return nil, wroteThenFailed(ctx, context.DeadlineExceeded)
	}
	require.Error(t, sendLongNotice(b))
	require.Equal(t, int32(2), calls.Load(), "it went out in two parts")
}

// The scoped G2 r3 P3c, the control, as it was: the deletion of 4401
// handled once sendResponse returned takes the row with 4400 recorded, and
// 4400 is noted the bot's own (R3-1).
func TestBusiness_ANoticeTakenOnAGuessOnceItsIDsAreRecordedLeavesThemTheBotsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeNoticeIn4400And4401(t, b)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4401))
	waitAllIdle(t, b)
	require.Zero(t, noticeRowsLeft(t, b), "the guess took the notice")

	maybeRow(t, b, shopChat, uncertainReply, 1)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4400))
	waitAllIdle(t, b)
	assert.True(t, storedAnywhere(t, b, uncertainReply), "4400 is the bot's own: the uncertain reply stays")
}

// A notice whose row cannot record what it went out as (its write fails):
// that stays the bot's own, in its bounded memory of them, not forgotten:
// a later deletion of it takes no uncertain reply.
func TestBusiness_ANoticeWhoseIDsCannotBeRecordedLeavesThemTheBotsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	errs := captureErrorsLocked(t)
	name := "test:recordSentIDs_fails"
	require.NoError(t, b.db.Callback().Update().Before("gorm:update").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == "messages" && slices.Contains(tx.Statement.Selects, "TelegramMessageIDs") {
			_ = tx.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
	require.NoError(t, sendShopNotice(b, func(context.Context) (*models.Message, error) { return &models.Message{ID: 4600}, nil }))
	require.Contains(t, errs.String(), "recording the messages row", "its row's write failed")

	maybeRow(t, b, shopChat, uncertainReply, 1)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4600))
	waitAllIdle(t, b)
	assert.Empty(t, b.notOwn(shopChat, []int{4600}), "4600 is noted as the bot's own")
	assert.True(t, storedAnywhere(t, b, uncertainReply), "the deletion of the notice's 4600 takes no uncertain reply")
}

// The blind G2 r2 P5, turned into an assertion on the row (N4): a notice
// whose send panics is marked possibly delivered before its registration
// ends, the panic going on; a later deletion of a message no row stands
// for takes it (ruling R-f).
func TestBusiness_ANoticeWhoseSendPanicsIsMarkedPossiblyDelivered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_ = sendShopNotice(b, func(context.Context) (*models.Message, error) { panic("send panicked") })
	}()
	require.Equal(t, "send panicked", recovered, "the panic goes on")
	var row Message
	require.NoError(t, b.db.Unscoped().Where("text = ?", shopNotice).First(&row).Error)
	assert.True(t, row.PossiblyDelivered, "a message of it may be on screen with no id the bot knows")
	b.turnsMu.Lock()
	left := len(b.noticesOut[shopChat])
	b.turnsMu.Unlock()
	assert.Zero(t, left, "the registration ends with the send")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4700))
	waitAllIdle(t, b)
	assert.False(t, storedAnywhere(t, b, shopNotice), "the deletion may be of it: it goes")
}
