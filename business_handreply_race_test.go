package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// T3 (scoped r3 F1, concern 8): a deletion of the business owner's hand
// reply that lands while the messages it answered are being marked stood
// down (markStoodDown, outside the memory lock) looks for them before they
// are marked. Once marked, the hand reply is checked again, by its
// tombstone and by its row, and what it answered is restored (D5) if it is
// gone. A gorm hook on the mark's write, registered before the default
// transaction begins, lands the deletion in that window.

// stoodDownWrite reports whether db is markStoodDown's write for hand reply
// id.
func stoodDownWrite(db *gorm.DB, id int) bool {
	if db.Statement.Table != "messages" {
		return false
	}
	set, ok := db.Statement.Dest.(map[string]any)
	if !ok {
		return false
	}
	v, ok := set["stood_down_by"]
	return ok && fmt.Sprint(v) == strconv.Itoa(id)
}

// deleteDuringStandDownMark has the deletion of hand reply id handled as its
// stand-down is first written, and, with expire, its tombstone expire right
// after: only the hand reply's row then tells it is gone. It reports
// whether the deletion ran.
func deleteDuringStandDownMark(t *testing.T, b *Bot, id int, expire bool) *atomic.Bool {
	t.Helper()
	var fired atomic.Bool
	name := fmt.Sprintf("t3:delete_mid_mark_%d", id)
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(db *gorm.DB) {
		if stoodDownWrite(db, id) && fired.CompareAndSwap(false, true) {
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, id))
			if expire {
				b.clock.(*MockClock).Advance(tombstoneTTL + time.Second)
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
	return &fired
}

// The join side (TestR3S_ALateQuestionMarkedAsItsHandReplyIsDeleted): a
// question handled after the hand reply that answered it is refused at its
// join and marked stood down by that reply; the reply's deletion lands
// between the refusal and the mark. The question is answered, once.
func TestHandReply_ALateQuestionMarkedAsItsReplyIsDeleted(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, expire := range []bool{false, true} {
		t.Run(fmt.Sprintf("tombstone expired %v", expire), func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			b, tg := historyTestBot(t, stub)
			b.config.DebounceMs = int(bufferOnly / time.Millisecond)
			b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))
			fired := deleteDuringStandDownMark(t, b, 81, expire)

			b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
			require.True(t, fired.Load(), "the deletion ran between the refusal and its mark")
			assert.Zero(t, storedRow(t, b, customer.ID, "CUSTOMER: price?").StoodDownBy, "no message stands down by a deleted hand reply")
			settle(t, b)

			require.Len(t, stub.requestBetas(), 1, "D5: the question is answered once its hand reply is deleted")
			assert.Equal(t, "CUSTOMER: price?", lastText(t, stub, 0))
			assert.Len(t, tg.sent(), 1, "once")
		})
	}
}

// The ownerAnswered side: the question is in memory when the hand reply
// stands it down; the reply's deletion lands while the stand-down is marked
// on its row, and its tombstone expires before the check after the mark.
// The row is not left standing down by the deleted reply, and the question
// is answered, once.
func TestHandReply_ItsDeletionDuringTheStandDownsMark(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	fired := deleteDuringStandDownMark(t, b, 81, true)

	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))
	require.True(t, fired.Load(), "the deletion ran during the mark")
	row := storedRow(t, b, customer.ID, "CUSTOMER: price?")
	assert.Zero(t, row.StoodDownBy, "no row stands down by the deleted reply")
	assert.Nil(t, row.AnsweredOn, "it waits for its answer")
	settle(t, b)

	require.Len(t, stub.requestBetas(), 1)
	assert.Equal(t, "CUSTOMER: price?", lastText(t, stub, 0))
	assert.Len(t, tg.sent(), 1)
}

// T6 (blind r3 F3 inverted, TestProbeB3_HandReplyDeletionAnswersThroughUnverifiedConnection):
// after a restart, the shop is no longer allowlisted and its connection
// cannot be looked up. The deletion of the owner's hand reply still restores
// what it answered, in its row and in memory, but asks the model and sends
// nothing through a connection the bot cannot tell it serves. The next turn
// once it is served again answers the question with its own.
func TestHandReply_ItsDeletionAnswersNothingThroughAnUnverifiedConnection(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	_ = captureErrors(t)
	logged := captureInfo(t)
	mock := b.tgBot.(*MockTelegramClient)
	served := mock.GetBusinessConnectionFunc
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))
	require.False(t, b.hasPendingIntake(shopChat), "stood down")
	waitAllIdle(t, b)

	b.businessConnsMu.Lock() // a restart: nothing of the connection is known
	b.businessConns = map[string]businessConn{}
	b.businessConnsMu.Unlock()
	dropMemory(b, shopChat)
	allowed := b.config.Business.AllowedConnectionUsers
	b.config.Business.AllowedConnectionUsers = nil
	mock.GetBusinessConnectionFunc = func(context.Context, *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		return nil, errors.New("telegram: 502 bad gateway")
	}

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 81))
	settle(t, b)
	assert.Empty(t, stub.requestBetas(), "no model call for an unverified connection")
	assert.Empty(t, tg.sent(), "and nothing sent through it")
	row := storedRow(t, b, customer.ID, "CUSTOMER: price?")
	assert.Zero(t, row.StoodDownBy, "the question is restored all the same")
	assert.Nil(t, row.AnsweredOn)
	assert.Contains(t, logged.String(), "bc1")

	b.config.Business.AllowedConnectionUsers = allowed // served again
	mock.GetBusinessConnectionFunc = served
	b.handleUpdate(context.Background(), nil, businessText("bc1", 90, customer, "CUSTOMER: hello?"))
	settle(t, b)
	require.Len(t, stub.requestBetas(), 1)
	assert.Contains(t, string(stub.body(t, 0)), "CUSTOMER: price?", "the next turn reads the restored question")
	assert.Equal(t, "CUSTOMER: hello?", lastText(t, stub, 0))
}

// T10: two restores of one deleted hand reply that overlap (the deletion's
// own, and the check after a stand-down's mark) both read a question it
// answered before either takes it back. Only the one whose write takes it
// back rejoins it: the question is answered once (I3).
func TestHandReply_TwoRestoresOfOneReplyAnswerOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?")) // late: refused, stands down
	require.Equal(t, 81, storedRow(t, b, customer.ID, "CUSTOMER: price?").StoodDownBy)
	b.config.DebounceMs = 0

	var fired atomic.Bool
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("t10:second_restore", func(db *gorm.DB) {
		set, ok := db.Statement.Dest.(map[string]any)
		if _, resets := set["answered_on"]; ok && resets && fmt.Sprint(set["stood_down_by"]) == "0" && fired.CompareAndSwap(false, true) {
			b.handRepliesDeleted(context.Background(), shopChat, []int{81}, true) // the other restore, first to write
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("t10:second_restore") })

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 81))
	waitAllIdle(t, b)

	require.True(t, fired.Load(), "the two restores overlapped")
	assert.Len(t, stub.requestBetas(), 1, "answered once")
	assert.Len(t, tg.sent(), 1)
	assert.Equal(t, []string{"CUSTOMER: price?", "Open the Farm tab."}, memoryIn(b, shopChat))
}

// unverifiedDuringStandDownMark has the deletion of hand reply id handled
// as its stand-down is first written, once the bot can no longer tell it
// serves the connection: it knows nothing of it (a restart), its user left
// the allowlist, and its lookup fails.
func unverifiedDuringStandDownMark(t *testing.T, b *Bot, id int) *atomic.Bool {
	t.Helper()
	var fired atomic.Bool
	mock := b.tgBot.(*MockTelegramClient)
	name := fmt.Sprintf("v9:unverified_mid_mark_%d", id)
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(db *gorm.DB) {
		if stoodDownWrite(db, id) && fired.CompareAndSwap(false, true) {
			b.businessConnsMu.Lock()
			b.businessConns = map[string]businessConn{}
			b.businessConnsMu.Unlock()
			b.config.Business.AllowedConnectionUsers = nil
			mock.GetBusinessConnectionFunc = func(context.Context, *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
				return nil, errors.New("telegram: 502 bad gateway")
			}
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, id))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
	return &fired
}

// Scoped r4 R4S-4 (T6 on the join side's check again): a question handled
// after the hand reply that answered it is refused at its join, and the
// reply's deletion lands, through a connection the bot can no longer tell
// it serves, before the refusal's mark. The check after the mark restores
// the question, but answers nothing through that connection.
func TestHandReply_TheJoinsCheckAgainAnswersNothingThroughAnUnverifiedConnection(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	_ = captureErrors(t)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))
	fired := unverifiedDuringStandDownMark(t, b, 81)

	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	require.True(t, fired.Load(), "the deletion ran between the refusal and its mark")
	settle(t, b)

	assert.Empty(t, stub.requestBetas(), "no model call for an unverified connection")
	assert.Empty(t, tg.sent())
	row := storedRow(t, b, customer.ID, "CUSTOMER: price?")
	assert.Zero(t, row.StoodDownBy, "the question is restored all the same")
	assert.Contains(t, memoryIn(b, shopChat), "CUSTOMER: price?")
}

// Scoped r4 R4S-5: a question a restore joined is on record once the
// restore is done, though no turn ran for it (an unverified connection):
// a media turn whose ticket came after it does not wait for it, and
// answers it with its own message.
func TestHandReply_ARestoredQuestionHoldsUpNoMediaTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	stub.numberFiles = true
	b, _ := historyTestBot(t, stub)
	_ = captureErrors(t)
	mock := b.tgBot.(*MockTelegramClient)
	served, allowed := mock.GetBusinessConnectionFunc, b.config.Business.AllowedConnectionUsers
	serveTelegramFiles(t, mock, nil)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))
	fired := unverifiedDuringStandDownMark(t, b, 81)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	require.True(t, fired.Load())
	require.Contains(t, memoryIn(b, shopChat), "CUSTOMER: price?", "restored, unanswered")

	b.config.Business.AllowedConnectionUsers = allowed // served again
	mock.GetBusinessConnectionFunc = served
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 90,
			Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
			Caption: "PHOTO: here it is", Photo: []models.PhotoSize{{FileID: "p90", Width: 1, Height: 1}}}})
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, 5*time.Millisecond,
		"the photo's turn does not wait for the restored question")
	<-done
	waitAllIdle(t, b)
	assert.Contains(t, string(stub.body(t, 0)), "CUSTOMER: price?", "it reads the restored question")
}
