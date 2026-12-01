package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// L1 (H3, EXT-4): a conversation's memory is unloaded once idle (an hour
// unused, nothing in flight) or past the cap (the least recently used of
// those not in flight), and loads again as it was: the same context, marks,
// stand-down and clears.

// loaded reports whether conversation k's memory is loaded.
func loaded(b *Bot, k convKey) bool {
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	return b.chatMemories[k] != nil
}

// memoryState is what a memory holds that a reload must reproduce, by row
// id where its sequences are renumbered: each message, what it answers and
// how, the newest answered message, the stand-down boundary, the clears.
func memoryState(b *Bot, k convKey) string {
	mem := b.getOrCreateChatMemory(k)
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	answered := mem.answeredThrough.Load()
	var answeredID uint
	s := ""
	for _, m := range mem.Messages {
		s += fmt.Sprintf("%d %v %q role=%s stood=%d tg=%d %v files=%v maybe=%v\n", m.ID, m.IsUser, m.Text, m.UserRole, m.StoodDownBy,
			m.TelegramMessageID, m.TelegramMessageIDs, m.ImageFileIDs, m.PossiblyDelivered)
		if m.Seq <= answered {
			answeredID = m.ID
		}
	}
	return s + fmt.Sprintf("answered through %d, hand reply %d, cleared %d %v %v %v %v\n", answeredID, mem.handReplyID,
		mem.clearedThrough, mem.sentClear, mem.userCutoffs, mem.clearedBefore, mem.userClearedBefore)
}

// idleAll has every memory of b go unused for longer than its idle time,
// and sweeps.
func idleAll(b *Bot) int {
	advance(b, 2*memoryIdle)
	return b.sweepIdleMemories()
}

func TestEviction_AnIdleMemoryReloadsTheSameContextMarksAndStandDown(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream(), candleFarmStream(), candleFarmStream())
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	// A Business conversation: answered questions, an aside notice, a
	// customer message the owner answered by hand (D1), the customer's own
	// clear of an early message with its mark, a photo whose upload was
	// stripped, and more than a window of history.
	b.handleUpdate(context.Background(), nil, businessText("bc1", 10, customer, "CUSTOMER: an early question"))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 20, customer, "/clear"))
	waitAllIdle(t, b)
	for i := 0; i < 12; i++ {
		k := shopChat
		m := b.createMessage(k, customer.ID, "customer", "user", fmt.Sprintf("CUSTOMER: question %d", i), true)
		m.TelegramMessageID = 30 + 2*i
		require.NoError(t, b.storeMessage(&m))
		_, ok := b.joinConversation(m)
		require.True(t, ok)
		answerIn(t, b, k, fmt.Sprintf("reply %d", i))
	}
	join := func(m Message) Message {
		require.NoError(t, b.storeMessage(&m))
		held, ok := b.joinConversation(m)
		require.True(t, ok)
		return held
	}
	byOwner := b.createMessage(shopChat, customer.ID, "customer", "user", "CUSTOMER: answered by the owner", true)
	byOwner.TelegramMessageID = 80
	join(byOwner)
	b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 81,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: &models.User{ID: testShopID}, BusinessConnectionID: "bc1",
		Text: "OWNER: I'll handle this"}})
	waitAllIdle(t, b)
	photo := b.createMessage(shopChat, customer.ID, "customer", "user", "a photo", true)
	photo.TelegramMessageID, photo.TelegramMessageIDs, photo.ImageFileIDs = 82, []int{82, 83}, []string{"f-stripped", "f-kept"}
	photo = join(photo)
	b.stripDeadFileIDFromMemory(shopChat, "f-stripped") // as a self-heal strips a dead upload
	_, err := b.stripUploads(photo.ID, map[string]bool{"f-stripped": true})
	require.NoError(t, err)
	before := memoryState(b, shopChat)
	require.Contains(t, before, "OWNER: I'll handle this")
	require.Contains(t, before, "stood=81", "the customer's message stands down")
	require.Contains(t, before, "files=[f-kept]")
	require.Contains(t, before, "hand reply 81")

	require.Positive(t, idleAll(b))
	require.False(t, loaded(b, shopChat), "idle: unloaded")
	assert.Equal(t, before, memoryState(b, shopChat), "reloaded as it was")

	// The customer's clear still covers a message sent before it, handled
	// only now (its mark kept while the memory was unloaded).
	require.Positive(t, idleAll(b))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 15, customer, "CUSTOMER: SENT-BEFORE-THE-CLEAR"))
	waitAllIdle(t, b)
	var live int64
	require.NoError(t, b.db.Model(&Message{}).Where("text = ?", "CUSTOMER: SENT-BEFORE-THE-CLEAR").Count(&live).Error)
	assert.Zero(t, live, "cleared as its clear's sibling")
	assert.NotContains(t, memoryIn(b, shopChat), "CUSTOMER: SENT-BEFORE-THE-CLEAR")

	// So does a message that stays aside (media the bot does not read),
	// handled while its memory is unloaded, before anything loads it.
	require.Positive(t, idleAll(b))
	b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 16,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
		Document: &models.Document{FileID: "doc"}}})
	waitAllIdle(t, b)
	require.NoError(t, b.db.Model(&Message{}).Where("telegram_message_id = ? AND chat_id = ?", 16, customer.ID).Count(&live).Error)
	assert.Zero(t, live, "an aside message sent before the clear is cleared too")
}

func TestEviction_AConversationInFlightIsNeverUnloaded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	k := func(chat int64) convKey { return chatKey(chat) }
	for chat := int64(1); chat <= 8; chat++ {
		storeUserText(t, b, chat, "hello")
	}
	turn, _, ok := b.beginTextTurn(textReq(1), b.newestAnswerableSeqInChat(k(1)))
	require.True(t, ok)
	b.config.DebounceMs = 60000
	b.bufferIntake(textReq(2))
	b.intakeBuffersMu.Lock()
	b.markTextOnWayLocked(k(3), 1)
	b.intakeBuffersMu.Unlock()
	b.turnsMu.Lock()
	b.waitForChatLocked(k(4), &mediaWaiter{})
	b.turnsMu.Unlock()
	release := b.hold(k(5)) // an update, a deferred restart
	storeUserText(t, b, 9, "hello")
	album := &models.Message{ID: 900, Chat: models.Chat{ID: 9, Type: models.ChatTypePrivate}, From: &models.User{ID: 9},
		MediaGroupID: "g", Photo: []models.PhotoSize{{FileID: "f", Width: 1, Height: 1}}}
	b.bufferAlbumItem(context.Background(), album, targetFor(album, ""), 9, "", "", "", false, "", 0)
	_, clearDone, err := b.beginClearHolding(func(convKey) bool { return false }, k(6), clearMark{})
	require.NoError(t, err)

	idleAll(b)
	for chat := int64(1); chat <= 6; chat++ {
		assert.True(t, loaded(b, k(chat)), "chat %d in flight: kept", chat)
	}
	assert.True(t, loaded(b, k(9)), "an album being buffered: kept")
	assert.False(t, loaded(b, k(7)), "idle: unloaded")
	assert.False(t, loaded(b, k(8)))

	b.finishTurn(turn)
	stopPendingTimers(b)
	b.intakeBuffersMu.Lock()
	b.landTextLocked(k(3), 1)
	b.intakeBuffersMu.Unlock()
	b.turnsMu.Lock()
	delete(b.mediaWaiters, k(4))
	b.turnsMu.Unlock()
	release()
	clearDone(true)
	idleAll(b)
	for chat := int64(1); chat <= 6; chat++ {
		assert.False(t, loaded(b, k(chat)), "chat %d no longer in flight: unloaded", chat)
	}
}

func TestEviction_ABurstOfTwentyThousandConversationsStaysWithinTheCap(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	held := chatKey(424242)
	release := b.hold(held)
	defer release()
	b.getOrCreateChatMemory(held)
	for chat := int64(1); chat <= 20000; chat++ {
		b.getOrCreateChatMemory(chatKey(chat))
		advance(b, time.Millisecond) // each used after the one before
	}
	b.chatMemoriesMu.RLock()
	n := len(b.chatMemories)
	_, kept := b.chatMemories[held]
	_, newest := b.chatMemories[chatKey(20000)]
	_, oldest := b.chatMemories[chatKey(1)]
	b.chatMemoriesMu.RUnlock()
	assert.LessOrEqual(t, n, memoryCap, "within the cap")
	assert.True(t, kept, "the one in flight is kept, however old")
	assert.True(t, newest, "the most recently used are kept")
	assert.False(t, oldest, "the least recently used went first")
}

// A memory whose clear's delete failed keeps it for the process's life:
// never unloaded, as the rows it meant to delete are still there.
func TestEviction_AFailedClearsMemoryIsNeverUnloaded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	storeUserText(t, b, 9101, "CLEARED-BUT-UNDELETED")
	_, release, err := b.beginClearHolding(func(convKey) bool { return false }, chatKey(9101), clearMark{})
	require.NoError(t, err)
	release(false) // its delete failed: the row is still there
	idleAll(b)
	assert.True(t, loaded(b, chatKey(9101)), "kept")
	assert.Empty(t, memoryTexts(b, 9101), "and its row never comes back")
}

// A clear's cutoff kept while its memory is unloaded still keeps a row it
// covers out of the reload while the clear's delete runs; and a bot-wide
// cutoff expires a day after its clear, once its delete is done, unless it
// failed.
func TestEviction_ClearStateIsKeptWhileItDecidesAndDroppedAfter(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	row := storeUserText(t, b, 9201, "PENDING-DELETE")
	cutoff, release, err := b.beginClearHolding(func(convKey) bool { return false }, chatKey(9201), clearMark{})
	require.NoError(t, err)
	release(true) // as if its delete ran on, its hold released
	idleAll(b)
	require.False(t, loaded(b, chatKey(9201)))
	assert.Empty(t, memoryTexts(b, 9201), "its kept cutoff filters the row still there")
	require.GreaterOrEqual(t, cutoff, row.ID)

	_, err = b.beginUserClear(userClear{userID: 555, chatID: 9201})
	require.NoError(t, err)
	_, err = b.beginUserClear(userClear{userID: 556})
	require.NoError(t, err)
	b.userClearFailed(userClear{userID: 556}, b.allChatsCutoffs[556].cutoff)
	idleAll(b) // the memory unloaded again, its clear state kept
	advance(b, clearKeep+time.Minute)
	b.sweepClears()
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	assert.NotContains(t, b.chatCutoffs, chatUser{chatID: 9201, userID: 555}, "a day on, its delete done: dropped")
	assert.Contains(t, b.allChatsCutoffs, int64(556), "its delete failed: kept")
	assert.NotContains(t, b.keptClears, chatKey(9201), "the unloaded memory's clear state, a day on: dropped")
}

// An edit of a message whose memory is unloaded is applied as it would have
// been: its memory loads, and memory and row hold the new text; one of a
// message the window moved past corrects its row. Both mark the database
// erased.
func TestEviction_AnEditOfAnUnloadedOrTrimmedMessageCorrectsIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	k := chatKey(ownerChat)
	b.getOrCreateChatMemory(k)
	m := b.createMessage(k, owner.ID, "owner", "user", "OLD TEXT", true)
	m.TelegramMessageID = 77
	require.NoError(t, b.storeMessage(&m))
	_, ok := b.joinConversation(m)
	require.True(t, ok)
	answerInTurn(t, b, ownerChat, "a reply")
	idleAll(b)
	require.False(t, loaded(b, k))
	b.walErased().Store(false)
	edit := &models.Update{EditedMessage: &models.Message{ID: 77, Chat: models.Chat{ID: ownerChat, Type: models.ChatTypePrivate}, From: owner, Text: "NEW TEXT"}}
	b.handleUpdate(context.Background(), nil, edit)
	assert.Equal(t, []string{"NEW TEXT", "a reply"}, memoryTexts(b, ownerChat))
	assert.True(t, storedAnywhere(t, b, "NEW TEXT"))
	assert.False(t, storedAnywhere(t, b, "OLD TEXT"))
	assert.True(t, b.walErased().Load(), "the old text marked erased")

	for i := 0; i < 2*b.memorySize; i++ { // the window moves past it
		storeUserText(t, b, ownerChat, fmt.Sprintf("later %d", i))
	}
	b.handleUpdate(context.Background(), nil, &models.Update{EditedMessage: &models.Message{ID: 77,
		Chat: models.Chat{ID: ownerChat, Type: models.ChatTypePrivate}, From: owner, Text: "NEWER TEXT"}})
	assert.True(t, storedAnywhere(t, b, "NEWER TEXT"), "its row corrected though memory no longer holds it")
	assert.NotContains(t, memoryTexts(b, ownerChat), "NEWER TEXT")
}

// A burst of 20,000 stranger Business connections keeps the bot's records
// of them, and the refusals it logged, within strangerConnCap.
func TestEviction_StrangerConnectionsStayBounded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	for i := 0; i < 3000; i++ {
		id := fmt.Sprintf("stranger-%d", i)
		b.handleBusinessConnection(&models.BusinessConnection{ID: id, User: models.User{ID: int64(90000 + i)}, IsEnabled: true,
			Rights: fullBusinessRights()}, int64(i+1))
		b.logRefusedOnce(id, int64(90000+i))
	}
	b.businessConnsMu.Lock()
	defer b.businessConnsMu.Unlock()
	assert.LessOrEqual(t, len(b.businessConns), strangerConnCap+1, "the cache: at most the cap, and the shop's")
	assert.LessOrEqual(t, len(b.businessRefused), strangerConnCap)
	assert.LessOrEqual(t, len(b.businessStrangers), strangerConnCap)
}

// M9 (H-B2 r2, scoped F6): over the cap with most memories in flight, a
// load reruns the cap pass only once the count has risen by its margin
// since a pass that could not reach the low water mark, or after the next
// tidy tick; and a pass logs only when it unloaded something, or once a
// minute.

// overTheCapInFlight is a bot with a cap of 10 (low water 5) and 12
// memories held in flight, the cap pass stuck at 11; and the count of
// memories loaded, of cap pass logs, and the holds' release.
func overTheCapInFlight(t *testing.T) (b *Bot, count, passLogs func() int, release func()) {
	t.Helper()
	b, _ = historyTestBot(t, nil)
	logs := captureInfo(t)
	b.memoryCap, b.memoryLowWater = 10, 5
	passLogs = func() int {
		return strings.Count(logs.String(), "conversation memories unloaded, the least recently used")
	}
	count = func() int {
		b.chatMemoriesMu.RLock()
		defer b.chatMemoriesMu.RUnlock()
		return len(b.chatMemories)
	}
	var releases []func()
	for chat := int64(1); chat <= 12; chat++ {
		releases = append(releases, b.hold(chatKey(chat)))
		b.getOrCreateChatMemory(chatKey(chat))
	}
	release = func() {
		for _, r := range releases {
			r()
		}
	}
	return b, count, passLogs, release
}

func TestEviction_OverTheCapInFlightAPassRunsAgainOnlyPastItsMargin(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, count, passLogs, release := overTheCapInFlight(t)
	for chat := int64(13); chat <= 110; chat++ { // not in flight, but no pass runs to see it
		b.getOrCreateChatMemory(chatKey(chat))
	}
	assert.Equal(t, 110, count(), "no pass since the one at 11, which could unload nothing")
	assert.Equal(t, 1, passLogs(), "logged once, unloading nothing")
	b.getOrCreateChatMemory(chatKey(111)) // the margin reached
	assert.Equal(t, 13, count(), "the pass runs again: all but those in flight and the fresh one")
	assert.Equal(t, 2, passLogs())

	// Stuck at 13 again; once the holds go, the pass at the margin gets to
	// the low water mark, and the next ones run as before.
	release()
	for chat := int64(112); chat <= 211; chat++ {
		b.getOrCreateChatMemory(chatKey(chat))
	}
	assert.Equal(t, 5, count(), "the pass at 113 got down to the low water mark")
	for chat := int64(212); chat <= 217; chat++ {
		b.getOrCreateChatMemory(chatKey(chat))
	}
	assert.Equal(t, 5, count(), "no longer stuck: the pass runs as the cap is passed")
}

func TestEviction_OverTheCapInFlightThePassRunsAgainAfterATick(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, count, passLogs, release := overTheCapInFlight(t)
	var holds []func()
	load := func(chat int64) {
		holds = append(holds, b.hold(chatKey(chat)))
		b.getOrCreateChatMemory(chatKey(chat))
	}
	for chat := int64(13); chat <= 20; chat++ {
		load(chat)
	}
	advance(b, time.Minute)
	load(21)
	assert.Equal(t, 1, passLogs(), "no pass since the one at 11, though a minute went by")
	b.sweepState() // the tidy tick
	load(22)
	assert.Equal(t, 2, passLogs(), "after the tick, the next load runs the pass: a minute on, it logs, unloading nothing")
	b.sweepState()
	load(23)
	assert.Equal(t, 2, passLogs(), "a pass unloading nothing logs once a minute at most")

	release()
	for _, h := range holds {
		h()
	}
	b.sweepState()
	b.getOrCreateChatMemory(chatKey(24))
	assert.Equal(t, 5, count(), "nothing in flight: the pass gets down to the low water mark")
	assert.Equal(t, 3, passLogs(), "and logs what it unloaded")
}
