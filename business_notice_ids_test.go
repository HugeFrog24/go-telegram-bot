package main

import (
	"context"
	"errors"
	"slices"
	"strings"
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

// threePartNotice is a notice long enough to go out as three messages.
var threePartNotice = strings.Repeat("A LONG NOTICE. ", telegramMessageLimit/6)

// The scoped I2 review's Q1 (R2-1): a Business notice whose send panics once
// a part of it went out under an id leaves that part on screen, and its row,
// marked possibly delivered, records none of it. What it went out as is
// noted as the bot's own before the panic goes on, every message of it: a
// later deletion of one takes no uncertain reply, the last part's or an
// earlier one's (the scoped I2 round 2 review's Q11, I-45), and the
// notice's row stays, marked. At 2157be8 its registration ended with
// nothing noted, and the deletion took the uncertain reply. A panic before
// anything went out notes nothing: the chat gets no entry among the bot's
// own messages.
func TestBusiness_WhatANoticeWhoseSendPanicsWentOutAsIsTheBotsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name      string
		text      string
		panicking int32 // the send that panics, those before it out from 4400
		deleted   int
	}{
		{"one part out", longNotice, 2, 4400},
		{"two parts out, the second deleted", threePartNotice, 3, 4401},
		{"two parts out, the first deleted", threePartNotice, 3, 4400},
		{"nothing out", longNotice, 1, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, _ := setupBotForTest(t, 123)
			_ = captureInfo(t)
			_ = captureErrors(t)
			mock := b.tgBot.(*MockTelegramClient)
			installSends(mock, nil)
			var calls atomic.Int32
			mock.SendMessageFunc = func(context.Context, *bot.SendMessageParams) (*models.Message, error) {
				n := calls.Add(1)
				if n == c.panicking {
					panic("send panicked")
				}
				return &models.Message{ID: 4399 + int(n)}, nil
			}
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				_ = b.sendResponse(context.Background(), replyTarget{chatID: customer.ID, businessConnectionID: "bc1", shared: true}, c.text)
			}()
			require.Equal(t, "send panicked", recovered, "the panic goes on")
			require.Equal(t, c.panicking, calls.Load(), "it panicked once the parts before it went out")
			row := rowByText(t, b, c.text)
			require.NotZero(t, row.ID, "the notice's row is left")
			require.True(t, row.PossiblyDelivered, "marked")
			require.Empty(t, row.TelegramMessageIDs, "recording none of what it went out as")
			assertNoNoticeIDsHeld(t, b)
			if c.deleted == 0 {
				b.ownMessages.mu.Lock()
				defer b.ownMessages.mu.Unlock()
				assert.Nil(t, b.ownMessages.chats.get(tombstoneChat{conn: "bc1", chatID: customer.ID}), "nothing went out under an id: nothing is noted")
				return
			}

			maybeRow(t, b, shopChat, uncertainReply, 1)
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, c.deleted))
			waitAllIdle(t, b)
			assert.True(t, storedAnywhere(t, b, uncertainReply), "the deleted message is the bot's own notice's: the uncertain reply stays")
			assert.EqualValues(t, 1, noticeRowsLeft(t, b), "the notice's row stays, marked")
		})
	}
}

// The scoped I2 review's Q1c, the control: the same notice, its second part
// timing out once its request is out (no panic), leaves its row recording
// 4400, which is noted nowhere else; a deletion of 4400 takes the notice by
// it, and no uncertain reply.
func TestBusiness_ANoticeCutShortWithoutAPanicLeavesWhatItWentOutAsToItsRow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeNoticeIn4400And4401(t, b)
	var row Message
	require.NoError(t, b.db.Where("text LIKE ?", "A LONG NOTICE.%").First(&row).Error, "its row, cut to what went out")
	require.Equal(t, []int{4400}, row.TelegramMessageIDs, "its row records 4400")
	assert.Equal(t, []int{4400}, b.notOwn(shopChat, []int{4400}), "its row stands for 4400: it is not noted as the bot's own as well")

	maybeRow(t, b, shopChat, uncertainReply, 1)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4400))
	waitAllIdle(t, b)
	assert.True(t, storedAnywhere(t, b, uncertainReply), "the deletion is of the notice's 4400: the uncertain reply stays")
	assert.Zero(t, noticeRowsLeft(t, b), "the notice goes by its recorded 4400")
}

// The scoped I2 review's Q4 (R2-3): a Business notice that goes out in two
// parts, as 4600 and 4601, whose row cannot record them (its write fails).
// Both stay the bot's own, every message it went out as, not its first
// alone: a later deletion of 4601 takes no uncertain reply.
func TestBusiness_ATwoPartNoticeWhoseIDsCannotBeRecordedLeavesBothTheBotsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	errs := captureErrorsLocked(t)
	name := "test:two_part_recordSentIDs_fails"
	require.NoError(t, b.db.Callback().Update().Before("gorm:update").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == "messages" && slices.Contains(tx.Statement.Selects, "TelegramMessageIDs") {
			_ = tx.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
	mock := b.tgBot.(*MockTelegramClient)
	installSends(mock, nil)
	var calls atomic.Int32
	mock.SendMessageFunc = func(context.Context, *bot.SendMessageParams) (*models.Message, error) {
		return &models.Message{ID: 4599 + int(calls.Add(1))}, nil
	}
	require.NoError(t, sendLongNotice(b))
	require.Equal(t, int32(2), calls.Load(), "it went out in two parts")
	require.Contains(t, errs.String(), "recording the messages row", "its row's write failed")
	waitAllIdle(t, b)
	assert.Empty(t, b.notOwn(shopChat, []int{4600, 4601}), "both are noted as the bot's own")

	maybeRow(t, b, shopChat, uncertainReply, 1)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4601))
	waitAllIdle(t, b)
	assert.True(t, storedAnywhere(t, b, uncertainReply), "the deletion of the notice's 4601 takes no uncertain reply")
}

// The scoped I2 review's Q5 (R2-3): a Business notice that goes out in
// three parts, the first two as 4400 and 4401, the third timing out once
// its request is out. A deletion of 4402 handled just before recordSentIDs
// takes its row on a guess: each message its registration holds, 4400 and
// 4401, not its first alone, is noted as the bot's own then, and a later
// deletion of 4401 takes no uncertain reply.
func TestBusiness_ANoticeTakenOnAGuessLeavesEachMessageItsRegistrationHoldsTheBotsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	var fired atomic.Bool
	name := "test:three_part_deletion_before_recordSentIDs"
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == "messages" && slices.Contains(tx.Statement.Selects, "TelegramMessageIDs") &&
			slices.Contains(tx.Statement.Selects, "TelegramMessageID") && fired.CompareAndSwap(false, true) {
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4402))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
	mock := b.tgBot.(*MockTelegramClient)
	installSends(mock, nil)
	var calls atomic.Int32
	mock.SendMessageFunc = func(ctx context.Context, _ *bot.SendMessageParams) (*models.Message, error) {
		if n := calls.Add(1); n <= 2 {
			return &models.Message{ID: 4399 + int(n)}, nil
		}
		return nil, wroteThenFailed(ctx, context.DeadlineExceeded)
	}
	require.Error(t, b.sendResponse(context.Background(), replyTarget{chatID: customer.ID, businessConnectionID: "bc1", shared: true}, threePartNotice))
	require.Equal(t, int32(3), calls.Load(), "it went out in three parts")
	waitAllIdle(t, b)
	require.True(t, fired.Load(), "the deletion was handled just before recordSentIDs")
	require.Zero(t, noticeRowsLeft(t, b), "the guess took the notice")
	assert.Empty(t, b.notOwn(shopChat, []int{4400, 4401}), "both are noted as the bot's own")

	maybeRow(t, b, shopChat, uncertainReply, 1)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4401))
	waitAllIdle(t, b)
	assert.True(t, storedAnywhere(t, b, uncertainReply), "the deletion of the notice's 4401 takes no uncertain reply")
}

// The scoped I2 review's Q6 (R2-3): a notice whose row is soft-deleted
// while its send is out (as a /clear's delete would), and whose send then
// panics. Its mark is written Unscoped (markPossiblyDelivered), so it
// reaches the soft-deleted row too, and a later deletion of a message no
// row stands for finds it (possiblyDeliveredRows reads Unscoped): it goes.
func TestBusiness_APanickedSendsMarkReachesANoticeRowSoftDeletedMeanwhile(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	var softErr error
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_ = sendShopNotice(b, func(context.Context) (*models.Message, error) {
			softErr = b.db.Where("text = ?", shopNotice).Delete(&Message{}).Error
			panic("send panicked")
		})
	}()
	require.Equal(t, "send panicked", recovered, "the panic goes on")
	require.NoError(t, softErr, "the row was soft-deleted during the send")
	var row Message
	require.NoError(t, b.db.Unscoped().Where("text = ?", shopNotice).First(&row).Error)
	require.True(t, row.DeletedAt.Valid, "soft-deleted")
	assert.True(t, row.PossiblyDelivered, "the mark reaches the soft-deleted row")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4700))
	waitAllIdle(t, b)
	var left int64
	require.NoError(t, b.db.Unscoped().Model(&Message{}).Where("text = ?", shopNotice).Count(&left).Error)
	assert.Zero(t, left, "the deletion may be of it: it goes")
}
