package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// H8 (prefill-review-r4.md (h)): a turn's reply row, and an album's first
// row, are written outside the bot-wide locks. fileReply decides the
// reply's stamp and slot under the memory lock, writes the row once it is
// released, and files it under the lock again, where a clear that landed
// between wins as if it had landed first.

// slowStore slows each INSERT into messages of a row with text by d, in a
// gorm callback before its transaction (no connection held while it waits).
func slowStore(t *testing.T, db *gorm.DB, text string, d time.Duration) {
	t.Helper()
	name := "test:slow_" + text
	require.NoError(t, db.Callback().Create().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if m, ok := tx.Statement.Dest.(*Message); ok && m.Text == text {
			time.Sleep(d)
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Create().Remove(name) })
}

// failStore fails each INSERT into messages of a row with text while armed.
func failStore(t *testing.T, db *gorm.DB, text string) *atomic.Bool {
	t.Helper()
	arm := new(atomic.Bool)
	arm.Store(true)
	name := "test:fail_" + text
	require.NoError(t, db.Callback().Create().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if m, ok := tx.Statement.Dest.(*Message); ok && m.Text == text && arm.Load() {
			_ = tx.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Create().Remove(name) })
	return arm
}

// lockFree reports whether chatMemoriesMu can be taken for reading within
// d.
func lockFree(b *Bot, d time.Duration) bool {
	got := make(chan struct{})
	go func() {
		b.chatMemoriesMu.RLock()
		_ = len(b.chatMemories) // a reader's look
		b.chatMemoriesMu.RUnlock()
		close(got)
	}()
	select {
	case <-got:
		return true
	case <-time.After(d):
		return false
	}
}

// filingTurn is a turn of chat that read its memory, ready to file.
func filingTurn(t *testing.T, b *Bot, k convKey) *chatTurn {
	t.Helper()
	turn, _, ok := b.beginTextTurn(textReq(k.chatID).to(replyTarget{chatID: k.chatID, businessConnectionID: k.businessConnectionID}),
		b.newestAnswerableSeqInChat(k))
	require.True(t, ok)
	b.snapshotForTurn(turn, b.getOrCreateChatMemory(k))
	return turn
}

// atFileWrite runs hook at turn's filing, between its decision and its row's
// write (beforeFileWrite).
func atFileWrite(b *Bot, hook func(*chatTurn)) {
	b.beforeFileWrite.Store(&hook)
}

func TestFileReply_ASlowRowHoldsNoMemoryLock(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	slowStore(t, b.db, "SLOW-REPLY", 400*time.Millisecond)
	storeUserText(t, b, 7001, "question")
	turn := filingTurn(t, b, chatKey(7001))
	defer b.finishTurn(turn)
	filed := make(chan error, 1)
	go func() {
		_, err := b.recordTurnReply(turn, chatKey(7001), "SLOW-REPLY")
		filed <- err
	}()
	time.Sleep(50 * time.Millisecond) // into the slow INSERT
	assert.True(t, lockFree(b, 100*time.Millisecond), "a reader takes the memory lock while the reply's row is written")
	require.NoError(t, <-filed)
	assert.Equal(t, []string{"question", "SLOW-REPLY"}, memoryTexts(b, 7001))
}

// A whole clear landing between the decision and the write wins: the reply
// is filed nowhere, its row gone, nothing it answers marked answered.
func TestFileReply_AWholeClearBetweenTheDecisionAndTheWriteWins(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	q := storeUserText(t, b, 7002, "question")
	turn := filingTurn(t, b, chatKey(7002))
	defer b.finishTurn(turn)
	atFileWrite(b, func(*chatTurn) {
		_, _, err := b.clearChat(context.Background(), false, chatKey(7002), clearMark{})
		require.NoError(t, err)
	})
	_, err := b.recordTurnReply(turn, chatKey(7002), "REPLY-AFTER-CLEAR")
	assert.ErrorIs(t, err, errStaleReply)
	assert.False(t, storedAnywhere(t, b, "REPLY-AFTER-CLEAR"), "no row survives the clear")
	assert.Empty(t, memoryTexts(b, 7002))
	var stored Message
	require.NoError(t, b.db.Unscoped().First(&stored, q.ID).Error)
	assert.Nil(t, stored.AnsweredOn, "nothing marked answered")
}

// A clear of the whole conversation sent in it, landing between, which
// leaves a message sent after it that the turn also read: the committed
// turn's reply is filed nowhere (D7), its row gone, and what it answers
// counts as answered.
func TestFileReply_AnInPlaceClearBetweenFilesTheReplyNowhere(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	k := chatKey(7003)
	b.getOrCreateChatMemory(k)
	join := func(user int64, tgID int, text string) Message {
		m := b.createMessage(k, user, "someone", "user", text, true)
		m.TelegramMessageID = tgID
		require.NoError(t, b.storeMessage(&m))
		held, ok := b.joinConversation(m)
		require.True(t, ok)
		return held
	}
	join(555, 10, "sent before the clear")
	after := join(556, 25, "sent after the clear")
	turn := filingTurn(t, b, k)
	defer b.finishTurn(turn)
	atFileWrite(b, func(*chatTurn) {
		_, _, err := b.clearChat(context.Background(), false, k, clearMark{msgID: 20})
		require.NoError(t, err)
	})
	reply, err := b.recordTurnReply(turn, k, "REPLY-OF-CLEARED")
	require.NoError(t, err)
	assert.Zero(t, reply.ID, "filed nowhere")
	assert.False(t, storedAnywhere(t, b, "REPLY-OF-CLEARED"), "its row is gone")
	assert.Equal(t, []string{"sent after the clear"}, memoryTexts(b, 7003))
	assert.NotNil(t, answeredOn(t, b, after.ID), "what it answers counts as answered")
}

// A clear of one sender's own messages landing between, while the turn
// answers another's too: its reply is filed aside, out of memory, and the
// other's message is answered.
func TestFileReply_ASendersClearBetweenFilesTheReplyAside(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	k := chatKey(groupChatID)
	alice := &models.User{ID: 8101, Username: "alice"}
	bob := &models.User{ID: 8102, Username: "bob"}
	storeTextIn(t, b, k, alice, "alice asks")
	bobs := storeTextIn(t, b, k, bob, "bob asks")
	turn := filingTurn(t, b, k)
	defer b.finishTurn(turn)
	atFileWrite(b, func(*chatTurn) {
		_, _, err := b.clearUserMessages(context.Background(), false, userClear{userID: alice.ID, conv: &k})
		require.NoError(t, err)
	})
	reply, err := b.recordTurnReply(turn, k, "REPLY-READ-ALICE")
	require.NoError(t, err)
	require.NotZero(t, reply.ID)
	var aside bool
	require.NoError(t, b.db.Model(&Message{}).Select("aside").Where("id = ?", reply.ID).Scan(&aside).Error)
	assert.True(t, aside, "stored aside")
	assert.Equal(t, []string{"bob asks"}, memoryIn(b, k), "the reply is out of memory")
	assert.NotNil(t, answeredOn(t, b, bobs.ID), "bob's message is answered")
}

// A clear of the only sender's messages landing between stops the turn:
// as if it had landed first, nothing is filed.
func TestFileReply_ASendersClearOfAllItAnswersBetweenFilesNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	k := chatKey(groupChatID)
	alice := &models.User{ID: 8101, Username: "alice"}
	storeTextIn(t, b, k, alice, "alice asks")
	turn := filingTurn(t, b, k)
	defer b.finishTurn(turn)
	atFileWrite(b, func(*chatTurn) {
		_, _, err := b.clearUserMessages(context.Background(), false, userClear{userID: alice.ID, conv: &k})
		require.NoError(t, err)
	})
	_, err := b.recordTurnReply(turn, k, "REPLY-ONLY-ALICE")
	assert.ErrorIs(t, err, errStaleReply)
	assert.False(t, storedAnywhere(t, b, "REPLY-ONLY-ALICE"))
	assert.Empty(t, memoryIn(b, k))
}

// A message that joins between the decision and the write is stamped after
// the reply, so a reload keeps memory's order: the request still ends with
// the user's message (I1).
func TestFileReply_AJoinBetweenSortsAfterTheReplyOnReload(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	b.clock.(*MockClock).Set(time.Now().Add(time.Hour)) // the stamps run on the mock: equal, unless reserved
	storeUserText(t, b, 7004, "question")
	turn := filingTurn(t, b, chatKey(7004))
	defer b.finishTurn(turn)
	atFileWrite(b, func(*chatTurn) { storeUserText(t, b, 7004, "joined meanwhile") })
	_, err := b.recordTurnReply(turn, chatKey(7004), "the reply")
	require.NoError(t, err)
	want := []string{"question", "the reply", "joined meanwhile"}
	assert.Equal(t, want, memoryTexts(b, 7004))
	dropChatMemory(b, 7004)
	assert.Equal(t, want, memoryTexts(b, 7004), "a reload keeps the order")
}

// A crash between the decision and the write (a panic there), or a write
// that fails, leaves nothing filed, nothing reserved and nothing marked:
// the question stays unanswered, and the next turn answers it, once.
func TestFileReply_ACrashOrFailedWriteBetweenLeavesNothingHalfFiled(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, how := range []string{"panic", "failed write"} {
		t.Run(how, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureInfo(t)
			_ = captureErrors(t)
			q := storeUserText(t, b, 7005, "question")
			turn := filingTurn(t, b, chatKey(7005))
			var err error
			switch how {
			case "panic":
				atFileWrite(b, func(*chatTurn) { panic("crash between the decision and the write") })
				func() {
					defer func() { _ = recover() }()
					_, err = b.recordTurnReply(turn, chatKey(7005), "LOST-REPLY")
				}()
				b.beforeFileWrite.Store(nil)
			default:
				arm := failStore(t, b.db, "LOST-REPLY")
				_, err = b.recordTurnReply(turn, chatKey(7005), "LOST-REPLY")
				require.Error(t, err)
				arm.Store(false)
			}
			_ = err
			b.finishTurn(turn)
			mem := b.getOrCreateChatMemory(chatKey(7005))
			b.chatMemoriesMu.RLock()
			assert.Zero(t, mem.filings, "nothing reserved")
			answered := mem.answeredThrough.Load()
			b.chatMemoriesMu.RUnlock()
			assert.Less(t, answered, q.Seq, "the question is still unanswered")
			assert.False(t, storedAnywhere(t, b, "LOST-REPLY"))
			assert.Nil(t, answeredOn(t, b, q.ID))
			assert.Equal(t, []string{"question"}, memoryTexts(b, 7005))

			dropChatMemory(b, 7005) // as after a restart
			assert.Equal(t, []string{"question"}, memoryTexts(b, 7005))
			answerInTurn(t, b, 7005, "the answer")
			assert.Equal(t, []string{"question", "the answer"}, memoryTexts(b, 7005), "answered once")
			var replies int64
			require.NoError(t, b.db.Model(&Message{}).Where("chat_id = ? AND is_user = ?", 7005, false).Count(&replies).Error)
			assert.EqualValues(t, 1, replies)
		})
	}
}
