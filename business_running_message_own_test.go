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

// H-C2 batch G2 round 3, R3-2 (the scoped re-check's R2-N1): each message of
// a running Business reply is the bot's own (runningSentIDs) from the moment
// its send returns, not only once the part it belongs to is over; what the
// reply is filed with stays what noteSent recorded, each message once. Each
// test's uncertain reply (uncertainReply, maybeRow) answers message 1, so an
// unplaced deletion of any later message takes it.

// longReplyPart is one part of a reply, long enough to go out as two
// messages.
var longReplyPart = strings.Repeat("REPLY LONG PART. ", telegramMessageLimit/10)

// sendingTurn begins a turn in the shop's Business chat answering the
// customer's question 5, nothing sent yet, and where its reply goes.
func sendingTurn(t *testing.T, b *Bot) (*chatTurn, replyTarget) {
	t.Helper()
	joinedQuestion(t, b, shopChat, customer, 5, "When does order 78 ship?")
	req := turnRequest{ctx: context.Background(), chatID: customer.ID, businessConnectionID: "bc1", userID: customer.ID}
	turn, _, ok := b.beginTextTurn(req, b.newestAnswerableSeqInChat(shopChat))
	require.True(t, ok)
	b.snapshotForTurn(turn, b.getOrCreateChatMemory(shopChat))
	return turn, req.target()
}

// sendTwoMessages makes the mock send the first message as 2001 and the
// second as 2002, calling during, if given, as the second is sent; it
// returns the count of sends.
func sendTwoMessages(b *Bot, during func()) *atomic.Int32 {
	mock := b.tgBot.(*MockTelegramClient)
	installSends(mock, nil)
	calls := new(atomic.Int32)
	mock.SendMessageFunc = func(context.Context, *bot.SendMessageParams) (*models.Message, error) {
		if calls.Add(1) == 1 {
			return &models.Message{ID: 2001}, nil
		}
		if during != nil {
			during()
		}
		return &models.Message{ID: 2002}, nil
	}
	return calls
}

// The scoped re-check's P1 inverted (red at R3-1's commit): one part of a
// Business reply goes out as two messages (2001, 2002) through the real
// send path (sendReply, sendClaimed, deliverTurnText). While the second is
// being sent, a deletion of the first, on screen already, is handled: 2001
// is the bot's own by then, so it takes no uncertain reply. The reply itself
// still goes once it is filed, by 2001's tombstone (discardIfDeleted).
func TestBusiness_AnEarlierMessageOfALongPartIsTheBotsOwnWhileItsLaterOneIsSent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeRow(t, b, shopChat, uncertainReply, 1)
	turn, to := sendingTurn(t, b)
	var ownAtDeletion []int
	calls := sendTwoMessages(b, func() {
		ownAtDeletion = b.runningSentIDs(shopChat)
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2001))
	})

	got, err := b.sendReply(context.Background(), turn, to, longReplyPart, replyPart)
	require.NoError(t, err)
	b.recordDelivered(turn, shopChat)
	b.finishTurn(turn)
	waitAllIdle(t, b)

	require.Equal(t, int32(2), calls.Load(), "the part went out as two messages")
	assert.Equal(t, []int{2001, 2002}, got.ids)
	assert.Equal(t, []int{2001}, ownAtDeletion, "2001 is the bot's own as soon as its send returned")
	assert.True(t, storedAnywhere(t, b, uncertainReply), "the deletion of the bot's own 2001 takes no uncertain reply")
	assert.Contains(t, memoryIn(b, shopChat), uncertainReply)
	assert.False(t, storedAnywhere(t, b, strings.TrimSpace(longReplyPart)), "the reply goes once it is filed, by 2001's tombstone")
}

// The scoped re-check's P1c, a pin (passes at 759be1b): a one-message part
// (2001) through the same path; the deletion of 2001 is handled once
// sendReply returned, before the reply is filed: the uncertain reply stays.
func TestBusiness_OnceItsPartIsOverAMessageOfAReplyBeingWrittenIsTheBotsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeRow(t, b, shopChat, uncertainReply, 1)
	turn, to := sendingTurn(t, b)
	mock := b.tgBot.(*MockTelegramClient)
	installSends(mock, nil)
	mock.SendMessageFunc = func(context.Context, *bot.SendMessageParams) (*models.Message, error) {
		return &models.Message{ID: 2001}, nil
	}

	got, err := b.sendReply(context.Background(), turn, to, "REPLY: order 78 ships Tuesday.", replyPart)
	require.NoError(t, err)
	require.Equal(t, []int{2001}, got.ids)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2001))
	b.recordDelivered(turn, shopChat)
	b.finishTurn(turn)
	waitAllIdle(t, b)

	assert.True(t, storedAnywhere(t, b, uncertainReply), "2001 is the bot's own once its part is over: the uncertain reply stays")
	assert.Contains(t, memoryIn(b, shopChat), uncertainReply)
}

// What is filed stays what went out, each message once (R3-2): a part sent
// as two messages leaves the running turn's own messages 2001 and 2002, once
// each, and the reply is filed with them, once each.
func TestBusiness_AReplyInTwoMessagesIsFiledWithEachOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	turn, to := sendingTurn(t, b)
	calls := sendTwoMessages(b, nil)

	got, err := b.sendReply(context.Background(), turn, to, longReplyPart, replyPart)
	require.NoError(t, err)
	require.Equal(t, int32(2), calls.Load(), "the part went out as two messages")
	assert.Equal(t, []int{2001, 2002}, got.ids)
	assert.Equal(t, []int{2001, 2002}, b.runningSentIDs(shopChat), "the running turn's own messages, once each")
	b.recordDelivered(turn, shopChat)
	b.finishTurn(turn)
	waitAllIdle(t, b)

	row := rowByText(t, b, strings.TrimSpace(longReplyPart))
	require.NotZero(t, row.ID, "the reply is filed")
	assert.Equal(t, 2001, row.TelegramMessageID)
	assert.Equal(t, []int{2001, 2002}, row.TelegramMessageIDs, "filed with each message it went out as, once")
}

// threeMessagePart is one part of a reply, long enough to go out as three
// messages.
var threeMessagePart = strings.Repeat("REPLY LONG PART. ", telegramMessageLimit*5/34)

// F-C4 (G2 round 3, I-13.2): one part of a Business reply goes out as three
// messages (2001, 2002, 2003) through the same path. While the third is
// being sent, a deletion of the second, on screen already, is handled:
// every message of the part whose send returned is the bot's own by then,
// not the part's first alone, so it takes no uncertain reply.
func TestBusiness_TheSecondMessageOfAPartInThreeIsTheBotsOwnWhileTheThirdIsSent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeRow(t, b, shopChat, uncertainReply, 1)
	turn, to := sendingTurn(t, b)
	mock := b.tgBot.(*MockTelegramClient)
	installSends(mock, nil)
	var calls atomic.Int32
	var ownAtDeletion []int
	mock.SendMessageFunc = func(context.Context, *bot.SendMessageParams) (*models.Message, error) {
		n := calls.Add(1)
		if n == 3 {
			ownAtDeletion = b.runningSentIDs(shopChat)
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2002))
		}
		return &models.Message{ID: 2000 + int(n)}, nil
	}

	got, err := b.sendReply(context.Background(), turn, to, threeMessagePart, replyPart)
	require.NoError(t, err)
	b.recordDelivered(turn, shopChat)
	b.finishTurn(turn)
	waitAllIdle(t, b)

	require.Equal(t, int32(3), calls.Load(), "the part went out as three messages")
	assert.Equal(t, []int{2001, 2002, 2003}, got.ids)
	assert.Equal(t, []int{2001, 2002}, ownAtDeletion, "2001 and 2002 are the bot's own as soon as their sends returned")
	assert.True(t, storedAnywhere(t, b, uncertainReply), "the deletion of the bot's own 2002 takes no uncertain reply")
	assert.Contains(t, memoryIn(b, shopChat), uncertainReply)
}
