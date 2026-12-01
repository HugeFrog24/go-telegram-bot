package main

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Blind r4 #1 and scoped r4 concern 2 (V1): a clear sent in its
// conversation never deletes what was sent after it, by Telegram's message
// ids, however late it is handled: a message newer than the clear's own
// (its id, or any of its ids, above the clear's) stays in the database and
// in memory, and is answered. A stale clear, one sent before a newer clear
// already handled, deletes nothing newer than itself either; a stale
// /clear_hard still deletes for good what its own scope covers up to it,
// rows the newer soft clear soft-deleted included (T1).

// liveRow reports whether the row with text is stored and not deleted.
func liveRow(t *testing.T, b *Bot, text string) bool {
	t.Helper()
	var n int64
	require.NoError(t, b.db.Model(&Message{}).Where("text = ?", text).Count(&n).Error)
	return n > 0
}

// answeredRow reports whether the row with text was answered.
func answeredRow(t *testing.T, b *Bot, text string) bool {
	t.Helper()
	return rowByText(t, b, text).AnsweredOn != nil
}

// Blind r4 P1 inverted (TestProbeB4_StaleClearHardInBusinessReachesALater
// Question): a customer's /clear_hard (10), sent before their /clear (12),
// is handled after it and after a question sent after both (14), which was
// answered: the question stays, in the database and in memory.
func TestClear_AStaleClearHardKeepsAQuestionSentAfterBothClears(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream(), candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	b.handleUpdate(context.Background(), nil, businessText("bc1", 8, customer, "Q8: sent before both clears"))
	waitAllIdle(t, b)

	b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 12, customer, "/clear"))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 14, customer, "Q14: sent after both clears"))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 10, customer, "/clear_hard"))
	waitAllIdle(t, b)

	assert.True(t, liveRow(t, b, "Q14: sent after both clears"), "the question sent after both clears stays")
	assert.Contains(t, memoryIn(b, shopChat), "Q14: sent after both clears")
	assert.True(t, answeredRow(t, b, "Q14: sent after both clears"), "and it was answered")
	assert.False(t, storedAnywhere(t, b, "Q8: sent before both clears"), "what the /clear_hard covers goes for good")
	assert.Equal(t, 2, noticesSent(tg.sent(), ownClearedNotice), "both clears ran")
}

// V1: the same with the question still in its quiet window when the stale
// /clear_hard is handled: its batch is not dropped, and it is answered once.
func TestClear_AStaleClearKeepsAQuestionWaitingInItsWindow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream(), candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 12, customer, "/clear"))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 14, customer, "Q14: waiting in its window"))
	require.True(t, b.hasPendingIntake(shopChat))

	b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 10, customer, "/clear_hard"))
	assert.True(t, b.hasPendingIntake(shopChat), "the question's batch is not dropped")
	settle(t, b)

	assert.True(t, liveRow(t, b, "Q14: waiting in its window"))
	assert.Equal(t, 1, requestsEndingWith(t, stub, "Q14: waiting in its window"), "answered, once")
	assert.True(t, answeredRow(t, b, "Q14: waiting in its window"))
}

// V1: the same in a group, for an admin's whole stale /clear_hard: the
// member's later message waiting in its window is answered once.
func TestClear_AStaleWholeClearKeepsALaterMessageWaitingInItsWindow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream(), candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	first := createUserWithRole(t, b, 301, "firstadmin", "admin")
	second := createUserWithRole(t, b, 302, "secondadmin", "admin")
	member := createUserWithRole(t, b, 7001, "member", "user")
	k := chatKey(groupChatID)
	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 12, second, "/clear"))
	b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 14, member, "M14: waiting in its window"))
	require.True(t, b.hasPendingIntake(k))

	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, first, "/clear_hard"))
	assert.True(t, b.hasPendingIntake(k), "the later message's batch is not dropped")
	flushAllPending(t, b)
	waitAllIdle(t, b)

	assert.True(t, liveRow(t, b, "M14: waiting in its window"))
	assert.Equal(t, 1, requestsEndingWith(t, stub, "M14: waiting in its window"), "answered, once")
}

// Blind r4 P1b inverted (TestProbeB4_StaleAdminClearHardInGroupReaches
// AnotherMembersLaterMessage): admin A's /clear_hard (10) is handled after
// admin B's /clear (12) and after a member's message sent after both (14):
// the member's message stays, answered; what A's /clear_hard covers, the
// rows B's /clear soft-deleted among them, goes for good.
func TestClear_AStaleAdminClearHardKeepsAnotherMembersLaterMessage(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream(), candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	first := createUserWithRole(t, b, 301, "firstadmin", "admin")
	second := createUserWithRole(t, b, 302, "secondadmin", "admin")
	member := createUserWithRole(t, b, 7001, "member", "user")
	photo := storePhotoFrom(t, b, chatKey(groupChatID), member, 9, "file_member")

	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 12, second, "/clear"))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 14, member, "M14: member wrote after both clears"))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, first, "/clear_hard"))
	waitAllIdle(t, b)

	assert.True(t, liveRow(t, b, "M14: member wrote after both clears"), "another member's later message stays")
	assert.Contains(t, memoryIn(b, chatKey(groupChatID)), "M14: member wrote after both clears")
	assert.True(t, answeredRow(t, b, "M14: member wrote after both clears"))
	stored, _ := rowExists(t, b, photo.ID)
	assert.False(t, stored, "the photo the newer /clear soft-deleted goes for good")
	assert.Contains(t, stub.deletedFiles(), "/v1/files/file_member", "with its upload")
}

// Blind r4 P1c inverted (TestProbeB4_SingleLateClearHardReachesALater
// Message): a single /clear_hard (10) handled after a message its sender
// sent after it (14) leaves that message.
func TestClear_ASingleLateClearHardKeepsALaterMessage(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream(), candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	b.handleUpdate(context.Background(), nil, businessText("bc1", 9, customer, "Q9: sent before the clear_hard"))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 14, customer, "Q14: sent after the clear_hard"))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 10, customer, "/clear_hard"))
	waitAllIdle(t, b)

	assert.True(t, liveRow(t, b, "Q14: sent after the clear_hard"))
	assert.Contains(t, memoryIn(b, shopChat), "Q14: sent after the clear_hard")
	assert.False(t, storedAnywhere(t, b, "Q9: sent before the clear_hard"))
	assert.NotContains(t, memoryIn(b, shopChat), "Q9: sent before the clear_hard")
}

// V1 in a forum: a stale /clear_hard in one topic keeps the topic's message
// sent after it, and the bot's reply to it, sent after it too, and leaves
// another topic alone.
func TestClear_AStaleClearHardInATopicKeepsItsLaterMessage(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream(), candleFarmStream(), candleFarmStream())
	b, _ := historyTestBot(t, stub)
	next := numberSends(b.tgBot.(*MockTelegramClient)) // each reply is the chat's next message
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	first := createUserWithRole(t, b, 301, "firstadmin", "admin")
	second := createUserWithRole(t, b, 302, "secondadmin", "admin")
	member := createUserWithRole(t, b, 7001, "member", "user")
	topic, other := convKey{chatID: forumChat, threadID: 3}, convKey{chatID: forumChat, threadID: 4}

	next.Store(5)
	b.handleUpdate(context.Background(), nil, inTopic(textUpdate(forumChat, 5, member, "T5: before both clears"), 3))
	waitAllIdle(t, b)
	next.Store(7)
	b.handleUpdate(context.Background(), nil, inTopic(textUpdate(forumChat, 7, member, "O7: in the other topic"), 4))
	waitAllIdle(t, b)
	next.Store(14)
	b.handleUpdate(context.Background(), nil, inTopic(commandUpdate(forumChat, 12, second, "/clear"), 3))
	b.handleUpdate(context.Background(), nil, inTopic(textUpdate(forumChat, 14, member, "T14: after both clears"), 3))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, inTopic(commandUpdate(forumChat, 10, first, "/clear_hard"), 3))
	waitAllIdle(t, b)

	assert.True(t, liveRow(t, b, "T14: after both clears"))
	assert.Equal(t, []string{"T14: after both clears", "Open the Farm tab."}, memoryIn(b, topic))
	assert.True(t, answeredRow(t, b, "T14: after both clears"))
	assert.False(t, storedAnywhere(t, b, "T5: before both clears"), "the topic's earlier message goes for good")
	assert.Contains(t, memoryIn(b, other), "O7: in the other topic", "the other topic stays")
	assert.True(t, liveRow(t, b, "O7: in the other topic"))
}

// V1: a late whole /clear (10) lands while the turn for a message sent after
// it (14) runs, having shown nothing and read the older history the clear
// takes: the turn restarts, reading memory without it, and the later
// message is answered once, by a request that holds nothing the clear took.
func TestClear_ALateClearRestartsATurnThatReadWhatItClears(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	b, tg := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	admin := createUserWithRole(t, b, 301, "groupadmin", "admin")
	member := createUserWithRole(t, b, 7001, "member", "user")
	storeTextFrom(t, b, groupChatID, member, "A5: OLD-SECRET before the clear")
	answerInTurn(t, b, groupChatID, "R5: the answer to it")

	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 14, member, "M14: after the clear"))
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, 5*time.Millisecond)
	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, admin, "/clear"))
	open()
	<-done
	waitAllIdle(t, b)

	last := len(stub.requestBetas()) - 1
	require.GreaterOrEqual(t, last, 1, "the turn restarted")
	assert.Equal(t, "M14: after the clear", lastText(t, stub, last))
	assert.NotContains(t, string(stub.body(t, last)), "OLD-SECRET", "the restarted request holds nothing the clear took")
	assert.Equal(t, []string{"M14: after the clear", "Open the Farm tab."}, memoryIn(b, chatKey(groupChatID)))
	assert.Equal(t, 1, noticesSent(tg.sent(), "Open the Farm tab."), "one answer")
	assert.False(t, liveRow(t, b, "A5: OLD-SECRET before the clear"))
	assert.True(t, answeredRow(t, b, "M14: after the clear"))
}

// V1: a message sent after a clear (14), stored before the clear's cutoff
// is read but not yet in memory when the late clear (10) is handled, still
// joins and is answered: the clear's cutoff covers its row, but not a
// message sent after the clear.
func TestClear_AMessageOnItsWayWhenALateClearRunsStillJoins(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, tc := range map[string]struct {
		message, clear func(text string) *models.Update
		k              convKey
	}{
		"a whole clear in a private chat": {
			message: func(text string) *models.Update { return directText(14, customer, text) },
			clear:   func(string) *models.Update { return privateCommand(customer, 10, "/clear_hard") },
			k:       chatKey(customer.ID),
		},
		"an own clear in a Business chat": {
			message: func(text string) *models.Update { return businessText("bc1", 14, customer, text) },
			clear:   func(string) *models.Update { return businessCommand(customer.ID, 10, customer, "/clear_hard") },
			k:       shopChat,
		},
	} {
		t.Run(name, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream(), candleFarmStream())
			b, _ := historyTestBot(t, stub)
			b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
			const text = "Q14: on its way when the clear ran"
			var fired atomic.Bool
			require.NoError(t, b.db.Callback().Create().After("gorm:commit_or_rollback_transaction").Register("test:late_clear", func(db *gorm.DB) {
				if m, ok := db.Statement.Dest.(*Message); ok && m.Text == text && fired.CompareAndSwap(false, true) {
					b.handleUpdate(context.Background(), nil, tc.clear(text)) // the clear's cutoff covers the row
				}
			}))
			t.Cleanup(func() { _ = b.db.Callback().Create().Remove("test:late_clear") })
			b.handleUpdate(context.Background(), nil, tc.message(text))
			waitAllIdle(t, b)
			require.True(t, fired.Load())

			assert.True(t, liveRow(t, b, text))
			assert.Contains(t, memoryIn(b, tc.k), text)
			assert.Equal(t, 1, requestsEndingWith(t, stub, text), "answered, once")
		})
	}
}

// V1: a photo sent after a clear (14), whose media turn has the chat but has
// not joined yet when the late /clear_hard (10) is handled, is still
// answered: the turn is not stopped, and its message joins the conversation
// (the memory a whole clear swapped in, or the one an own clear left).
func TestClear_APhotoSentAfterALateClearIsStillAnswered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, tc := range map[string]struct {
		text, photo, clear func(id int, text string) *models.Update
		k                  convKey
		notice             string
	}{
		"a whole clear in a private chat": {
			text: func(id int, text string) *models.Update { return directText(id, customer, text) },
			photo: func(id int, caption string) *models.Update {
				return &models.Update{Message: &models.Message{ID: id,
					Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, Caption: caption,
					Photo: []models.PhotoSize{{FileID: "p14", Width: 1, Height: 1}}}}
			},
			clear:  func(id int, text string) *models.Update { return privateCommand(customer, id, text) },
			k:      chatKey(customer.ID),
			notice: clearedNotice,
		},
		"an own clear in a Business chat": {
			text: func(id int, text string) *models.Update { return businessText("bc1", id, customer, text) },
			photo: func(id int, caption string) *models.Update {
				return &models.Update{BusinessMessage: &models.Message{ID: id,
					Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
					Caption: caption, Photo: []models.PhotoSize{{FileID: "p14", Width: 1, Height: 1}}}}
			},
			clear:  func(id int, text string) *models.Update { return businessCommand(customer.ID, id, customer, text) },
			k:      shopChat,
			notice: ownClearedNotice,
		},
	} {
		t.Run(name, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream(), candleFarmStream())
			b, tg := historyTestBot(t, stub)
			b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
			serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
			b.handleUpdate(context.Background(), nil, tc.text(8, "Q8: before the clears"))
			waitAllIdle(t, b)
			b.handleUpdate(context.Background(), nil, tc.clear(12, "/clear"))
			waitAllIdle(t, b)

			var fired atomic.Bool
			require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:clear_before_join", func(db *gorm.DB) {
				if slices.Contains(db.Statement.Selects, "image_file_ids") && fired.CompareAndSwap(false, true) {
					b.handleUpdate(context.Background(), nil, tc.clear(10, "/clear_hard")) // the photo's turn has the chat
				}
			}))
			t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:clear_before_join") })
			b.handleUpdate(context.Background(), nil, tc.photo(14, "P14: a photo after the clears"))
			waitAllIdle(t, b)
			require.True(t, fired.Load(), "the late /clear_hard ran before the photo joined")

			assert.True(t, liveRow(t, b, "P14: a photo after the clears"))
			assert.Equal(t, 1, requestsEndingWith(t, stub, "P14: a photo after the clears"), "the photo is answered")
			assert.Contains(t, memoryIn(b, tc.k), "P14: a photo after the clears")
			assert.Equal(t, 2, noticesSent(tg.sent(), tc.notice))
			assert.False(t, strings.Contains(strings.Join(memoryIn(b, tc.k), "|"), "Q8"))
		})
	}
}

// V1: a customer's stale /clear_hard (10) lands while the turn answering
// their question sent after it (14) runs: the turn goes on, and the
// question is answered, once.
func TestClear_AStaleOwnClearLeavesTheTurnOfALaterQuestion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	b, tg := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 12, customer, "/clear"))
	waitAllIdle(t, b)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 14, customer, "Q14: after both clears"))
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, 5*time.Millisecond)

	b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 10, customer, "/clear_hard"))
	open()
	<-done
	waitAllIdle(t, b)

	assert.Len(t, stub.requestBetas(), 1, "the turn was neither stopped nor restarted")
	assert.Equal(t, 1, noticesSent(tg.sent(), "Open the Farm tab."), "the question is answered, once")
	assert.True(t, answeredRow(t, b, "Q14: after both clears"))
	assert.Equal(t, []string{"Q14: after both clears", "Open the Farm tab."}, memoryIn(b, shopChat))
}

// V1 after a restart: a stale /clear (10), the first thing handled in a
// conversation whose memory is not loaded yet, leaves the message sent after
// it (14) in memory as well as in the database.
func TestClear_AStaleClearAfterARestartKeepsALaterMessageInMemory(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream(), candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	b.handleUpdate(context.Background(), nil, directText(8, customer, "Q8: before the clear"))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, directText(14, customer, "Q14: after the clear"))
	waitAllIdle(t, b)
	dropMemory(b, chatKey(customer.ID))

	b.handleUpdate(context.Background(), nil, privateCommand(customer, 10, "/clear"))
	waitAllIdle(t, b)

	assert.Contains(t, memoryIn(b, chatKey(customer.ID)), "Q14: after the clear")
	assert.NotContains(t, memoryIn(b, chatKey(customer.ID)), "Q8: before the clear")
	assert.True(t, liveRow(t, b, "Q14: after the clear"))
	assert.False(t, liveRow(t, b, "Q8: before the clear"))
}

// V1: the rows a clear deletes in the database are the messages it takes out
// of memory: by the cutoff, but none whose Telegram message, or one of whose
// messages, came after the clear's; a row that knows no message of its own
// (none recorded, or NULL) goes by the cutoff alone.
func TestClearReach_TheRowsItDeletesAreTheMessagesItReaches(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	k := chatKey(8402)
	rows := map[string]Message{}
	for name, sent := range map[string]struct {
		id  int
		ids []int
	}{
		"before":                {id: 9},
		"after":                 {id: 11},
		"the clear itself":      {id: 10},
		"no message":            {},
		"an item after":         {id: 9, ids: []int{9, 11}},
		"only items, one after": {ids: []int{8, 12}},
		"only items, before":    {ids: []int{8, 9}},
	} {
		m := b.createMessage(k, 8402, "reach", "user", name, true)
		m.TelegramMessageID, m.TelegramMessageIDs = sent.id, sent.ids
		require.NoError(t, b.storeMessage(&m))
		rows[name] = m
	}
	legacy := b.createMessage(k, 8402, "reach", "user", "NULL message", true)
	require.NoError(t, b.storeMessage(&legacy))
	require.NoError(t, b.db.Exec("UPDATE messages SET telegram_message_id = NULL WHERE id = ?", legacy.ID).Error)
	late := b.createMessage(k, 8402, "reach", "user", "stored after the cutoff", true)
	require.NoError(t, b.storeMessage(&late))

	reach := clearReach{through: late.ID - 1, msgID: 10}
	scope, args := b.convScope(k)
	require.NoError(t, reach.rows(b.db.Where(scope, args...)).Delete(&Message{}).Error)

	want := map[string]bool{"before": true, "the clear itself": true, "no message": true, "only items, before": true}
	for name, row := range rows {
		assert.Equal(t, want[name], !liveRow(t, b, name), "%s: deleted", name)
		assert.Equal(t, want[name], reach.reaches(row), "%s: reached in memory as in the database", name)
	}
	assert.False(t, liveRow(t, b, "NULL message"), "a row with no message of its own goes by the cutoff")
	assert.True(t, liveRow(t, b, "stored after the cutoff"))
}
