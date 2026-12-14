package main

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// H-C2 batch G2 round 3, R3-1 (the blind re-check's N1 and N3, the scoped
// re-check's R2-N5): a reply or a notice of the bot's that a deletion in a
// Business chat takes whole, on a guess, by a message it went out as, or by
// its tombstone as it is filed, leaves the other messages it went out as on
// screen with no row standing for them. They are the bot's own from before
// the row goes: a deletion of one takes no possibly delivered reply. Each
// test's uncertain reply (uncertainReply, maybeRow) answers message 1, so an
// unplaced deletion of any later message takes it.

// longNotice is a notice long enough to go out as two messages.
var longNotice = strings.Repeat("A LONG NOTICE. ", telegramMessageLimit/10)

// noticeRowsLeft is how many rows of longNotice are stored, soft-deleted
// ones included.
func noticeRowsLeft(t *testing.T, b *Bot) int64 {
	t.Helper()
	var left int64
	require.NoError(t, b.db.Unscoped().Model(&Message{}).Where("text LIKE ?", "A LONG NOTICE.%").Count(&left).Error)
	return left
}

// sendLongNotice sends longNotice to the customer through bc1.
func sendLongNotice(b *Bot) error {
	return b.sendResponse(context.Background(), replyTarget{chatID: customer.ID, businessConnectionID: "bc1", shared: true}, longNotice)
}

// The blind re-check's P10 (red at 759be1b): a notice in two parts whose
// first goes out as 4400 and whose second times out once its request is out
// is marked possibly delivered, its row recording 4400. A later deletion of
// 4401 (its second part's real id, which the bot never learned) takes it on
// a guess. 4400 stays on screen, the bot's own: a deletion of it takes no
// uncertain reply filed since.
func TestBusiness_WhatANoticeTakenOnAGuessAfterItsSendWentOutAsIsTheBotsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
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
	row := rowByText(t, b, strings.TrimSpace(longNotice))
	require.True(t, row.PossiblyDelivered)
	require.Equal(t, []int{4400}, row.TelegramMessageIDs)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4401))
	require.Zero(t, noticeRowsLeft(t, b), "the guess takes the notice")

	maybeRow(t, b, shopChat, uncertainReply, 1)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4400))
	assert.True(t, storedAnywhere(t, b, uncertainReply), "a deletion of the notice's first part is of the bot's own message")
	assert.Contains(t, memoryIn(b, shopChat), uncertainReply)
}

// The blind re-check's P10r (red at 759be1b): the same for a possibly
// delivered reply that went out as 2001 and as a message with no id (2003):
// a deletion of 2003 takes it on a guess, and a later deletion of 2001
// takes no uncertain reply filed since.
func TestBusiness_WhatAReplyTakenOnAGuessWentOutAsIsTheBotsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const first = "REPLY: may have gone out, its first part 2001"
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeRow(t, b, shopChat, first, 1, 2001)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2003))
	require.False(t, storedAnywhere(t, b, first), "the guess takes it")

	maybeRow(t, b, shopChat, uncertainReply, 1)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2001))
	assert.True(t, storedAnywhere(t, b, uncertainReply), "a deletion of the taken reply's first part is of the bot's own message")
	assert.Contains(t, memoryIn(b, shopChat), uncertainReply)
}

// The guess as a reply is filed (discardIfUnplaced; red at 759be1b): a
// reply being written that went out as 2001 and as a message with no id,
// while a deletion of 2003, a message no row stands for, is handled, is
// taken as it is filed. 2001 stays on screen, the bot's own once the turn
// is over too.
func TestBusiness_WhatAReplyTakenOnAGuessAsItIsFiledWentOutAsIsTheBotsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const part = "REPLY part 1: order 78 ships Tuesday"
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	turn := runningBusinessTurn(t, b, part, 2001)
	b.noteSent(turn, delivered{maybe: true, lost: true}) // its next message may have gone out, with no id

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2003))
	b.recordDelivered(turn, shopChat)
	b.finishTurn(turn)
	waitAllIdle(t, b)
	require.False(t, storedAnywhere(t, b, part), "the guess takes it as it is filed")

	maybeRow(t, b, shopChat, uncertainReply, 1)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2001))
	assert.True(t, storedAnywhere(t, b, uncertainReply), "2001 is the bot's own: the uncertain reply stays")
	assert.Contains(t, memoryIn(b, shopChat), uncertainReply)
}

// A reply filed as two messages (2001, 2002) goes whole when a deletion
// names one of them (red at 759be1b): 2002 stays on screen, the bot's own.
func TestBusiness_TheRestOfAReplyADeletionTakesWholeIsTheBotsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const reply = "REPLY: order 78 ships Tuesday, in two parts"
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	turn := runningBusinessTurn(t, b, reply, 2001, 2002)
	b.recordDelivered(turn, shopChat)
	b.finishTurn(turn)
	require.Equal(t, []int{2001, 2002}, rowByText(t, b, reply).TelegramMessageIDs)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2001))
	require.False(t, storedAnywhere(t, b, reply), "the whole reply goes")

	maybeRow(t, b, shopChat, uncertainReply, 1)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2002))
	assert.True(t, storedAnywhere(t, b, uncertainReply), "2002 is the bot's own: the uncertain reply stays")
	assert.Contains(t, memoryIn(b, shopChat), uncertainReply)
}

// A reply being written that went out as 2001 and 2002, 2001 deleted
// meanwhile, goes as it is filed, by 2001's tombstone (red at 759be1b): 2002
// stays on screen, the bot's own once the turn is over too.
func TestBusiness_TheRestOfAReplyItsTombstoneTakesIsTheBotsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const reply = "REPLY: order 78 ships Tuesday, in two parts"
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	turn := runningBusinessTurn(t, b, reply, 2001, 2002)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2001))
	b.recordDelivered(turn, shopChat)
	b.finishTurn(turn)
	waitAllIdle(t, b)
	require.False(t, storedAnywhere(t, b, reply), "its tombstone takes it as it is filed")

	maybeRow(t, b, shopChat, uncertainReply, 1)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2002))
	assert.True(t, storedAnywhere(t, b, uncertainReply), "2002 is the bot's own: the uncertain reply stays")
	assert.Contains(t, memoryIn(b, shopChat), uncertainReply)
}

// The blind re-check's P9 (N3, a forced interleaving; red at 759be1b): a
// running Business reply has gone out as 2001; the customer deletes 2001,
// and the reply's turn files the reply (its row takes 2001's tombstone and
// goes) and ends just as the deletion's handler reads the rows of what it
// deleted (a gorm query callback before that read). The handler then finds
// no row and no running turn; 2001 is the bot's own all the same, noted
// before its row went, so the uncertain reply stays.
func TestBusiness_ARunningReplysPartDeletedAsItsTurnEndsTakesNoUncertainReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const part = "REPLY part 1: order 78 ships Tuesday"
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeRow(t, b, shopChat, uncertainReply, 1)
	turn := runningBusinessTurn(t, b, part, 2001)

	var armed, fired atomic.Bool
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:file_before_rows_read", func(db *gorm.DB) {
		if !armed.Load() || db.Statement.Table != "messages" || !fired.CompareAndSwap(false, true) {
			return
		}
		b.recordDelivered(turn, shopChat)
		b.finishTurn(turn)
	}))
	armed.Store(true)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2001))
	waitAllIdle(t, b)

	require.True(t, fired.Load(), "the turn filed and ended as the rows were read")
	assert.False(t, storedAnywhere(t, b, part), "the reply 2001 was part of goes (its tombstone)")
	assert.True(t, storedAnywhere(t, b, uncertainReply), "2001 is the bot's own: the uncertain reply stays")
	assert.Contains(t, memoryIn(b, shopChat), uncertainReply)
}

// The order (red under the noting moved after the row goes): a deletion of
// 2001 handled just as the row of a reply taken on a guess, which went out
// as 2001, is deleted for good finds 2001 the bot's own already, and takes
// no uncertain reply.
func TestBusiness_WhatAReplyTakenOnAGuessWentOutAsIsTheBotsOwnBeforeItsRowGoes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const first = "REPLY: may have gone out, its first part 2001"
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeRow(t, b, shopChat, first, 1, 2001)
	arm, fired := onDeleteForGood(t, b, func() {
		maybeRow(t, b, shopChat, uncertainReply, 1)
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2001))
	})
	arm()
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2003))

	require.True(t, fired.Load(), "the deletion of 2001 was handled as the guessed reply's row went for good")
	assert.False(t, storedAnywhere(t, b, first), "the guess takes it")
	assert.True(t, storedAnywhere(t, b, uncertainReply), "2001 is the bot's own: the uncertain reply stays")
	assert.Contains(t, memoryIn(b, shopChat), uncertainReply)
}

// The order on the tombstone's path (red under that noting moved after the
// row goes): a notice in two parts (4400, 4401), 4400 deleted while 4401 is
// sent, goes by 4400's tombstone once its ids are recorded. A deletion of
// 4400 handled just as the notice's row is deleted for good, standing for
// the first deletion's handler still on its way to its read of the rows,
// finds 4400 the bot's own already, and takes no uncertain reply.
func TestBusiness_ANoticeItsTombstoneTakesIsTheBotsOwnBeforeItsRowGoes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	arm, fired := onDeleteForGood(t, b, func() {
		maybeRow(t, b, shopChat, uncertainReply, 1)
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4400))
	})
	mock := b.tgBot.(*MockTelegramClient)
	installSends(mock, nil)
	var calls atomic.Int32
	mock.SendMessageFunc = func(ctx context.Context, _ *bot.SendMessageParams) (*models.Message, error) {
		if calls.Add(1) == 1 {
			return &models.Message{ID: 4400}, nil
		}
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4400)) // the customer deletes the first part at once
		arm()
		return &models.Message{ID: 4401}, nil
	}
	require.NoError(t, sendLongNotice(b))
	require.Equal(t, int32(2), calls.Load(), "it went out in two parts")

	require.True(t, fired.Load(), "the deletion of 4400 was handled as the notice's row went for good")
	assert.Zero(t, noticeRowsLeft(t, b), "the notice goes, by its tombstone")
	assert.True(t, storedAnywhere(t, b, uncertainReply), "4400 is the bot's own: the uncertain reply stays")
	assert.Contains(t, memoryIn(b, shopChat), uncertainReply)
}

// A clear notes none of its rows as the bot's own (R3-1 leaves clears out,
// whose rows go by their sender's choice): a customer's /clear_hard of 64 of
// their messages leaves a message of the bot's that no row stands for (900,
// say a status line left on screen) known as its own, so a deletion of it
// takes no uncertain reply.
func TestBusiness_AClearNotesNoneOfItsRowsAsTheBotsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	to := replyTarget{chatID: customer.ID, businessConnectionID: "bc1", shared: true}
	b.noteOwnMessages(to, 900)
	for i := range ownMessagesPerChat {
		m := b.createMessage(shopChat, customer.ID, customer.Username, "user", "CUSTOMER: message to clear", true)
		m.TelegramMessageID = 100 + i
		require.NoError(t, b.storeMessage(&m))
	}

	b.handleUpdate(context.Background(), nil, businessCommandFrom(customer, 300, "/clear_hard"))
	waitAllIdle(t, b)
	require.False(t, storedAnywhere(t, b, "CUSTOMER: message to clear"), "the clear takes them for good")

	maybeRow(t, b, shopChat, uncertainReply, 1)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 900))
	assert.True(t, storedAnywhere(t, b, uncertainReply), "900 is still the bot's own: the uncertain reply stays")
}

// The same for a clear that takes the bot's rows (a pin): with the user role
// given history:clear_hard:any, a customer's /clear_hard clears the Business
// chat whole (clearWholeChat), the bot's 64 replies there with it. None of
// what they went out as is noted as the bot's own, so 900 still is.
func TestBusiness_AWholeChatClearNotesNoneOfTheBotsRowsAsItsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const reply = "BOT: a reply the clear takes"
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	grantUserScope(t, b, ScopeHistoryClearHardAny)
	to := replyTarget{chatID: customer.ID, businessConnectionID: "bc1", shared: true}
	b.noteOwnMessages(to, 900)
	for i := range ownMessagesPerChat {
		m := b.createMessage(shopChat, 0, "", "assistant", reply, false)
		m.TelegramMessageID, m.TelegramMessageIDs = 100+i, []int{100 + i}
		require.NoError(t, b.storeMessage(&m))
	}

	b.handleUpdate(context.Background(), nil, businessCommandFrom(customer, 300, "/clear_hard"))
	waitAllIdle(t, b)
	require.False(t, storedAnywhere(t, b, reply), "the clear takes the bot's rows too, for good")

	maybeRow(t, b, shopChat, uncertainReply, 1)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 900))
	assert.True(t, storedAnywhere(t, b, uncertainReply), "900 is still the bot's own: the uncertain reply stays")
}
