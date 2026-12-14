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
)

// H-C2 batch G2 round 3, R3-3: pins (each passes at 759be1b) for what the
// scoped re-check found no test held. The uncertain reply (uncertainReply,
// maybeRow) answers message 1, so an unplaced deletion of any later message
// takes it.

// R2-N2: a reply being written that has gone out as 2001 and 2002 (its
// part over), all of it the bot's own (runningSentIDs): a deletion of its
// later message, 2002, takes no uncertain reply. The reply itself still goes
// once it is filed, by 2002's tombstone.
func TestBusiness_ADeletionOfTheLaterMessageOfAReplyBeingWrittenTakesNoUncertainReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const reply = "REPLY: order 78 ships Tuesday, in two messages"
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeRow(t, b, shopChat, uncertainReply, 1)
	turn := runningBusinessTurn(t, b, reply, 2001, 2002)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2002))
	assert.True(t, storedAnywhere(t, b, uncertainReply), "2002 is the bot's own: the uncertain reply stays")
	assert.Contains(t, memoryIn(b, shopChat), uncertainReply)

	b.recordDelivered(turn, shopChat)
	b.finishTurn(turn)
	waitAllIdle(t, b)
	assert.False(t, storedAnywhere(t, b, reply), "the reply goes once it is filed, by 2002's tombstone")
	assert.True(t, storedAnywhere(t, b, uncertainReply))
}

// R2-N6 (on the scoped re-check's P2): a Business notice in two messages
// (4400, 4401), the first deleted while the second is sent, before the
// notice's row records either: once its row records them (recordSentIDs),
// the deletion's tombstone takes it for good (discardIfDeleted).
func TestBusiness_ANoticeWhoseMessageIsDeletedWhileItIsSentGoesForGood(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const prefix = "TWO-PART NOTICE. "
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	mock := b.tgBot.(*MockTelegramClient)
	installSends(mock, nil)
	var calls atomic.Int32
	mock.SendMessageFunc = func(context.Context, *bot.SendMessageParams) (*models.Message, error) {
		if calls.Add(1) == 1 {
			return &models.Message{ID: 4400}, nil
		}
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4400))
		return &models.Message{ID: 4401}, nil
	}

	err := b.sendResponse(context.Background(), replyTarget{chatID: customer.ID, businessConnectionID: "bc1", shared: true},
		strings.Repeat(prefix, telegramMessageLimit/10))
	require.NoError(t, err)
	waitAllIdle(t, b)

	require.Equal(t, int32(2), calls.Load(), "the notice went out as two messages")
	var left int64
	require.NoError(t, b.db.Unscoped().Model(&Message{}).Where("text LIKE ?", prefix+"%").Count(&left).Error)
	assert.Zero(t, left, "the notice goes for good, by 4400's tombstone")
}
