package main

import (
	"context"
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// User decision D7 (blind r5 #1, scoped r5 F2): a clear sent in its
// conversation takes the bot's replies to what it cleared. A reply goes with
// the clear when every message it answered was cleared, by the newest
// message its turn answered, however late the reply went out; a reply to a
// message sent after the clear stays.

// answeredAs files reply as the answer of a turn that read from's private
// chat, sent as the Telegram messages ids.
func answeredAs(t *testing.T, b *Bot, from *models.User, reply string, ids ...int) {
	t.Helper()
	turn, _ := readingTurn(t, b, from)
	for _, id := range ids {
		b.noteSent(turn, delivered{ids: []int{id}})
	}
	_, err := b.recordTurnReply(turn, chatKey(from.ID), reply)
	require.NoError(t, err)
	b.finishTurn(turn)
}

// Blind r5 P1 inverted (TestProbeB5_ReplyStraddlingAClearHardSurvivesIt):
// the bot's reply to the question 100 went out as 101 and 103, around the
// user's /clear_hard (102), which is handled once the reply was filed. The
// reply echoes the question the clear deletes: it goes for good with it,
// from the database and from memory.
func TestClear_AReplyStraddlingALateClearHardGoesWithIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	k := chatKey(customer.ID)
	joinedQuestion(t, b, k, customer, 100, "SECRET-Q100: my card is 4111")
	answeredAs(t, b, customer, "REPLY-ECHO: your card 4111 is noted", 101, 103)

	b.handleUpdate(context.Background(), nil, privateCommand(customer, 102, "/clear_hard"))
	waitAllIdle(t, b)

	assert.False(t, storedAnywhere(t, b, "SECRET-Q100: my card is 4111"), "the question goes for good")
	assert.False(t, storedAnywhere(t, b, "REPLY-ECHO: your card 4111 is noted"), "and so does the reply to it")
	assert.NotContains(t, memoryIn(b, k), "REPLY-ECHO: your card 4111 is noted", "in memory too")
}

// Blind r5 P2 inverted (TestProbeB5_ReplyToAClearedQuestionComesBackOnReload):
// a reply sent whole (sendTurnReply) goes out as 102, after
// the user's /clear_hard (101), which is handled after it: the reply to the
// question the clear deletes goes for good with it, and a reload does not
// bring it back.
func TestClear_AReplyToAClearedQuestionDoesNotComeBackOnReload(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	k := chatKey(customer.ID)
	joinedQuestion(t, b, k, customer, 100, "SECRET-Q100b: my address is 1 Main St")
	sendsAs(b.tgBot.(*MockTelegramClient), 102)
	turn, req := readingTurn(t, b, customer)
	require.NoError(t, b.sendTurnReply(context.Background(), turn, req.target(), "REPLY-ECHO-B: 1 Main St, got it"))
	b.finishTurn(turn)

	b.handleUpdate(context.Background(), nil, privateCommand(customer, 101, "/clear_hard"))
	waitAllIdle(t, b)

	assert.False(t, storedAnywhere(t, b, "SECRET-Q100b: my address is 1 Main St"))
	assert.False(t, storedAnywhere(t, b, "REPLY-ECHO-B: 1 Main St, got it"), "the reply goes for good")
	assert.NotContains(t, memoryIn(b, k), "REPLY-ECHO-B: 1 Main St, got it")
	dropMemory(b, k) // a restart
	assert.NotContains(t, memoryIn(b, k), "REPLY-ECHO-B: 1 Main St, got it", "a reload does not bring it back")
}

// Scoped r5 R5S-1 inverted (concern 1): the bot's reply to Q8 went out as
// 11, after the user's /clear_hard (10), and was filed before the clear was
// handled: the clear takes the reply with the question, and the next
// request does not read it.
func TestClear_ALateClearHardTakesTheReplyToTheQuestionItDeletes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream(), evStream(evTextBlock(0, "R15: the answer to Q15"), evMessageEnd("end_turn")))
	b, _ := historyTestBot(t, stub)
	next := numberSends(b.tgBot.(*MockTelegramClient))
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	k := chatKey(customer.ID)

	next.Store(10) // the reply goes out as 11
	b.handleUpdate(context.Background(), nil, directText(8, customer, "Q8: SECRET-8 before the clear"))
	waitAllIdle(t, b)
	require.True(t, liveRow(t, b, "Open the Farm tab."))
	next.Store(12)
	b.handleUpdate(context.Background(), nil, privateCommand(customer, 10, "/clear_hard"))
	waitAllIdle(t, b)

	assert.False(t, storedAnywhere(t, b, "Q8: SECRET-8 before the clear"))
	assert.False(t, storedAnywhere(t, b, "Open the Farm tab."), "the reply to Q8 goes for good, though it went out after the clear")
	assert.Empty(t, memoryIn(b, k))

	next.Store(14)
	b.handleUpdate(context.Background(), nil, directText(15, customer, "Q15: after the clear"))
	waitAllIdle(t, b)
	last := len(stub.requestBetas()) - 1
	require.Equal(t, "Q15: after the clear", lastText(t, stub, last))
	assert.NotContains(t, string(stub.body(t, last)), "Open the Farm tab.", "the next request does not read it")
	assert.Equal(t, []string{"Q15: after the clear", "R15: the answer to Q15"}, memoryIn(b, k))
}

// D7: a late /clear_hard (103) takes the reply to the question sent before
// it (100), though that reply went out after it (104), and keeps the reply
// to the question sent after it (105), in the database, in memory and on a
// reload.
func TestClear_ALateClearKeepsTheReplyToAMessageSentAfterIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	k := chatKey(customer.ID)
	joinedQuestion(t, b, k, customer, 100, "Q100: before the clear")
	answeredAs(t, b, customer, "R1: the answer to Q100", 104)
	joinedQuestion(t, b, k, customer, 105, "Q105: after the clear")
	answeredAs(t, b, customer, "R2: the answer to Q105", 106)

	b.handleUpdate(context.Background(), nil, privateCommand(customer, 103, "/clear_hard"))
	waitAllIdle(t, b)

	want := []string{"Q105: after the clear", "R2: the answer to Q105"}
	assert.Equal(t, want, memoryIn(b, k))
	assert.True(t, liveRow(t, b, "R2: the answer to Q105"), "the reply to the later question stays")
	assert.False(t, storedAnywhere(t, b, "R1: the answer to Q100"), "the reply to the cleared question goes")
	dropMemory(b, k)
	assert.Equal(t, want, memoryIn(b, k), "a reload agrees")
}

// D7: one reply answers the question sent before a late /clear (100) and
// the question sent after it (105). It stays, in the database and in
// memory: it is the answer to the later question, which the clear keeps,
// and D7 takes a reply only when every message it answered was cleared (the
// newest it answered, 105, came after the clear). Taking it would leave the
// later question in the conversation with no answer after it, and the next
// turn would read it as unanswered.
func TestClear_ALateClearKeepsAReplyThatAlsoAnswersALaterMessage(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	k := chatKey(customer.ID)
	joinedQuestion(t, b, k, customer, 100, "Q100: before the clear")
	joinedQuestion(t, b, k, customer, 105, "Q105: after the clear")
	answeredAs(t, b, customer, "R: the answer to both", 106)

	b.handleUpdate(context.Background(), nil, privateCommand(customer, 103, "/clear"))
	waitAllIdle(t, b)

	want := []string{"Q105: after the clear", "R: the answer to both"}
	assert.Equal(t, want, memoryIn(b, k))
	assert.True(t, liveRow(t, b, "R: the answer to both"))
	assert.False(t, liveRow(t, b, "Q100: before the clear"))
	dropMemory(b, k)
	assert.Equal(t, want, memoryIn(b, k), "a reload agrees")
}

// D7: a question sent before a late /clear (100) is handled after a later
// one (105) was answered, and gets a reply of its own, which goes out after
// the clear (107): that reply answers only the cleared question (the later
// one was answered before), so the clear takes it, and keeps the later
// question's reply.
func TestClear_ALateClearTakesTheReplyToAQuestionHandledLate(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	k := chatKey(customer.ID)
	joinedQuestion(t, b, k, customer, 105, "Q105: after the clear")
	answeredAs(t, b, customer, "R1: the answer to Q105", 106)
	joinedQuestion(t, b, k, customer, 100, "Q100: before the clear, handled late")
	answeredAs(t, b, customer, "R2: the answer to Q100", 107)

	b.handleUpdate(context.Background(), nil, privateCommand(customer, 103, "/clear_hard"))
	waitAllIdle(t, b)

	assert.Equal(t, []string{"Q105: after the clear", "R1: the answer to Q105"}, memoryIn(b, k))
	assert.False(t, storedAnywhere(t, b, "R2: the answer to Q100"), "the reply to the cleared question goes")
	assert.True(t, liveRow(t, b, "R1: the answer to Q105"))
}

// D7: the rows a clear deletes in the database are the messages it takes
// out of memory, the bot's replies included: a reply by the newest message
// it answered (not below the clear: it stays), or, with none recorded (0 or
// NULL), by the lowest message it went out as; a user's row by its newest
// message, whatever else it carries; a row that knows no message of its own
// by the cutoff alone.
func TestClearReach_TheBotsRepliesGoByWhatTheyAnswered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	k := chatKey(8403)
	rows := map[string]Message{}
	for name, r := range map[string]struct {
		user    bool
		answers int
		id      int
		ids     []int
	}{
		"answered before, sent after":         {answers: 9, id: 11, ids: []int{11}},
		"answered before, sent around":        {answers: 8, id: 9, ids: []int{9, 11}},
		"answered after":                      {answers: 11, id: 12, ids: []int{12}},
		"answered the clear's own message":    {answers: 10, id: 12, ids: []int{12}},
		"sent before":                         {id: 9, ids: []int{9}},
		"sent after":                          {id: 11, ids: []int{11}},
		"sent around":                         {id: 9, ids: []int{9, 11}},
		"sent around, its first not recorded": {ids: []int{12, 8}},
		"sent after, one id unknown":          {ids: []int{0, 11}},
		"no message":                          {},
		"a user's, answers ignored":           {user: true, answers: 5, id: 11},
		"a user's before, answers ignored":    {user: true, answers: 50, id: 9},
	} {
		m := b.createMessage(k, 0, "", "assistant", name, false)
		if r.user {
			m = b.createMessage(k, 8403, "reach", "user", name, true)
		}
		m.AnswersTelegramID, m.TelegramMessageID, m.TelegramMessageIDs = r.answers, r.id, r.ids
		require.NoError(t, b.storeMessage(&m))
		rows[name] = m
	}
	for name, ids := range map[string][]int{"NULL answers, sent before": {9}, "NULL answers, sent after": {11}} {
		m := b.createMessage(k, 0, "", "assistant", name, false)
		m.TelegramMessageID, m.TelegramMessageIDs = ids[0], ids
		require.NoError(t, b.storeMessage(&m))
		require.NoError(t, b.db.Exec("UPDATE messages SET answers_telegram_id = NULL WHERE id = ?", m.ID).Error)
		rows[name] = m
	}

	reach := clearReach{through: 1 << 30, msgID: 10}
	scope, args := b.convScope(k)
	require.NoError(t, reach.rows(b.db.Where(scope, args...)).Delete(&Message{}).Error)

	want := map[string]bool{
		"answered before, sent after": true, "answered before, sent around": true, "sent before": true,
		"sent around": true, "sent around, its first not recorded": true, "no message": true,
		"a user's before, answers ignored": true, "NULL answers, sent before": true,
	}
	for name, row := range rows {
		assert.Equal(t, want[name], !liveRow(t, b, name), "%s: deleted", name)
		assert.Equal(t, want[name], reach.reaches(row), "%s: reached in memory as in the database", name)
	}
}

// D7: a reply records the newest message its turn answered: the newest of
// the questions it answers, by Telegram's order, whatever order they were
// handled in, not one answered before it; a media turn's own message,
// though the window no longer holds it; on its row as on its copy in
// memory.
func TestReply_ARecordsTheNewestMessageItAnswered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	k := chatKey(customer.ID)
	joinedQuestion(t, b, k, customer, 20, "Q20")
	joinedQuestion(t, b, k, customer, 22, "Q22")
	answeredAs(t, b, customer, "R1: to both", 23)
	joinedQuestion(t, b, k, customer, 21, "Q21: sent before R1, handled after it")
	answeredAs(t, b, customer, "R2: to Q21", 24)

	r1, r2 := rowByText(t, b, "R1: to both"), rowByText(t, b, "R2: to Q21")
	assert.Equal(t, 22, r1.AnswersTelegramID, "the newest of the questions it answers")
	assert.Equal(t, 21, r2.AnswersTelegramID, "not one a reply answered before it")
	for _, row := range []Message{r1, r2} {
		held := memoryCopy(t, b, customer.ID, row.ID)
		require.Len(t, held, 1)
		assert.Equal(t, row.AnswersTelegramID, held[0].AnswersTelegramID, "its copy in memory records it too")
	}

	other := &models.User{ID: 8002, Username: "other"}
	joinedQuestion(t, b, chatKey(other.ID), other, 25, "Q25")
	joinedQuestion(t, b, chatKey(other.ID), other, 21, "Q21: sent before Q25, handled after it")
	answeredAs(t, b, other, "R4: to both, as handled", 26)
	assert.Equal(t, 25, rowByText(t, b, "R4: to both, as handled").AnswersTelegramID,
		"the newest by Telegram's order, not the one handled last")

	b.turnsMu.Lock()
	turn, _ := b.registerTurnLocked(context.Background(), k, 0, true)
	turn.mediaSeq, turn.mediaSent = b.reserveSeq(), 30 // a photo whose message the window trimmed
	b.turnsMu.Unlock()
	reply, err := b.recordTurnReply(turn, k, "R3: to the photo")
	require.NoError(t, err)
	b.finishTurn(turn)
	assert.Equal(t, 30, reply.AnswersTelegramID, "a media turn's own message")
	assert.Equal(t, 30, rowByText(t, b, "R3: to the photo").AnswersTelegramID)
}

// Bot replies stay out of a member's own clear in a chat other people
// share: a customer's late /clear_hard (10) of their own messages in a
// Business chat takes their question (8), not the bot's reply to it, which
// went out after the clear (11).
func TestClear_ALateOwnClearLeavesTheBotsReplies(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	next := numberSends(b.tgBot.(*MockTelegramClient))
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	next.Store(10) // the reply goes out as 11
	b.handleUpdate(context.Background(), nil, businessText("bc1", 8, customer, "Q8: before the clear"))
	waitAllIdle(t, b)
	require.Equal(t, 8, rowByText(t, b, "Open the Farm tab.").AnswersTelegramID)
	next.Store(20)
	b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 10, customer, "/clear_hard"))
	waitAllIdle(t, b)

	assert.False(t, storedAnywhere(t, b, "Q8: before the clear"))
	assert.True(t, liveRow(t, b, "Open the Farm tab."), "the bot's reply is no message of theirs")
	assert.Equal(t, []string{"Open the Farm tab."}, memoryIn(b, shopChat))
}

// Blind r5 P4 inverted (TestProbeB5_AnAsideReplyToAClearedQuestionOutlivesA
// ClearHard): a committed turn read the question 100, which a late
// /clear_hard (102) deletes, and the question 103, sent after it. The clear
// runs in place, and the turn, its answer on screen, finishes: its reply,
// written from the cleared question too, is filed nowhere, not even aside.
// The later question counts as answered all the same (it was, on screen),
// and stays.
func TestClear_AReplyAWholeClearCatchesBeingWrittenIsFiledNowhere(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	k := chatKey(customer.ID)
	joinedQuestion(t, b, k, customer, 100, "SECRET-Q100d: my PIN is 9999")
	joinedQuestion(t, b, k, customer, 103, "Q103: and what about tomorrow?")
	turn, _ := readingTurn(t, b, customer)
	b.markCommitted(turn) // its draft is on screen

	b.handleUpdate(context.Background(), nil, privateCommand(customer, 102, "/clear_hard"))
	_, err := b.recordTurnReply(turn, k, "REPLY-D: PIN 9999 noted; tomorrow is fine")
	require.NoError(t, err)
	b.finishTurn(turn)
	waitAllIdle(t, b)

	assert.False(t, storedAnywhere(t, b, "SECRET-Q100d: my PIN is 9999"))
	assert.False(t, storedAnywhere(t, b, "REPLY-D: PIN 9999 noted; tomorrow is fine"), "the reply is filed nowhere, not even aside")
	assert.Equal(t, []string{"Q103: and what about tomorrow?"}, memoryIn(b, k))
	assert.True(t, liveRow(t, b, "Q103: and what about tomorrow?"))
	assert.True(t, answeredRow(t, b, "Q103: and what about tomorrow?"), "the later question counts as answered")
	assert.Empty(t, stub.requestBetas(), "and is not answered again")
}

// D7 for a media turn: a photo (100), whose turn has shown part of its
// answer, is deleted by a late /clear_hard (102) that runs in place, as the
// question 103 was sent after it: the turn's reply, to the photo alone, is
// filed nowhere.
func TestClear_AMediaReplyAWholeClearCatchesBeingWrittenIsFiledNowhere(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	k := chatKey(customer.ID)
	photo := joinedQuestion(t, b, k, customer, 100, "P100: SECRET photo caption")
	b.turnsMu.Lock()
	turn, _ := b.registerTurnLocked(context.Background(), k, 0, true)
	turn.mediaSeq, turn.mediaFrom, turn.mediaRow, turn.mediaSent = photo.Seq, customer.ID, photo.ID, 100
	turn.shown = true // part of its answer is on screen
	b.turnsMu.Unlock()
	joinedQuestion(t, b, k, customer, 103, "Q103: sent after the clear")

	b.handleUpdate(context.Background(), nil, privateCommand(customer, 102, "/clear_hard"))
	_, err := b.recordTurnReply(turn, k, "REPLY-P: about your SECRET photo")
	require.NoError(t, err)
	b.finishTurn(turn)

	assert.False(t, storedAnywhere(t, b, "P100: SECRET photo caption"))
	assert.False(t, storedAnywhere(t, b, "REPLY-P: about your SECRET photo"), "the reply is filed nowhere")
	assert.Equal(t, []string{"Q103: sent after the clear"}, memoryIn(b, k))
}

// HC2-68 (the digest's M1): in a group, a committed turn answers member A's
// and member B's messages (14, 15), having read A's older message (5) and
// the bot's answer to it. An admin's late whole /clear (10) runs in place, as
// 14 and 15 were sent after it, and wants the turn's reply nowhere; A's own
// /clear (16) then lands and sets the reply aside again, wanting it nowhere
// no more than an own clear does: the reply, written from what the whole
// clear took, is still filed nowhere, not even aside.
func TestClear_AnOwnClearAfterAWholeOneLeavesItsReplyFiledNowhere(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	k := chatKey(groupChatID)
	admin := createUserWithRole(t, b, 301, "groupadmin", "admin")
	memberA := createUserWithRole(t, b, 7001, "membera", "user")
	memberB := createUserWithRole(t, b, 7002, "memberb", "user")
	joinedQuestion(t, b, k, memberA, 5, "A5: SECRET-A5 of member A")
	answerInTurn(t, b, groupChatID, "R5: the answer to SECRET-A5")
	joinedQuestion(t, b, k, memberA, 14, "A14: member A, after the admin's clear")
	joinedQuestion(t, b, k, memberB, 15, "B15: member B, after the admin's clear")
	turn, _, ok := b.beginTextTurn(textReq(groupChatID), b.newestAnswerableSeqInChat(k))
	require.True(t, ok)
	b.snapshotForTurn(turn, b.getOrCreateChatMemory(k))
	b.markCommitted(turn) // its draft is on screen

	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, admin, "/clear"))
	require.Equal(t, []string{"A14: member A, after the admin's clear", "B15: member B, after the admin's clear"},
		memoryIn(b, k), "the whole clear ran in place")
	b.turnsMu.Lock()
	nowhere := turn.replyAside && turn.replyNowhere
	b.turnsMu.Unlock()
	require.True(t, nowhere, "the whole clear wants the reply nowhere")
	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 16, memberA, "/clear"))
	_, err := b.recordTurnReply(turn, k, "REPLY-G: SECRET-A5 noted, and the rest")
	require.NoError(t, err)
	b.finishTurn(turn)
	waitAllIdle(t, b)

	assert.False(t, liveRow(t, b, "A5: SECRET-A5 of member A"))
	assert.False(t, storedAnywhere(t, b, "REPLY-G: SECRET-A5 noted, and the rest"), "the reply is filed nowhere, not even aside")
	assert.Equal(t, []string{"B15: member B, after the admin's clear"}, memoryIn(b, k))
	assert.True(t, answeredRow(t, b, "B15: member B, after the admin's clear"), "B's message counts as answered")
	assert.Empty(t, stub.requestBetas(), "and is not answered again")
}

// D7, a reply filed aside before the clear: a reply stored aside (a clear
// of one sender's messages set it aside), to the question 100, which went
// out as 104, after a late /clear_hard (102), goes for good with the clear,
// as a reply in the conversation does.
func TestClear_ALateClearTakesAnAsideReplyToWhatItCleared(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	k := chatKey(customer.ID)
	joinedQuestion(t, b, k, customer, 100, "SECRET-Q100e: my PIN is 1234")
	turn, _ := readingTurn(t, b, customer)
	b.turnsMu.Lock()
	turn.replyAside = true // as a clear of one sender's messages sets it
	b.turnsMu.Unlock()
	b.noteSent(turn, delivered{ids: []int{104}})
	_, err := b.recordTurnReply(turn, k, "REPLY-E: PIN 1234 noted")
	require.NoError(t, err)
	b.finishTurn(turn)
	require.True(t, rowByText(t, b, "REPLY-E: PIN 1234 noted").Aside)

	b.handleUpdate(context.Background(), nil, privateCommand(customer, 102, "/clear_hard"))
	waitAllIdle(t, b)

	assert.False(t, storedAnywhere(t, b, "SECRET-Q100e: my PIN is 1234"))
	assert.False(t, storedAnywhere(t, b, "REPLY-E: PIN 1234 noted"), "the aside reply goes for good with it")
}

// D7: what a reply answers leaves out the messages its turn held as answered
// by the business owner's hand reply (D1): the reply did not answer them.
func TestReply_AnswersNoMessageItsTurnHeldAsAnsweredByHand(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	messages := []Message{
		{Model: gorm.Model{ID: 1}, IsUser: true, Seq: 1, TelegramMessageID: 20},
		{Model: gorm.Model{ID: 2}, IsUser: true, Seq: 2, TelegramMessageID: 22, StoodDownBy: 23},
	}
	assert.Equal(t, 20, answersID(messages, nil, 2, 0, map[uint]bool{2: true}, 0))
	assert.Equal(t, 22, answersID(messages, nil, 2, 0, nil, 0))
}
