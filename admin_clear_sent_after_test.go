package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// HC2-63: an admin's /clear <user_id> [chat_id], sent in a chat it covers,
// never deletes what the user sent after it there, in any conversation of
// that chat (its topics share one run of Telegram message ids), as any
// clear sent there (V1): not from memory, not from the database, and not
// at a later join or load. Elsewhere it clears what was stored up to the
// moment it runs.

// otherGroupID is a group the admin's clear is not sent in.
const otherGroupID = int64(-100600)

// adminClearBot is a bot with a group admin (301) and a member (7001), whose
// replies are numbered from 1000 on.
func adminClearBot(t *testing.T, streams int) (b *Bot, stub *anthropicStub, admin, member *models.User) {
	t.Helper()
	all := make([][]string, streams)
	for i := range all {
		all[i] = candleFarmStream()
	}
	stub = newAnthropicStub(t, all...)
	b, _ = historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	numberSends(b.tgBot.(*MockTelegramClient))
	admin = createUserWithRole(t, b, 301, "groupadmin", "admin")
	member = createUserWithRole(t, b, 7001, "member", "user")
	return b, stub, admin, member
}

// inGroupTopic is u, a group message, sent in topic thread of the group as a
// forum.
func inGroupTopic(u *models.Update, thread int) *models.Update {
	u.Message.Chat.IsForum, u.Message.IsTopicMessage, u.Message.MessageThreadID = true, true, thread
	return u
}

// The digest's probe (both forms), with /clear_hard too: the admin's clear
// sent in the group (10), handled after the member's message sent after it
// (14), leaves that message, in memory, in the database and on a reload;
// what was sent before it (8) goes (for good, with /clear_hard).
func TestClear_AnAdminsUserClearKeepsWhatTheTargetSentAfterItInTheChatItIsSentIn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, form := range []string{"/clear 7001", "/clear 7001 -100500", "/clear_hard 7001", "/clear_hard 7001 -100500"} {
		t.Run(form, func(t *testing.T) {
			b, _, admin, member := adminClearBot(t, 2)
			k := chatKey(groupChatID)
			b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 8, member, "M8: before the clear"))
			waitAllIdle(t, b)
			b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 14, member, "M14: sent after the clear"))
			waitAllIdle(t, b)

			b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, admin, form))
			waitAllIdle(t, b)

			assert.False(t, liveRow(t, b, "M8: before the clear"), "what was sent before it goes")
			assert.Equal(t, !strings.HasPrefix(form, "/clear_hard"), storedAnywhere(t, b, "M8: before the clear"), "for good with /clear_hard")
			assert.True(t, liveRow(t, b, "M14: sent after the clear"), "sent after it: stays (V1)")
			assert.Contains(t, memoryIn(b, k), "M14: sent after the clear")
			assert.NotContains(t, memoryIn(b, k), "M8: before the clear")
			dropMemory(b, k)
			assert.Contains(t, memoryIn(b, k), "M14: sent after the clear", "a reload agrees")
			assert.NotContains(t, memoryIn(b, k), "M8: before the clear")
		})
	}
}

// HC2-63: the chat the admin's clear is sent in is every conversation of
// it: sent in a forum's topic 1 (10), it leaves what the member sent after
// it in topic 2 (14), and takes what they sent there before it (8).
func TestClear_AnAdminsUserClearKeepsWhatWasSentAfterItInEveryTopicOfItsChat(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, admin, member := adminClearBot(t, 2)
	topic := convKey{chatID: groupChatID, threadID: 2}
	b.handleUpdate(context.Background(), nil, inGroupTopic(textUpdate(groupChatID, 8, member, "T8: before the clear"), 2))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, inGroupTopic(textUpdate(groupChatID, 14, member, "T14: sent after the clear"), 2))
	waitAllIdle(t, b)

	b.handleUpdate(context.Background(), nil, inGroupTopic(commandUpdate(groupChatID, 10, admin, "/clear 7001"), 1))
	waitAllIdle(t, b)

	assert.False(t, liveRow(t, b, "T8: before the clear"))
	assert.True(t, liveRow(t, b, "T14: sent after the clear"))
	assert.Contains(t, memoryIn(b, topic), "T14: sent after the clear")
	assert.NotContains(t, memoryIn(b, topic), "T8: before the clear")
}

// HC2-63: elsewhere the admin's clear goes by its cutoff alone: the
// member's message in another group, and in their private chat with the
// bot, each with a Telegram id above the command's (50, 60), but stored
// before the clear ran, go; the private chat goes whole, the bot's reply
// with it; the message sent after the clear in the group it was sent in
// (14) stays.
func TestClear_AnAdminsUserClearClearsOtherChatsUpToItsCutoff(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, admin, member := adminClearBot(t, 3)
	other, private := chatKey(otherGroupID), chatKey(member.ID)
	b.handleUpdate(context.Background(), nil, textUpdate(otherGroupID, 50, member, "O50: in another group"))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, directText(60, member, "P60: in the member's private chat"))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 14, member, "M14: sent after the clear"))
	waitAllIdle(t, b)
	require.Contains(t, memoryIn(b, private), "Open the Farm tab.", "the bot answered in the private chat")

	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, admin, "/clear 7001"))
	waitAllIdle(t, b)

	assert.False(t, liveRow(t, b, "O50: in another group"), "another group: by the cutoff")
	assert.NotContains(t, memoryIn(b, other), "O50: in another group")
	assert.False(t, liveRow(t, b, "P60: in the member's private chat"), "the private chat: by the cutoff")
	assert.Empty(t, memoryIn(b, private), "the private chat goes whole, the bot's reply too")
	assert.True(t, liveRow(t, b, "M14: sent after the clear"), "the group it was sent in keeps what was sent after it")
	dropMemory(b, other)
	assert.NotContains(t, memoryIn(b, other), "O50: in another group", "a reload agrees")
}

// HC2-63: a form that names another chat than the one it is sent in has no
// message there: sent in the group (10), /clear 7001 -100600 takes the
// member's message in the other group whatever its Telegram id (50), and
// leaves the group it was sent in alone.
func TestClear_AnAdminsUserClearNamingAnotherChatGoesByItsCutoff(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, admin, member := adminClearBot(t, 2)
	b.handleUpdate(context.Background(), nil, textUpdate(otherGroupID, 50, member, "O50: in another group"))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 8, member, "M8: in the group it is sent in"))
	waitAllIdle(t, b)

	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, admin, "/clear 7001 -100600"))
	waitAllIdle(t, b)

	assert.False(t, liveRow(t, b, "O50: in another group"))
	assert.NotContains(t, memoryIn(b, chatKey(otherGroupID)), "O50: in another group")
	assert.True(t, liveRow(t, b, "M8: in the group it is sent in"), "not a chat it covers")
}

// lateJoin stores text, sent by from as message id in the group, and runs
// clears once its row is written, before it joins memory: the clears'
// cutoffs cover its row.
func lateJoin(t *testing.T, b *Bot, from *models.User, id int, text string, clears ...*models.Update) {
	t.Helper()
	var fired atomic.Bool
	require.NoError(t, b.db.Callback().Create().After("gorm:commit_or_rollback_transaction").Register("test:late_admin_clear", func(db *gorm.DB) {
		if m, ok := db.Statement.Dest.(*Message); ok && m.Text == text && fired.CompareAndSwap(false, true) {
			for _, clear := range clears {
				b.handleUpdate(context.Background(), nil, clear)
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Create().Remove("test:late_admin_clear") })
	b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, id, from, text))
	waitAllIdle(t, b)
	require.True(t, fired.Load())
}

// HC2-63: the member's message sent after the admin's clear (14), stored
// before the clear's cutoff is read but not in memory yet when the clear
// (10) is handled, still joins and is answered: the clear's held cutoff
// covers its row, but not a message sent after it in its chat.
func TestClear_AnAdminsUserClearLetsAMessageSentAfterItJoinLate(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, admin, member := adminClearBot(t, 1)
	const text = "M14: on its way when the clear ran"
	lateJoin(t, b, member, 14, text, commandUpdate(groupChatID, 10, admin, "/clear_hard 7001"))

	assert.True(t, liveRow(t, b, text))
	assert.Contains(t, memoryIn(b, chatKey(groupChatID)), text)
	assert.Equal(t, 1, requestsEndingWith(t, stub, text), "answered, once")
}

// HC2-63: an admin's /clear_hard (10) and then /clear (30) of the member,
// both sent in the group, are handled while the member's message sent
// between them (20) is stored but not yet in memory. Only the /clear
// reaches it: its join is refused, and its row is kept, soft-deleted, not
// deleted for good, as the /clear_hard, sent before it, does not reach it.
func TestClear_AnAdminsClearHardLeavesSoftWhatWasSentAfterIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, admin, member := adminClearBot(t, 1)
	const text = "M20: sent between the clears"
	lateJoin(t, b, member, 20, text,
		commandUpdate(groupChatID, 10, admin, "/clear_hard 7001"), commandUpdate(groupChatID, 30, admin, "/clear 7001"))

	assert.False(t, liveRow(t, b, text), "the /clear sent after it takes it")
	assert.True(t, storedAnywhere(t, b, text), "softly: the /clear_hard sent before it does not reach it")
	assert.NotContains(t, memoryIn(b, chatKey(groupChatID)), text)
	assert.Zero(t, requestsEndingWith(t, stub, text), "not answered")
}

// HC2-63, the held /clear_hard's command: an admin's /clear_hard 7001
// -100500 (10) and then /clear 7001 -100500 (30), both sent in the group,
// are handled while the member's message sent between them (20) is stored
// but not yet in memory, and the /clear's delete waits until the message's
// join is refused. The refused join deletes the row as the clears that
// reach it do (deleteCleared): softly, as only the /clear reaches it; the
// /clear_hard, sent before it, does not (heldClears.reachesHard).
func TestClear_AnAdminsHeldClearHardLeavesSoftAMessageSentAfterItAtItsRefusedJoin(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, admin, member := adminClearBot(t, 1)
	const text = "M20: sent between the clears"
	var armed, held atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register("test:hold_clear_delete", func(*gorm.DB) {
		if armed.Load() && held.CompareAndSwap(false, true) {
			close(entered)
			select {
			case <-release:
			case <-time.After(10 * time.Second): // bounded: the test fails on what it finds, never hangs
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Delete().Remove("test:hold_clear_delete") })
	cleared := make(chan struct{})
	var fired atomic.Bool
	require.NoError(t, b.db.Callback().Create().After("gorm:commit_or_rollback_transaction").Register("test:late_admin_clears", func(db *gorm.DB) {
		if m, ok := db.Statement.Dest.(*Message); ok && m.Text == text && fired.CompareAndSwap(false, true) {
			b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, admin, "/clear_hard 7001 -100500"))
			armed.Store(true)
			go func() {
				defer close(cleared)
				b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 30, admin, "/clear 7001 -100500"))
			}()
			select { // the /clear's cutoff is held; its delete waits
			case <-entered:
			case <-time.After(10 * time.Second):
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Create().Remove("test:late_admin_clears") })

	b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 20, member, text))
	close(release)
	<-cleared
	waitAllIdle(t, b)

	require.True(t, held.Load(), "the /clear's delete waited for the join")
	assert.False(t, liveRow(t, b, text), "the /clear sent after it takes it")
	assert.True(t, storedAnywhere(t, b, text), "softly: the /clear_hard sent before it does not reach it")
	assert.NotContains(t, memoryIn(b, chatKey(groupChatID)), text)
	assert.Zero(t, requestsEndingWith(t, stub, text), "not answered")
}

// groupAlbumItem is one photo of an album from sent in the group.
func groupAlbumItem(msgID int, from *models.User, group, caption string) *models.Update {
	return &models.Update{Message: &models.Message{
		ID: msgID, Chat: models.Chat{ID: groupChatID, Type: models.ChatTypeSupergroup}, From: from,
		MediaGroupID: group, Caption: caption,
		Photo: []models.PhotoSize{{FileID: "p" + strconv.Itoa(msgID), Width: 1, Height: 1}},
	}}
}

// HC2-63, an album in flight: the member's album, its first photo sent
// before the admin's clear (9), its second after it (11), whose message is
// not on the album's row yet (its write is slow) when the clear (10) is
// handled, during the album's download, is left, as a clear of the member's
// own would leave it (leavingAlbums): its row stays, and it is answered.
func TestClear_AnAdminsUserClearLeavesAnAlbumSentAfterItInFlight(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, form := range []string{"/clear 7001", "/clear_hard 7001 -100500"} {
		t.Run(form, func(t *testing.T) { clearAcrossAnAlbumInFlight(t, form, true) })
	}
}

// The same with the member's own /clear (blind G1 F3: the form now marks
// the chat it is sent in as their own clear does there): the album, whose
// second photo was sent after the clear, is no sibling the clear handled
// after it took (siblingCleared, by each of its messages), so it is left at
// its join too. Before, the own clear took it there, unanswered.
func TestClear_AMembersOwnClearLeavesAnAlbumSentAfterItInFlight(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, form := range []string{"/clear", "/clear_hard"} {
		t.Run(form, func(t *testing.T) { clearAcrossAnAlbumInFlight(t, form, false) })
	}
}

// clearAcrossAnAlbumInFlight runs command, from the admin or the member, as
// 10 across the member's album in flight (9 and 11), and checks the album is
// left and answered.
func clearAcrossAnAlbumInFlight(t *testing.T, command string, byAdmin bool) {
	t.Helper()
	b, stub, admin, member := adminClearBot(t, 1)
	_ = captureInfo(t)
	held := heldFetch{entered: make(chan struct{}), release: make(chan struct{})}
	countFetches(t, b.tgBot.(*MockTelegramClient), map[string]heldFetch{"p11": held})
	recording, record := make(chan struct{}), make(chan struct{})
	var once sync.Once
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:slow_item_record", func(db *gorm.DB) {
		if m, ok := db.Statement.Dest.(map[string]interface{}); ok && strings.Contains(fmt.Sprint(m["telegram_message_ids"]), "json_insert") {
			once.Do(func() { close(recording) })
			select {
			case <-record:
			case <-time.After(10 * time.Second): // bounded: the test fails on what it finds, never hangs
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:slow_item_record") })
	from := member
	if byAdmin {
		from = admin
	}

	b.handleUpdate(context.Background(), nil, groupAlbumItem(9, member, "alb", "ALBUM-CAPTION: the first photo"))
	arrived := make(chan struct{})
	go func() {
		defer close(arrived)
		b.handleUpdate(context.Background(), nil, groupAlbumItem(11, member, "alb", ""))
	}()
	await(t, recording, "its second item's record") // its message is not on the row yet
	await(t, held.entered, "the album's download")  // the album was flushed: it downloads
	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, from, command))
	close(record)
	close(held.release)
	await(t, arrived, "its second item's update")
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 10*time.Second, 5*time.Millisecond,
		"the album, sent after the clear, is answered")
	waitAllIdle(t, b)

	assert.True(t, liveRow(t, b, "ALBUM-CAPTION: the first photo"), "its row stays")
}

// Scoped G1 F4 (a pin): the same with the all-chats forms (allChatsCutoffs),
// /clear_hard 7001 (10) and then /clear 7001 (30): the all-chats
// /clear_hard's reach honours its command too, so the refused join deletes
// the member's message sent between them (20) softly. The all-chats form
// clears the member's private chat first (clearDirectChat), before its
// clear is held: the delete held is one that runs once the /clear's is (a
// message sent as 25, between the commands, which only the /clear reaches).
func TestClear_AnAdminsHeldAllChatsClearHardLeavesSoftAMessageSentAfterItAtItsRefusedJoin(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, admin, member := adminClearBot(t, 1)
	const text = "M20: sent between the clears"
	var armed, held atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	clearHeld := func() bool {
		if !b.chatMemoriesMu.TryRLock() {
			return false
		}
		defer b.chatMemoriesMu.RUnlock()
		return b.deletedEverywhere(Message{ID: 1, ChatID: groupChatID, UserID: member.ID, IsUser: true, TelegramMessageID: 25})
	}
	require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register("test:hold_clear_delete_all", func(*gorm.DB) {
		if armed.Load() && clearHeld() && held.CompareAndSwap(false, true) {
			close(entered)
			select {
			case <-release:
			case <-time.After(10 * time.Second): // bounded: the test fails on what it finds, never hangs
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Delete().Remove("test:hold_clear_delete_all") })
	cleared := make(chan struct{})
	var fired atomic.Bool
	require.NoError(t, b.db.Callback().Create().After("gorm:commit_or_rollback_transaction").Register("test:late_admin_clears_all", func(db *gorm.DB) {
		if m, ok := db.Statement.Dest.(*Message); ok && m.Text == text && fired.CompareAndSwap(false, true) {
			b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, admin, "/clear_hard 7001"))
			armed.Store(true)
			go func() {
				defer close(cleared)
				b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 30, admin, "/clear 7001"))
			}()
			select { // the /clear's clear is held; its delete waits
			case <-entered:
			case <-time.After(10 * time.Second):
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Create().Remove("test:late_admin_clears_all") })

	b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 20, member, text))
	close(release)
	<-cleared
	waitAllIdle(t, b)

	require.True(t, held.Load(), "the /clear's delete waited for the join")
	assert.False(t, liveRow(t, b, text), "the /clear sent after it takes it")
	assert.True(t, storedAnywhere(t, b, text), "softly: the /clear_hard sent before it does not reach it")
	assert.NotContains(t, memoryIn(b, chatKey(groupChatID)), text)
	assert.Zero(t, requestsEndingWith(t, stub, text), "not answered")
}

// Scoped G1 F4 at the join itself (a pin of heldClears.reachesHard, which
// the message of the pin above no longer reaches: the clears' marks and
// held entries take it at its intake). The member's photo, sent as 20, its
// row aside as at its arrival, joins only after the admin's /clear_hard
// 7001 (10), in every chat or in this one, ran and while the same form's
// /clear (30), sent after it, holds its delete back, as a photo's join
// after its download can: the /clear reaches it, and the join deletes its
// row as the clears that reach it did (deletedHard). The /clear_hard's
// reach honours its command, so softly, its upload kept.
func TestClear_AnAdminsHeldClearHardLeavesSoftAPhotoSentAfterItAtItsJoin(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, chat := range []string{"", " -100500"} {
		t.Run("/clear_hard 7001"+chat, func(t *testing.T) {
			b, stub, admin, member := adminClearBot(t, 0)
			row := photoAside(t, b, chatKey(groupChatID), member.ID, "PHOTO-M20: sent between the clears", "f-between")
			var armed, held atomic.Bool
			entered, release := make(chan struct{}), make(chan struct{})
			clearHeld := func() bool { // the /clear's clear is held: it reaches a message sent as 25, the /clear_hard's not
				if !b.chatMemoriesMu.TryRLock() {
					return false
				}
				defer b.chatMemoriesMu.RUnlock()
				return b.deletedEverywhere(Message{ID: 1, ChatID: groupChatID, UserID: member.ID, IsUser: true, TelegramMessageID: 25})
			}
			require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register("test:hold_clear_delete_join", func(*gorm.DB) {
				if armed.Load() && clearHeld() && held.CompareAndSwap(false, true) {
					close(entered)
					select {
					case <-release:
					case <-time.After(10 * time.Second): // bounded: the test fails on what it finds, never hangs
					}
				}
			}))
			t.Cleanup(func() { _ = b.db.Callback().Delete().Remove("test:hold_clear_delete_join") })
			b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, admin, "/clear_hard 7001"+chat))
			armed.Store(true)
			cleared := make(chan struct{})
			go func() {
				defer close(cleared)
				b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 30, admin, "/clear 7001"+chat))
			}()
			select { // the /clear's delete waits
			case <-entered:
			case <-time.After(10 * time.Second):
			}

			_, joined := b.joinConversation(row)
			close(release)
			<-cleared
			waitAllIdle(t, b)

			require.True(t, held.Load(), "the /clear's delete waited for the join")
			assert.False(t, joined, "the /clear sent after it reaches it")
			stored, live := rowExists(t, b, row.ID)
			assert.False(t, live)
			assert.True(t, stored, "softly: the /clear_hard sent before it does not reach it")
			assert.Zero(t, filesDeleted(stub, "f-between"), "its upload kept")
		})
	}
}
