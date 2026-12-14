package main

import (
	"context"
	"fmt"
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

// Blind G1 F1: the held clears of an admin's /clear <user_id> [chat_id]
// forms are kept each with its own cutoff and command (chatCutoffs,
// allChatsCutoffs), so two forms handled out of Telegram's order both keep
// what they deleted out of memory: the later handled one's command does not
// let through what the earlier handled one deleted.

// holdFirstDelete holds the first Message delete after arm() before its
// transaction begins, until release is closed (bounded: 10 s).
func holdFirstDelete(t *testing.T, b *Bot) (arm func(), entered, release chan struct{}) {
	t.Helper()
	var armed, held atomic.Bool
	entered, release = make(chan struct{}), make(chan struct{})
	require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register("test:hold_first_delete", func(*gorm.DB) {
		if armed.Load() && held.CompareAndSwap(false, true) {
			close(entered)
			select {
			case <-release:
			case <-time.After(10 * time.Second):
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Delete().Remove("test:hold_first_delete") })
	return func() { armed.Store(true) }, entered, release
}

// atStore runs do once, as the row of the message with text is stored, before
// it joins.
func atStore(t *testing.T, b *Bot, text string, do func()) {
	t.Helper()
	var fired atomic.Bool
	require.NoError(t, b.db.Callback().Create().After("gorm:commit_or_rollback_transaction").Register("test:at_store", func(db *gorm.DB) {
		if m, ok := db.Statement.Dest.(*Message); ok && m.Text == text && fired.CompareAndSwap(false, true) {
			do()
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Create().Remove("test:at_store") })
}

// Blind P1: two of an admin's /clear 7001 -100500, A sent in the group as
// 100 and handled first, B sent as 90 and handled second, while A's delete
// is on its way. The member's message sent as 97, between them, was stored
// before A's cutoff: A deleted it (sent before A's command), B did not (sent
// after B's). It joins only after both ran: refused, as A's clear still
// holds; not answered, and not in memory once A's delete took its row. B
// sent from the admin's private chat (no command in the group) refused it
// before the fix too.
func TestClear_TwoAdminFormsHandledOutOfOrderKeepWhatTheFirstDeletedFromJoining(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, variant := range []string{"the second sent in the group", "the second sent privately"} {
		t.Run(variant, func(t *testing.T) {
			b, stub, admin, member := adminClearBot(t, 2)
			k := chatKey(groupChatID)
			const text = "M97: sent between the admin's two clears"
			arm, entered, release := holdFirstDelete(t, b)
			aDone := make(chan struct{})
			atStore(t, b, text, func() {
				arm()
				go func() {
					defer close(aDone)
					b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 100, admin, "/clear 7001 -100500"))
				}()
				select { // A's cutoff is held; its delete waits
				case <-entered:
				case <-time.After(10 * time.Second):
				}
				if variant == "the second sent in the group" {
					b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 90, admin, "/clear 7001 -100500"))
				} else {
					b.handleUpdate(context.Background(), nil, privateCommand(admin, 20, "/clear 7001 -100500"))
				}
			})

			b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 97, member, text))
			close(release)
			<-aDone
			waitAllIdle(t, b)

			assert.NotContains(t, memoryIn(b, k), text, "A's clear deleted it: it never joins")
			assert.False(t, liveRow(t, b, text), "A's delete took its row")
			assert.Zero(t, requestsEndingWith(t, stub, text), "not answered")
		})
	}
}

// Blind P1b: the same two forms on a load. The group's memory is not loaded
// when A (100) runs; B (90) runs while A's delete is on its way, and the
// group then loads: the member's message sent as 97, which A deleted, does
// not load.
func TestClear_TwoAdminFormsHandledOutOfOrderKeepWhatTheFirstDeletedFromLoading(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, admin, member := adminClearBot(t, 1)
	k := chatKey(groupChatID)
	const text = "M97: sent between the admin's two clears"
	joinedQuestion(t, b, k, member, 97, text)
	dropMemory(b, k)
	arm, entered, release := holdFirstDelete(t, b)
	arm()
	aDone := make(chan struct{})
	go func() {
		defer close(aDone)
		b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 100, admin, "/clear 7001 -100500"))
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("A's delete never started")
	}
	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 90, admin, "/clear 7001 -100500"))
	dropMemory(b, k)
	assert.NotContains(t, memoryIn(b, k), text, "loaded while A's delete is on its way: A's clear still holds")
	close(release)
	<-aDone
	waitAllIdle(t, b)
	assert.NotContains(t, memoryIn(b, k), text)
	assert.False(t, liveRow(t, b, text), "A's delete took its row")
}

// A failed form A (100) followed by a form B (90) whose delete succeeds:
// A's clear stays held for the process's life, so the member's message sent
// as 97, which A's delete missed and B does not reach (sent after B's
// command), is still refused a day on: at its load, and at its join.
func TestClear_AFailedAdminFormStaysHeldPastALaterOne(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const text = "M97: sent between the admin's two clears"
	clears := func(t *testing.T, b *Bot, admin *models.User) {
		t.Helper()
		arm := failAllDeletes(t, b.db)
		arm.Store(true)
		b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 100, admin, "/clear 7001 -100500"))
		arm.Store(false)
		require.True(t, storedAnywhere(t, b, text), "A's delete failed")
		b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 90, admin, "/clear 7001 -100500"))
		advance(b, clearKeep+time.Minute)
		b.sweepClears()
	}
	t.Run("at its load", func(t *testing.T) {
		b, _, admin, member := adminClearBot(t, 1)
		_ = captureErrors(t)
		k := chatKey(groupChatID)
		joinedQuestion(t, b, k, member, 97, text)
		dropMemory(b, k)
		clears(t, b, admin)
		dropMemory(b, k)
		assert.NotContains(t, memoryIn(b, k), text, "A's failed clear still holds a day on")
	})
	t.Run("at its join", func(t *testing.T) {
		b, stub, admin, member := adminClearBot(t, 1)
		_ = captureErrors(t)
		k := chatKey(groupChatID)
		atStore(t, b, text, func() { clears(t, b, admin) })
		b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 97, member, text))
		waitAllIdle(t, b)
		assert.NotContains(t, memoryIn(b, k), text, "A's failed clear still holds a day on")
		assert.Zero(t, requestsEndingWith(t, stub, text), "not answered")
	})
}

// groupSent is an admin's form sent in the group as Telegram message id.
func groupSent(id int) clearSent {
	return clearSent{chat: chatConn{chatID: groupChatID}, msgID: id}
}

// inGroup is the member's message stored as row id, sent in the group as
// Telegram message sent.
func inGroup(id uint, sent int) Message {
	return Message{ID: id, ChatID: groupChatID, UserID: 7001, IsUser: true, TelegramMessageID: sent}
}

// inOtherGroup is the member's message stored as row id in another group,
// where every clear here was sent elsewhere.
func inOtherGroup(id uint) Message {
	return Message{ID: id, ChatID: otherGroupID, UserID: 7001, IsUser: true, TelegramMessageID: 3}
}

// Each held clear reaches by its own cutoff and command, and a /clear_hard
// by its own: a soft clear handled after a /clear_hard leaves the
// /clear_hard's reach as it was, and the other way round. In the chat its
// command was sent in, a clear also takes what was sent before it, stored
// after its cutoff (blind G1 F3).
func TestHeldClears_EachClearReachesByItsOwnCutoffAndCommand(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	hard := heldClear{cutoff: 50, low: 50, sent: groupSent(100), hard: true}
	soft := heldClear{cutoff: 60, low: 60, sent: groupSent(90)}
	for _, held := range []heldClears{{hard, soft}, {soft, hard}} {
		assert.True(t, held.reaches(inGroup(45, 97)), "sent before the /clear_hard's command, at or below its cutoff")
		assert.True(t, held.reachesHard(inGroup(45, 97)), "the /clear_hard deleted it")
		assert.True(t, held.reachesHard(inGroup(55, 97)), "sent before the /clear_hard's command, stored after its cutoff")
		assert.True(t, held.reaches(inOtherGroup(55)), "in another chat: the soft clear's cutoff")
		assert.False(t, held.reachesHard(inOtherGroup(55)), "above the /clear_hard's cutoff: softly")
		assert.False(t, held.reaches(inOtherGroup(65)), "above both cutoffs")
		assert.True(t, held.reaches(inGroup(45, 95)), "sent after the soft clear's command, before the /clear_hard's")
		assert.False(t, held.reaches(inGroup(45, 101)), "sent after both commands")
	}
	later := heldClear{cutoff: 60, low: 60, sent: groupSent(90), hard: true}
	assert.True(t, heldClears{hard, later}.reachesHard(inGroup(45, 97)), "two of /clear_hard: the older's reach as it was")
}

// A clear is held for clearKeep after it, and for good once its delete
// failed; failing one clear leaves the others as they are.
func TestHeldClears_AClearIsHeldADayOrForGoodOnceItsDeleteFailed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	held, _ := heldClears{}.with(heldClear{cutoff: 10, low: 10, at: 0}, 0)
	held, _ = held.with(heldClear{cutoff: 20, low: 20, at: time.Hour}, time.Hour)
	held.fail(10, false)
	assert.Equal(t, []bool{true, false}, []bool{held[0].failed, held[1].failed}, "only the failed clear's")
	held = held.live(clearKeep + 2*time.Hour)
	require.Len(t, held, 1, "the other a day on: dropped")
	assert.Equal(t, uint(10), held[0].cutoff, "the failed one: kept")
	held, _ = held.with(heldClear{cutoff: 30, low: 30, at: 3 * clearKeep}, 3*clearKeep)
	assert.Len(t, held, 2, "still kept as another is added")
}

// Past maxHeldClears, two clears of one kind merge into one that reaches
// everything either reached: the two oldest sent in one chat (or in none)
// if there are such, else the two oldest; a /clear_hard never merges with a
// soft clear. A clear that fails once merged fails the merged one.
func TestHeldClears_PastTheBoundTwoMergeAndReachWhatEitherReached(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	elsewhere := clearSent{chat: chatConn{chatID: otherGroupID}, msgID: 5}
	var held heldClears
	add := func(h heldClear) bool {
		h.low = h.cutoff
		var merged bool
		held, merged = held.with(h, 0)
		return merged
	}
	require.False(t, add(heldClear{cutoff: 40, sent: groupSent(100)})) // A: handled first
	require.False(t, add(heldClear{cutoff: 70, sent: elsewhere}))      // in another chat
	require.False(t, add(heldClear{cutoff: 75, hard: true}))           // a /clear_hard sent privately
	require.False(t, add(heldClear{cutoff: 60, sent: groupSent(90)}))  // B: handled after A
	for c := uint(80); len(held) < maxHeldClears; c++ {
		require.False(t, add(heldClear{cutoff: c, sent: clearSent{chat: chatConn{chatID: int64(c)}, msgID: 1}}))
	}
	before := slices.Clone(held)
	require.True(t, add(heldClear{cutoff: 200, sent: clearSent{chat: chatConn{chatID: 9}, msgID: 1}}), "one past the bound")
	require.Len(t, held, maxHeldClears)
	assert.Equal(t, heldClear{cutoff: 60, low: 40, sent: groupSent(100)}, held[0], "A and B, sent in one chat: the higher cutoff, the later command")
	assert.Equal(t, before[1:3], held[1:3], "the others as they were")
	for _, m := range []Message{inGroup(35, 97), inGroup(55, 85), inGroup(35, 99), inGroup(55, 95), inGroup(75, 95), inOtherGroup(50),
		inGroup(55, 101), inOtherGroup(65), {ID: 50, ChatID: groupChatID, UserID: 7001, IsUser: true}} {
		assert.Equal(t, before[0].reaches(m) || before[3].reaches(m), held[0].reaches(m), "the merged clear reaches what A or B did: %+v", m)
	}
	assert.True(t, held[0].reaches(inGroup(75, 95)), "sent before A's command, stored after both cutoffs")
	assert.False(t, held[0].reaches(inGroup(55, 101)), "sent after both")

	held.fail(40, false)
	assert.True(t, held[0].failed, "A failed: the merged clear holding it")
	assert.False(t, held[2].failed, "a /clear_hard: another kind")

	held = nil
	for c := uint(1); c <= maxHeldClears; c++ {
		require.False(t, add(heldClear{cutoff: c * 10, sent: clearSent{chat: chatConn{chatID: int64(c)}, msgID: 1}, hard: c == 1}))
	}
	before = slices.Clone(held)
	require.True(t, add(heldClear{cutoff: 5, sent: clearSent{chat: chatConn{chatID: 99}, msgID: 1}}))
	assert.Equal(t, heldClear{cutoff: 30, low: 20}, held[1], "no two sent in one chat: the two oldest soft ones, by the cutoff alone")
	assert.True(t, held[0].hard, "the /clear_hard stays apart")
	late := Message{ID: 25, ChatID: 3, UserID: 7001, IsUser: true, TelegramMessageID: 7}
	assert.False(t, before[1].reaches(late) || before[2].reaches(late))
	assert.True(t, held[1].reaches(late), "what the merge can refuse that neither did: sent after the command of the chat it is in")
}

// More than maxHeldClears of an admin's forms for one user: the merge is
// logged once, with the bot's prefix.
func TestHeldClears_AMergeIsLoggedOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	logged := captureInfo(t)
	for range maxHeldClears {
		_, err := b.beginUserClear(userClear{userID: 7001})
		require.NoError(t, err)
	}
	assert.NotContains(t, logged.String(), "merged")
	_, err := b.beginUserClear(userClear{userID: 7001})
	require.NoError(t, err)
	line := fmt.Sprintf("[%s] more than %d clears of user 7001's messages held for chat 0 (0: every chat): two merged into one", b.config.ID, maxHeldClears)
	assert.Equal(t, 1, strings.Count(logged.String(), line))
	assert.Len(t, b.allChatsCutoffs[7001], maxHeldClears)
}
