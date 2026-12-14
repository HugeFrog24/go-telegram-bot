package main

import (
	"context"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// H-C2 batch G2 round 2, R2-4 (the blind review's F6): two of the bot's own
// messages in a Business chat that no row stands for are known as its own
// from before a deletion can name them. A deletion of one takes no possibly
// delivered reply.

// Each test's uncertain reply (uncertainReply, maybeRow) may have reached
// the customer: an unplaced deletion of a message sent after what it
// answers (1) takes it.

// onDeleteForGood runs during, once, as soon as rows of messages are deleted
// for good (a gorm delete callback, after its transaction is committed),
// from when arm is called.
func onDeleteForGood(t *testing.T, b *Bot, during func()) (arm func(), fired *atomic.Bool) {
	t.Helper()
	var armed atomic.Bool
	fired = new(atomic.Bool)
	hook := func(db *gorm.DB) {
		if !armed.Load() || !db.Statement.Unscoped || db.Statement.Table != "messages" || db.RowsAffected == 0 ||
			!fired.CompareAndSwap(false, true) {
			return
		}
		during()
	}
	require.NoError(t, b.db.Callback().Delete().After("gorm:commit_or_rollback_transaction").Register("test:on_delete_for_good", hook))
	return func() { armed.Store(true) }, fired
}

// A customer's album straddling their own /clear (10 between its photos 9
// and 11, as only a test can make it), refused by the rate limit at its
// flush (admitAtFlush), and a deletion of its photo 11 handled just as its
// row is deleted for good: its items are counted as refused before the row
// goes, so the deletion finds the bot's refusal, and takes no uncertain
// reply. At 72efa3e they were counted only after: the deletion found
// neither a row nor a refusal, and took the uncertain reply (red there).
func TestAlbum_ADeletionAsARefusedAlbumsRowGoesTakesNoUncertainReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream(), candleFarmStream())
	b, _ := historyTestBot(t, stub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	b.config.MessagePerHour, b.config.MessagePerDay = 1, 100
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 3, customer, "CUSTOMER: the hour's one message"))
	waitAllIdle(t, b)
	require.Len(t, stub.requestBetas(), 1)
	b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 10, customer, "/clear"))
	waitAllIdle(t, b)
	maybeRow(t, b, shopChat, uncertainReply, 1)
	arm, fired := onDeleteForGood(t, b, func() {
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 11))
	})
	arm()

	const caption = "CUSTOMER ALBUM: across the clear"
	for i, id := range []int{9, 11} {
		c := ""
		if i == 0 {
			c = caption
		}
		b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{
			ID: id, Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer,
			BusinessConnectionID: "bc1", MediaGroupID: "balb", Caption: c,
			Photo: []models.PhotoSize{{FileID: "bp" + strconv.Itoa(id), Width: 1, Height: 1}},
		}})
	}
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAllIdle(t, b)

	require.True(t, fired.Load(), "the deletion was handled as the album's row went for good")
	assert.Len(t, stub.requestBetas(), 1, "the album is not answered")
	assert.False(t, storedAnywhere(t, b, caption), "its row is gone")
	assert.True(t, storedAnywhere(t, b, uncertainReply), "a deletion of a message the bot refused takes no uncertain reply")
}

// A Business notice in two parts: the first goes out as 4400, and as the
// second's send times out once its request is out, a deletion of 4300, a
// message no row stands for, is handled: the notice may be what it deleted,
// and is taken on that guess (sendResponse). Its first part stays on screen
// with no row standing for it, noted as the bot's own: a later deletion of
// it takes no uncertain reply. At 72efa3e it was not noted, and that
// deletion took the uncertain reply (red there).
func TestBusiness_WhatANoticeTakenOnAGuessWentOutAsIsTheBotsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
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
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4300))
		return nil, wroteThenFailed(ctx, context.DeadlineExceeded)
	}
	long := strings.Repeat("A LONG NOTICE. ", telegramMessageLimit/10)

	err := b.sendResponse(context.Background(), replyTarget{chatID: customer.ID, businessConnectionID: "bc1", shared: true}, long)
	require.Error(t, err)
	require.Equal(t, int32(2), calls.Load(), "it went out in two parts")
	var left int64
	require.NoError(t, b.db.Unscoped().Model(&Message{}).Where("text LIKE ?", "A LONG NOTICE.%").Count(&left).Error)
	require.Zero(t, left, "the notice is taken on the guess")

	maybeRow(t, b, shopChat, uncertainReply, 1)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4400))
	assert.True(t, storedAnywhere(t, b, uncertainReply), "a deletion of the notice's first part is of the bot's own message")
}
