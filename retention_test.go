package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

// B1-2 (H3): an hourly sweep deletes, for good, each bot's messages older
// than its retention_days (90 by default; 0 keeps them for good), their
// Files API uploads through the cleanup job, chunk by chunk, a bounded
// number a run. Memory follows, keeping I1-I4.

const day = 24 * time.Hour

// rowAged stores a row of conversation k, from userID (0: the bot's), age
// before b's clock, created and stamped in zone (nil: UTC), with uploads
// files.
func rowAged(t *testing.T, b *Bot, k convKey, userID int64, text string, age time.Duration, zone *time.Location, files ...string) Message {
	t.Helper()
	if zone == nil {
		zone = time.UTC
	}
	m := b.createMessage(k, userID, "someone", "user", text, userID != 0)
	m.Timestamp = b.clock.Now().Add(-age).In(zone)
	m.CreatedAt = m.Timestamp
	m.ImageFileIDs = files
	require.NoError(t, b.storeMessage(&m))
	return m
}

// requireGone checks that each of rows is gone for good, and requireKept
// that each is still stored.
func requireGone(t *testing.T, b *Bot, rows ...Message) {
	t.Helper()
	for _, r := range rows {
		stored, _ := rowExists(t, b, r.ID)
		assert.False(t, stored, "%q is gone for good", r.Text)
	}
}

func requireKept(t *testing.T, b *Bot, rows ...Message) {
	t.Helper()
	for _, r := range rows {
		stored, _ := rowExists(t, b, r.ID)
		assert.True(t, stored, "%q stays", r.Text)
	}
}

// Old rows go for good, whatever they are (a customer's, the bot's, an
// aside notice, one a /clear deleted softly, one from before rows carried
// their conversation), each by the instant its stamp names, whatever zone
// it was written in; their uploads go through the cleanup job, the row kept
// blank until then. Newer rows, another bot's rows and the owner's record
// stay. A second sweep finds nothing more to do.
func TestRetention_OldRowsGoWithTheirUploads(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	liftFilesPace(b)
	cutoff := 90 * day
	east, west := time.FixedZone("UTC+14", 14*3600), time.FixedZone("UTC-12", -12*3600)

	oldText := rowAged(t, b, shopChat, customer.ID, "OLD customer text", cutoff+time.Hour, nil)
	oldReply := rowAged(t, b, shopChat, 0, "OLD bot reply", cutoff+time.Hour, nil)
	oldNotice := rowAged(t, b, shopChat, 0, "OLD aside notice", cutoff+time.Hour, nil)
	require.NoError(t, b.db.Model(&Message{}).Where("id = ?", oldNotice.ID).Update("aside", true).Error)
	oldSoft := rowAged(t, b, shopChat, customer.ID, "OLD softly cleared", cutoff+time.Hour, nil)
	require.NoError(t, b.db.Delete(&Message{}, oldSoft.ID).Error)
	oldPhoto := rowAged(t, b, shopChat, customer.ID, "OLD photo caption", cutoff+time.Hour, nil, "f-old")
	legacy := legacyRow(t, b, customer.ID, customer.ID, true, "OLD legacy row", "f-legacy")
	legacyAt := b.clock.Now().Add(-cutoff - time.Hour).UTC()
	require.NoError(t, b.db.Model(&Message{}).Where("id = ?", legacy.ID).
		Updates(map[string]any{"timestamp": legacyAt, "created_at": legacyAt}).Error)
	oldEast := rowAged(t, b, shopChat, customer.ID, "OLD, stamped at UTC+14", cutoff+time.Hour, east)
	newWest := rowAged(t, b, shopChat, customer.ID, "NEW, stamped at UTC-12", cutoff-time.Hour, west)
	newText := rowAged(t, b, shopChat, customer.ID, "NEW customer text", day, nil, "f-new")
	other := rowAged(t, b, shopChat, customer.ID, "OLD row of another bot", cutoff+day, nil)
	require.NoError(t, b.db.Model(&Message{}).Where("id = ?", other.ID).Update("bot_id", b.botID+1).Error)
	var users int64
	require.NoError(t, b.db.Model(&User{}).Count(&users).Error)

	swept, more := b.sweepRetention(context.Background())

	assert.Equal(t, 7, swept)
	assert.False(t, more)
	requireGone(t, b, oldText, oldReply, oldNotice, oldSoft, oldEast)
	requireKept(t, b, newWest, newText, other)
	assert.False(t, storedAnywhere(t, b, "OLD photo caption"), "a row with uploads loses its text at once")
	assert.False(t, storedAnywhere(t, b, "OLD legacy row"))
	kept := albumRow(t, b, oldPhoto.ID)
	require.Equal(t, oldPhoto.ID, kept.ID, "and is kept, deleted, until its upload is")
	assert.True(t, kept.DeletedAt.Valid)
	assert.ElementsMatch(t, []string{"f-old", "f-legacy"}, fileIDsOf(pendingDeletes(t, b)), "their uploads are handed to the cleanup job")
	var usersAfter int64
	require.NoError(t, b.db.Model(&User{}).Count(&usersAfter).Error)
	assert.Equal(t, users, usersAfter, "the owner's record stays")

	swept, _ = b.sweepRetention(context.Background())
	assert.Zero(t, swept, "a row kept for its uploads is not swept again")
	assert.Len(t, pendingDeletes(t, b), 2)

	done, _ := b.runFileCleanup(context.Background())
	assert.Equal(t, 2, done)
	assert.ElementsMatch(t, []string{"/v1/files/f-old", "/v1/files/f-legacy"}, stub.deletedFiles())
	for _, id := range []uint{oldPhoto.ID, legacy.ID} {
		stored, _ := rowExists(t, b, id)
		assert.False(t, stored, "the kept row goes with its upload")
	}
}

// Blind HB1 #2 and scoped F1 inverted: a row goes by its age, not only by
// its stamp. A photo that joins memory before a text that came after its
// ticket is stamped a microsecond after the message before its slot
// (replyStamp): in a quiet chat, months ago. Created just now, it and its
// upload stay through the sweep.
func TestRetention_AFreshMessageStampedOldIsKept(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := setupBotForTest(t, 123)
	useAnthropicStub(b, stub)
	liftFilesPace(b)
	ctx := context.Background()
	k := chatKey(groupChatID)
	age := 90*day - time.Hour // a quiet group, its last exchange 89 days and 23 hours ago
	for _, m := range []Message{
		b.createMessage(k, alice.ID, alice.Username, "user", "OLD question", true),
		b.createMessage(k, 0, "", "assistant", "OLD answer", false),
	} {
		m.Timestamp = b.clock.Now().Add(-age).UTC()
		m.CreatedAt = m.Timestamp
		require.NoError(t, b.storeMessage(&m))
		age -= time.Minute
	}
	b.getOrCreateChatMemory(k)
	msg := &models.Message{ID: 900, Chat: models.Chat{ID: groupChatID, Type: models.ChatTypeSupergroup}, From: mallory,
		Caption: "FRESH PHOTO", Photo: []models.PhotoSize{{FileID: "p900", Width: 1, Height: 1}}}
	to := targetFor(msg, "")
	row, err := b.storePhotoArrival(msg, to)
	require.NoError(t, err)
	row, recorded, err := b.recordMedia(row, mediaRecord{images: []string{"file_fresh"}, items: []int{900}})
	require.NoError(t, err)
	require.True(t, recorded)
	media, ok := b.beginMediaTurn(ctx, to, mallory.ID, row) // the photo's ticket...
	require.True(t, ok)
	fresh := storeTextFrom(t, b, groupChatID, alice, "FRESH text from alice") // ...and a text that joins before it does
	joined, outcome := b.joinMedia(row, &media)
	require.Equal(t, joinOK, outcome)
	b.endTurn(media.turn)
	require.True(t, joined.Timestamp.Before(b.clock.Now().Add(-89*day)), "the photo is stamped by its place, months ago")

	advance(b, 2*time.Hour)
	swept, _ := b.sweepRetention(ctx)

	assert.Equal(t, 2, swept, "only the old exchange goes")
	requireKept(t, b, row, fresh)
	assert.True(t, storedAnywhere(t, b, "FRESH PHOTO"))
	assert.Empty(t, pendingDeletes(t, b), "and the photo keeps its upload")
}

// seedOldHistory stores, in conversation k, an exchange age old and then
// userID's question no reply followed (a failed delivery, a shutdown mid
// turn), joined, as a conversation that went quiet that long ago.
func seedOldHistory(t *testing.T, b *Bot, k convKey, userID int64, age time.Duration) {
	t.Helper()
	at := b.clock.Now().Add(-age).UTC()
	q := b.createMessage(k, userID, "someone", "user", "OLD question", true)
	q.Timestamp, q.CreatedAt, q.AnsweredOn = at, at, &at
	require.NoError(t, b.storeMessage(&q))
	r := b.createMessage(k, 0, "", "assistant", "OLD answer", false)
	r.Timestamp, r.CreatedAt = at.Add(time.Second), at.Add(time.Second)
	require.NoError(t, b.storeMessage(&r))
	u := b.createMessage(k, userID, "someone", "user", "OLD unanswered", true)
	u.Timestamp, u.CreatedAt = at.Add(2*time.Second), at.Add(2*time.Second)
	require.NoError(t, b.storeMessage(&u))
}

// Scoped P1d inverted: the first message after a restart, its memory not
// loaded yet, is a sticker, in a conversation whose history ends with a
// question no reply followed. A day later the sweep keeps the sticker and
// its reply, however old the history (89.5 days, the steady state; 100, the
// first start after the upgrade).
func TestRetention_TheFirstStickerAfterARestartIsKept(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, age := range map[string]time.Duration{"history 89.5 days old": 89*day + 12*time.Hour, "history 100 days old": 100 * day} {
		t.Run(name, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			b, _, _ := mediaTestBot(t, stub)
			b.config.DebounceMs = 0
			liftFilesPace(b)
			k := convKey{chatID: ownerChat}
			seedOldHistory(t, b, k, owner.ID, age)
			require.Nil(t, b.loadedChatMemory(k), "memory not loaded yet, as after a restart")

			b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{
				ID: 30, From: owner, Chat: models.Chat{ID: ownerChat, Type: models.ChatTypePrivate},
				Sticker: &models.Sticker{FileID: "s", Emoji: "😀"}}})
			waitIdle(t, b, ownerChat)
			require.Len(t, stub.requestBetas(), 1, "the sticker is answered")
			sticker := storedRow(t, b, ownerChat, "Sent a sticker: 😀")
			var reply Message
			require.NoError(t, b.db.Where("chat_id = ? AND is_user = ? AND id > ?", ownerChat, false, sticker.ID).First(&reply).Error)

			advance(b, day)
			b.sweepRetention(context.Background())

			requireKept(t, b, sticker, reply)
		})
	}
}

// fileIDsOf is the file ids of cleanups.
func fileIDsOf(cleanups []FileCleanup) []string {
	ids := make([]string, 0, len(cleanups))
	for _, c := range cleanups {
		ids = append(ids, c.FileID)
	}
	return ids
}

// retention_days 0 keeps every message for good; with no retention_days the
// bot keeps 90 days.
func TestRetention_ZeroKeepsEverything(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	ancient := rowAged(t, b, shopChat, customer.ID, "ten years old", 3650*day, nil, "f-ancient")
	zero := 0
	b.config.RetentionDays = &zero

	swept, more := b.sweepRetention(context.Background())

	assert.Zero(t, swept)
	assert.False(t, more)
	stored, live := rowExists(t, b, ancient.ID)
	assert.True(t, stored && live)
	assert.Empty(t, pendingDeletes(t, b))

	b.config.RetentionDays = nil
	kept := rowAged(t, b, shopChat, customer.ID, "89 days old", 89*day, nil)
	swept, _ = b.sweepRetention(context.Background())
	assert.Equal(t, 1, swept, "with no retention_days, 90 days")
	stored, _ = rowExists(t, b, kept.ID)
	assert.True(t, stored)
}

// atClock runs f with b's clock, and Telegram's time with it, set back by
// ago, as though f ran then: a host clock set back alone would be one
// running behind Telegram's, which creates rows at Telegram's time (E3).
func atClock(b *Bot, ago time.Duration, f func()) {
	clock := b.clock.(*MockClock)
	now := clock.Now()
	clock.Set(now.Add(-ago))
	restore := b.serverTime.setBackForTest(ago)
	defer func() { clock.Set(now); restore() }()
	f()
}

// setBackForTest sets Telegram's tracked time back by ago, and returns what
// puts it as it was.
func (s *serverTime) setBackForTest(ago time.Duration) (restore func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dates, base, floor, floorKnown := s.dates, s.base, s.floor, s.floorKnown
	s.dates, s.base, s.floor = nil, base.Add(-ago), floor.Add(-ago)
	for _, d := range dates {
		s.dates = append(s.dates, d.Add(-ago))
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.dates, s.base, s.floor, s.floorKnown = dates, base, floor, floorKnown
	}
}

// A memory that holds swept messages loses them, and a reload brings back
// only what is left.
func TestRetention_MemoryIsTrimmed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	const chatID = int64(8801)
	atClock(b, 100*day, func() {
		storeUserText(t, b, chatID, "OLD question")
		answerInTurn(t, b, chatID, "OLD answer")
	})
	storeUserText(t, b, chatID, "new question")
	answerInTurn(t, b, chatID, "new answer")
	require.Equal(t, []string{"OLD question", "OLD answer", "new question", "new answer"}, memoryTexts(b, chatID))

	b.sweepRetention(context.Background())

	assert.Equal(t, []string{"new question", "new answer"}, memoryTexts(b, chatID))
	dropChatMemory(b, chatID)
	assert.Equal(t, []string{"new question", "new answer"}, memoryTexts(b, chatID), "a reload brings nothing back")
}

// A turn that read a message the sweep takes goes on: its reply is filed
// after what it read, answers what it answered, and nothing is answered
// twice; memory and a reload agree.
func TestRetention_ATurnThatReadASweptMessageFilesItsReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	const chatID = int64(8802)
	var old Message
	atClock(b, 100*day, func() { old = storeUserText(t, b, chatID, "OLD unanswered question") })
	q := storeUserText(t, b, chatID, "a new question")
	turn, _, ok := b.beginTextTurn(textReq(chatID), b.newestAnswerableSeqInChat(chatKey(chatID)))
	require.True(t, ok)
	b.snapshotForTurn(turn, b.getOrCreateChatMemory(chatKey(chatID)))

	b.sweepRetention(context.Background())
	reply, err := b.recordTurnReply(turn, chatKey(chatID), "the answer")
	b.finishTurn(turn)

	require.NoError(t, err)
	assert.NotZero(t, reply.ID, "the reply is filed")
	assert.Equal(t, []string{"a new question", "the answer"}, memoryTexts(b, chatID))
	assert.NotNil(t, answeredOn(t, b, q.ID), "what it answered is answered")
	stored, _ := rowExists(t, b, old.ID)
	assert.False(t, stored, "the swept message is gone")
	b.respondToChat(textReq(chatID))
	assert.Empty(t, stub.requestBetas(), "nothing is answered again")
	dropChatMemory(b, chatID)
	assert.Equal(t, []string{"a new question", "the answer"}, memoryTexts(b, chatID))
}

// A turn for an old message that reads memory only after the sweep took it
// finds nothing to answer: it ends silently, asking and sending nothing (I2).
func TestRetention_ATurnForASweptMessageEndsSilently(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	const chatID = int64(8803)
	atClock(b, 100*day, func() { storeUserText(t, b, chatID, "OLD unanswered question") })
	var fired atomic.Bool
	sweep := func(*chatTurn) {
		if fired.CompareAndSwap(false, true) {
			b.sweepRetention(context.Background())
		}
	}
	b.beforeSnapshot.Store(&sweep)

	b.respondToChat(textReq(chatID))

	require.True(t, fired.Load())
	assert.Empty(t, stub.requestBetas(), "nothing is asked")
	assert.Empty(t, tg.sent(), "nothing is sent")
	assert.Empty(t, memoryTexts(b, chatID))
}

// A waiting batch that holds a message the sweep takes flushes what is
// left: a request that ends with the newest user message and holds nothing
// swept (I1), answered once; a batch of swept messages alone asks nothing.
func TestRetention_AWaitingBatchAcrossASweep(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, withNew := range []bool{true, false} {
		name := "old and new"
		if !withNew {
			name = "old alone"
		}
		t.Run(name, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			b, tg := historyTestBot(t, stub)
			b.config.DebounceMs = int(bufferOnly / time.Millisecond)
			user := customer
			atClock(b, 100*day, func() {
				b.handleUpdate(context.Background(), nil, directText(1, user, "OLD question in the batch"))
			})
			if withNew {
				b.handleUpdate(context.Background(), nil, directText(2, user, "a new question in the batch"))
			}

			b.sweepRetention(context.Background())
			flushPending(t, b, user.ID)
			waitAllIdle(t, b)

			if !withNew {
				assert.Empty(t, stub.requestBetas(), "nothing is left to answer")
				assert.Empty(t, tg.sent())
				return
			}
			require.Len(t, stub.requestBetas(), 1)
			role, text := stub.lastMessage(t, 0)
			assert.Equal(t, "user", role)
			assert.Equal(t, "a new question in the batch", text)
			assert.False(t, requestHas(t, stub, 0, "OLD question"), "nothing swept is read")
			b.respondToChat(textReq(user.ID))
			waitAllIdle(t, b)
			assert.Len(t, stub.requestBetas(), 1, "nothing is answered twice")
		})
	}
}

// One run deletes at most sweepChunks chunks of sweepChunk rows, binding no
// more than a chunk of ids a statement; the next run goes on.
func TestRetention_TheSweepIsChunkedAndBounded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	old := b.clock.Now().Add(-100 * day).UTC()
	storeRowsInBulk(t, b, sweepChunk*sweepChunks+sweepChunk/2, func(int) Message {
		m := b.createMessage(shopChat, customer.ID, customer.Username, "user", "OLD", true)
		m.Timestamp, m.CreatedAt = old, old
		return m
	})
	var most atomic.Int64
	record := func(db *gorm.DB) {
		for n := int64(len(db.Statement.Vars)); n > most.Load(); {
			if most.CompareAndSwap(most.Load(), n) {
				break
			}
		}
	}
	require.NoError(t, b.db.Callback().Delete().After("gorm:delete").Register("test:sweep_vars", record))
	require.NoError(t, b.db.Callback().Update().After("gorm:update").Register("test:sweep_vars", record))
	t.Cleanup(func() {
		_ = b.db.Callback().Delete().Remove("test:sweep_vars")
		_ = b.db.Callback().Update().Remove("test:sweep_vars")
	})

	swept, more := b.sweepRetention(context.Background())
	assert.Equal(t, sweepChunk*sweepChunks, swept, "one run is bounded")
	assert.True(t, more, "and says more is left")
	assert.LessOrEqual(t, most.Load(), int64(sweepChunk+8), "no statement binds more than a chunk of ids")

	swept, more = b.sweepRetention(context.Background())
	assert.Equal(t, sweepChunk/2, swept)
	assert.False(t, more)
	var left int64
	require.NoError(t, b.db.Unscoped().Model(&Message{}).Where("text = ?", "OLD").Count(&left).Error)
	assert.Zero(t, left)
}

// The sweep holds no memory lock across a database call.
func TestRetention_NoMemoryLockAcrossTheDatabase(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	const chatID = int64(8804)
	atClock(b, 100*day, func() { storeUserText(t, b, chatID, "OLD") })
	rowAged(t, b, shopChat, customer.ID, "OLD photo", 100*day, nil, "f")
	var calls, underLock atomic.Int32
	check := func(*gorm.DB) {
		calls.Add(1)
		if !b.chatMemoriesMu.TryLock() {
			underLock.Add(1)
			return
		}
		b.chatMemoriesMu.Unlock()
	}
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:sweep_lock", check))
	require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register("test:sweep_lock", check))
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:sweep_lock", check))
	require.NoError(t, b.db.Callback().Create().Before("gorm:begin_transaction").Register("test:sweep_lock", check))
	t.Cleanup(func() {
		_ = b.db.Callback().Query().Remove("test:sweep_lock")
		_ = b.db.Callback().Delete().Remove("test:sweep_lock")
		_ = b.db.Callback().Update().Remove("test:sweep_lock")
		_ = b.db.Callback().Create().Remove("test:sweep_lock")
	})

	swept, _ := b.sweepRetention(context.Background())

	require.Equal(t, 2, swept)
	assert.Positive(t, calls.Load())
	assert.Zero(t, underLock.Load(), "no database call under the memory lock")
}

// Start runs the background jobs: the retention sweep and the cleanup job
// run on their own, and stop with the bot.
func TestMaintenance_StartRunsTheJobs(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	liftFilesPace(b)
	b.jobs = jobSchedule{cleanup: 10 * time.Millisecond, hourly: time.Hour, catchUp: 10 * time.Millisecond}
	old := rowAged(t, b, shopChat, customer.ID, "OLD", 100*day, nil, "f-old")
	b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {} // polling stands in for nothing here
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); b.maintaining.Wait() }) // before the database closes

	b.Start(ctx)

	require.Eventually(t, func() bool {
		stored, _ := rowExists(t, b, old.ID)
		return !stored
	}, 5*time.Second, 5*time.Millisecond, "the sweep, then the cleanup job, take the old row and its upload")
	assert.Equal(t, []string{"/v1/files/f-old"}, stub.deletedFiles())
}

// banFor puts userID under a rate-limit ban for d from now, as a message
// over their limit would.
func banFor(b *Bot, userID int64, d time.Duration) {
	b.userLimitersMu.Lock()
	defer b.userLimitersMu.Unlock()
	limiter, now := b.limiterLocked(userID)
	limiter.banUntil = now.Add(d)
}

// userRecord stores user telegramID of bot as a record of role, made and
// last changed two hours before b's clock (past the hour within which the
// prune keeps a record: E7), and reports it.
func userRecord(t *testing.T, b *Bot, telegramID int64, role string, owner bool) User {
	t.Helper()
	var r Role
	require.NoError(t, b.db.FirstOrCreate(&r, Role{Name: role}).Error)
	return agedUser(t, b, User{BotID: b.botID, TelegramID: telegramID, Username: fmt.Sprintf("u%d", telegramID), RoleID: r.ID, IsOwner: owner})
}

// userStored reports whether bot's record of telegramID is stored.
func userStored(t *testing.T, b *Bot, telegramID int64) bool {
	t.Helper()
	var n int64
	require.NoError(t, b.db.Unscoped().Model(&User{}).Where("bot_id = ? AND telegram_id = ?", b.botID, telegramID).Count(&n).Error)
	return n == 1
}

// User decision D8: a retention run also deletes the records of the bot's
// plain users (role "user", not the owner) who have no message left, any
// row of theirs, deleted or not, counting as one; and keeps anyone with
// another role, and anyone a rate-limit ban holds. Another bot's users are
// its own to prune. One deleted so is recreated, as a plain user, when they
// write again.
func TestRetention_PrunesPlainUsersWithNoMessageLeft(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	gone := userRecord(t, b, 7001, "user", false)
	swept := userRecord(t, b, 7002, "user", false) // their only message is old
	rowAged(t, b, chatKey(7002), 7002, "OLD", 100*day, nil)
	live := userRecord(t, b, 7003, "user", false)
	rowAged(t, b, chatKey(7003), 7003, "new", day, nil)
	soft := userRecord(t, b, 7004, "user", false) // a /clear deleted their message softly: its row is left
	softRow := rowAged(t, b, chatKey(7004), 7004, "cleared softly", day, nil)
	require.NoError(t, b.db.Delete(&Message{}, softRow.ID).Error)
	admin := userRecord(t, b, 7005, "admin", false)
	vip := userRecord(t, b, 7006, "vip", false)
	banned := userRecord(t, b, 7007, "user", false)
	banFor(b, banned.TelegramID, time.Hour)
	expired := userRecord(t, b, 7008, "user", false)
	banFor(b, expired.TelegramID, -time.Minute)
	elsewhere := userRecord(t, b, 7009, "user", false)
	require.NoError(t, b.db.Model(&User{}).Where("id = ?", elsewhere.ID).Update("bot_id", b.botID+1).Error)
	plainRole, err := b.getRoleByName("user")
	require.NoError(t, err)
	require.NoError(t, b.db.Model(&User{}).Where("bot_id = ? AND telegram_id = ?", b.botID, 123).
		Update("role_id", plainRole.ID).Error) // the owner, even with a plain user's role

	b.sweepRetention(context.Background())

	for _, u := range []User{gone, swept, expired} {
		assert.False(t, userStored(t, b, u.TelegramID), "plain user %d with no message left is deleted", u.TelegramID)
	}
	for _, u := range []User{live, soft, admin, vip, banned} {
		assert.True(t, userStored(t, b, u.TelegramID), "user %d is kept", u.TelegramID)
	}
	assert.True(t, userStored(t, b, 123), "the owner is kept")
	var others int64
	require.NoError(t, b.db.Model(&User{}).Where("bot_id = ?", b.botID+1).Count(&others).Error)
	assert.EqualValues(t, 1, others, "another bot's user is left to it")

	b.handleUpdate(context.Background(), nil, directText(1, &models.User{ID: gone.TelegramID, Username: "back"}, "hello again"))
	waitAllIdle(t, b)
	again, err := b.findUser(gone.TelegramID)
	require.NoError(t, err, "a pruned user who writes again is recreated")
	assert.Equal(t, "user", again.Role.Name)
	assert.Equal(t, "back", again.Username)
}

// With retention_days 0 no retention run is made, and no user is pruned.
func TestRetention_ZeroPrunesNoUser(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	zero := 0
	b.config.RetentionDays = &zero
	u := userRecord(t, b, 7101, "user", false)

	b.sweepRetention(context.Background())

	assert.True(t, userStored(t, b, u.TelegramID))
}

// Blind HB1 #3 inverted: a row kept only for an upload whose delete keeps
// failing keeps only what the cleanup job needs: its id, its uploads' ids,
// and its bot and conversation (chat, connection, topic), its stamps and
// its flags; its text, its sender (ID, username, role), its sticker and the
// Telegram messages it stood for go at once. So its sender's record goes
// too (D8): nothing of theirs is left.
func TestRetention_AKeptRowKeepsNothingPersonal(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	stub.failDeletes = true
	b, _ := historyTestBot(t, stub)
	liftFilesPace(b)
	_ = captureErrors(t)
	userRecord(t, b, customer.ID, "user", false)
	m := b.createMessage(shopChat, customer.ID, "customer_handle", "user", "CAPTION-CANARY", true)
	m.Timestamp = b.clock.Now().Add(-100 * day)
	m.CreatedAt = m.Timestamp
	m.ImageFileIDs = []string{"f-kept"}
	m.TelegramMessageID, m.TelegramMessageIDs, m.AnswersTelegramID, m.StoodDownBy = 77, []int{77}, 76, 78
	m.StickerFileID, m.StickerPNGFile, m.StickerEmoji = "sticker-file", "sticker-png", "🙂"
	require.NoError(t, b.storeMessage(&m))

	b.sweepRetention(context.Background())
	for range 5 {
		advance(b, cleanupBackoffMax)
		b.runFileCleanup(context.Background())
	}

	var row map[string]any
	require.NoError(t, b.db.Raw("SELECT * FROM messages WHERE id = ?", m.ID).Scan(&row).Error)
	require.NotEmpty(t, row, "the row is kept")
	for _, col := range []string{"text", "username", "user_role", "sticker_file_id", "sticker_png_file", "sticker_emoji"} {
		assert.Equal(t, "", row[col], col)
	}
	for _, col := range []string{"user_id", "telegram_message_id", "answers_telegram_id", "stood_down_by"} {
		assert.EqualValues(t, 0, row[col], col)
	}
	assert.Nil(t, row["telegram_message_ids"])
	assert.EqualValues(t, b.botID, row["bot_id"])
	assert.EqualValues(t, customer.ID, row["chat_id"])
	assert.Equal(t, shopChat.businessConnectionID, row["business_connection_id"])
	assert.Equal(t, `["f-kept"]`, row["image_file_ids"])
	assert.NotNil(t, row["deleted_at"])
	require.Len(t, pendingDeletes(t, b), 1, "its upload is still to delete")
	assert.False(t, userStored(t, b, customer.ID), "and its sender has no message left")

	stub.answerDeletes(false, false)
	advance(b, cleanupBackoffMax)
	done, _ := b.runFileCleanup(context.Background())
	assert.Equal(t, 1, done)
	stored, _ := rowExists(t, b, m.ID)
	assert.False(t, stored, "the row goes with its upload")
}

// Blind HB1 #4 inverted: the database runs with SQLite's secure_delete on,
// so a message deleted for good leaves no copy of its text in the database
// file, nor in its write-ahead log once that is checkpointed.
func TestRetention_SweptTextLeavesTheDatabaseFile(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	path := filepath.Join(t.TempDir(), "bot.db")
	fdb, err := openDB(path)
	require.NoError(t, err)
	t.Cleanup(func() { s, _ := fdb.DB(); _ = s.Close() })
	require.NoError(t, fdb.AutoMigrate(schemaModels()...))
	require.NoError(t, fdb.Create(&BotModel{Model: gorm.Model{ID: b.botID}, Identifier: "file", Name: "file"}).Error)
	b.db = fdb
	var secure int
	require.NoError(t, fdb.Raw("PRAGMA secure_delete").Scan(&secure).Error)
	assert.Equal(t, 1, secure, "secure_delete is on")
	canary := "RETENTION-CANARY-" + strings.Repeat("x", 40)
	rowAged(t, b, shopChat, customer.ID, canary, 100*day, nil)
	require.NoError(t, fdb.Exec("PRAGMA wal_checkpoint(TRUNCATE)").Error)

	swept, _ := b.sweepRetention(context.Background())
	require.Equal(t, 1, swept)
	require.NoError(t, fdb.Exec("PRAGMA wal_checkpoint(TRUNCATE)").Error)

	for _, f := range []string{path, path + "-wal"} {
		data, err := os.ReadFile(f)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		require.NoError(t, err)
		assert.False(t, strings.Contains(string(data), canary), "the swept text is overwritten in %s", filepath.Base(f))
	}
}

// Scoped M3 and blind HB1 #6: the sweep's query searches a range of an
// index on (bot_id, timestamp), in that index's order, so neither a
// catch-up nor a sweep that finds nothing scans or sorts the bot's rows.
func TestRetention_TheSweepSearchesARangeIndex(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	stmt := b.expiredQuery(b.clock.Now().AddDate(0, 0, -90)).Limit(sweepChunk).
		Session(&gorm.Session{DryRun: true}).Find(&[]Message{}).Statement
	var plan []struct{ Detail string }
	require.NoError(t, b.db.Raw("EXPLAIN QUERY PLAN "+stmt.SQL.String(), stmt.Vars...).Scan(&plan).Error)
	var details []string
	for _, p := range plan {
		details = append(details, p.Detail)
	}
	t.Logf("plan: %q", details)
	require.NotEmpty(t, details)
	assert.Contains(t, details[0], "USING INDEX idx_messages_bot_timestamp (bot_id=? AND timestamp<?)")
	for _, d := range details {
		assert.NotContains(t, d, "TEMP B-TREE", "no sort")
		assert.NotContains(t, d, "SCAN messages", "no scan")
	}
}

// telegramDated is an update Telegram dated at, an edit of a message of
// customer's that no row holds: it starts no turn.
func telegramDated(at time.Time) *models.Update {
	return &models.Update{EditedMessage: &models.Message{ID: 1, From: customer, Text: "x",
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, Date: int(at.Unix())}}
}

// Blind HB1 #7 inverted: a host clock jumped forward (set, not run there)
// sweeps nothing, however far it went: the sweep checks it against
// Telegram's time first, and logs why it waits. Once Telegram's time
// agrees, the sweep goes on.
func TestRetention_AForwardJumpedClockSweepsNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	errs := captureErrors(t)
	old := rowAged(t, b, shopChat, customer.ID, "OLD", 100*day, nil)
	recent := rowAged(t, b, shopChat, customer.ID, "recent", 10*day, nil)
	clock := b.clock.(*MockClock)

	truly := clock.Now()
	clock.Jump(365 * day)
	b.handleUpdate(context.Background(), nil, telegramDated(truly)) // Telegram's date: now, as it truly is
	swept, more := b.sweepRetention(context.Background())

	assert.Zero(t, swept)
	assert.False(t, more)
	requireKept(t, b, old, recent)
	assert.Contains(t, errs.String(), fmt.Sprintf("[%s] retention sweep skipped: the host clock is 8760h0m0s ahead of Telegram's (more than 5m0s); "+
		"it deletes no row until the clock is set right, while videos, uploads and journal entries still go by the earlier clock, the video jobs' leftover directories by the host's, and a row kept for its uploads once they are gone\n", b.config.ID)) // R2-4: what waits, and what does not

	clock.Jump(-365*day + 6*time.Minute) // set back, but still too far ahead
	swept, _ = b.sweepRetention(context.Background())
	assert.Zero(t, swept, "six minutes ahead is too far")

	noteDates(b, dateSamples, clock.Now) // Telegram's answers agree (one would not do: E4); an older date after them says nothing new
	b.handleUpdate(context.Background(), nil, telegramDated(clock.Now().Add(-2*time.Hour)))
	swept, _ = b.sweepRetention(context.Background())
	assert.Equal(t, 1, swept)
	requireGone(t, b, old)
	requireKept(t, b, recent)
}

// Until Telegram has said what time it is (an update's date, an answer's
// Date), the sweep waits, logs it once, and asks for the next run soon.
func TestRetention_NoTelegramTimeYetSweepsNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	b.serverTime = &serverTime{}
	logs := captureInfo(t)
	old := rowAged(t, b, shopChat, customer.ID, "OLD", 100*day, nil)

	swept, more := b.sweepRetention(context.Background())
	b.sweepRetention(context.Background())

	assert.Zero(t, swept)
	assert.True(t, more, "the next run comes soon")
	requireKept(t, b, old)
	assert.Equal(t, 1, strings.Count(logs.String(), "retention sweep waits: no time from Telegram yet"))

	edit := telegramDated(b.clock.Now().Add(-time.Hour))
	edit.EditedMessage.EditDate = int(b.clock.Now().Unix())
	b.handleUpdate(context.Background(), nil, edit)
	swept, _ = b.sweepRetention(context.Background())
	assert.Equal(t, 1, swept, "an edit's date is Telegram's time")
}

// Every answer of Telegram's Bot API carries its Date, which the bot notes
// as Telegram's time: getUpdates answers at least once a minute, so a bot
// that gets no message still knows it.
func TestRetention_TelegramAnswersTellTheTime(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	b.serverTime = &serverTime{}
	at := b.clock.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Date", at.Format(http.TimeFormat))
		_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
	}))
	t.Cleanup(srv.Close)
	client := telegramHTTP{client: srv.Client(), answered: b.noteAnswerDate}
	req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
	require.NoError(t, err)

	resp, err := client.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()

	ahead, known := b.clockAhead()
	require.True(t, known)
	assert.True(t, ahead >= time.Hour && ahead < time.Hour+time.Second, "the host clock is an hour ahead of that answer: %v", ahead)
}

// First-sweep log: as its background jobs start, the bot logs how many
// message rows its first retention sweep will delete, a count and nothing
// of them, before any is.
func TestMaintenance_TheFirstSweepIsCounted(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	b.jobs = jobSchedule{cleanup: time.Hour, hourly: time.Hour, catchUp: time.Hour}
	logs := &lockedBuffer{} // the jobs' goroutine logs while the test reads
	prev := InfoLogger
	InfoLogger = log.New(logs, "", 0)
	t.Cleanup(func() { InfoLogger = prev })
	for i := range 3 {
		rowAged(t, b, shopChat, customer.ID, fmt.Sprintf("OLD %d", i), 100*day, nil)
	}
	recent := rowAged(t, b, shopChat, customer.ID, "recent", day, nil)
	b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); b.maintaining.Wait() })

	b.Start(ctx)

	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "retention: the first sweep will delete 3 message row(s) older than 90 days")
	}, 5*time.Second, 5*time.Millisecond)
	assert.NotContains(t, logs.String(), "OLD")
	requireKept(t, b, recent)
	var left int64
	require.NoError(t, b.db.Model(&Message{}).Count(&left).Error)
	assert.EqualValues(t, 4, left, "nothing is deleted yet")
}

// Scoped r2 F9: the first-sweep count counts up to a cap, so it never holds
// the only connection long: past it, the log says "at least" so many.
func TestMaintenance_TheFirstSweepCountIsCapped(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	logs := captureInfo(t)
	for i := range 5 {
		rowAged(t, b, shopChat, customer.ID, fmt.Sprintf("OLD %d", i), 100*day, nil)
	}
	assert.EqualValues(t, 3, b.countExpired(3))
	assert.EqualValues(t, 5, b.countExpired(firstSweepCountCap))

	b.firstSweepCap = 3
	b.logFirstSweep()
	b.firstSweepCap = 6
	b.logFirstSweep()

	assert.Contains(t, logs.String(), "retention: the first sweep will delete at least 3 message row(s) older than 90 days")
	assert.Contains(t, logs.String(), "retention: the first sweep will delete 5 message row(s) older than 90 days")
	assert.Equal(t, 100000, firstSweepCountCap)
}

// agedUser stores user, created and last changed two hours before b's
// clock: past the hour within which the prune keeps a record (E7).
func agedUser(t *testing.T, b *Bot, user User) User {
	t.Helper()
	at := b.clock.Now().Add(-2 * time.Hour)
	user.CreatedAt, user.UpdatedAt = at, at
	require.NoError(t, b.db.Create(&user).Error)
	return user
}

// orphanBotRecord stores a bot record named identifier, its ID id.
func orphanBotRecord(t *testing.T, b *Bot, id uint, identifier string) {
	t.Helper()
	require.NoError(t, b.db.Create(&BotModel{Model: gorm.Model{ID: id}, Identifier: identifier, Name: identifier}).Error)
}

// rowOfBot stores a row of bot botID, age old, with uploads files.
func rowOfBot(t *testing.T, b *Bot, botID uint, text string, age time.Duration, files ...string) Message {
	t.Helper()
	m := rowAged(t, b, shopChat, customer.ID, text, age, nil, files...)
	require.NoError(t, b.db.Model(&Message{}).Where("id = ?", m.ID).Update("bot_id", botID).Error)
	return m
}

// plainRoleID is the ID of the role a user's record is made with.
func plainRoleID(t *testing.T, b *Bot) uint {
	t.Helper()
	role, err := b.getRoleByName("user")
	require.NoError(t, err)
	return role.ID
}

// Scoped M7 and blind HB1 #5 inverted: the retention sweep covers every bot
// whose rows the database holds. One running bot, the first to sweep, also
// sweeps those no config here runs (removed, or with no bot record left) at
// the default 90 days once they have gone unseen 30 days (D9; a bot never
// seen starts that count: orphans_test.go), and prunes their users; their
// uploads go to the cleanup job under their own bot, where they wait for
// that bot, logged once. A bot whose config is here but invalid is left
// alone; while a config file cannot be read, so is every bot not run here.
func TestRetention_BotsNotRunHereAreSweptAtTheDefault(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	b, _ := historyTestBot(t, stub)
	liftFilesPace(b)
	logs := captureInfo(t)
	orphanBotRecord(t, b, 50, "removed_bot")
	orphanBotRecord(t, b, 51, "invalid_bot")
	orphanBotRecord(t, b, 53, "users_only_bot")
	for _, id := range []uint{50, 51, 53} {
		seenAgo(t, b, id, absentBeforeSwept+day)
	}
	removedOld := rowOfBot(t, b, 50, "removed: OLD", 100*day)
	removedPhoto := rowOfBot(t, b, 50, "removed: OLD photo", 100*day, "f-removed")
	removedNew := rowOfBot(t, b, 50, "removed: recent", 80*day)
	invalidOld := rowOfBot(t, b, 51, "invalid: OLD", 100*day)
	recordless := rowOfBot(t, b, 52, "no bot record: OLD", 100*day) // never seen: its count starts now
	agedUser(t, b, User{BotID: 50, TelegramID: 9050, RoleID: plainRoleID(t, b)})
	agedUser(t, b, User{BotID: 53, TelegramID: 9053, RoleID: plainRoleID(t, b)}) // a bot with users only
	year := 365
	b.config.RetentionDays = &year // the running bot's own keeps a year
	ownOld := rowAged(t, b, shopChat, customer.ID, "own: OLD", 100*day, nil)

	unread := newOrphanSweep([]BotConfig{b.config}, configsNotRun{held: map[string]bool{"invalid_bot": true}, unreadable: true})
	b.orphans = unread
	assert.True(t, unread.claim(b), "the first bot to ask sweeps them")
	assert.False(t, unread.claim(&Bot{}), "and no other")
	b.sweepOrphanBots(context.Background())
	requireKept(t, b, removedOld, recordless)
	assert.Contains(t, logs.String(), "a config file could not be read, so no bot this process does not run has its rows swept")

	b.orphans = newOrphanSweep([]BotConfig{b.config}, configsNotRun{held: map[string]bool{"invalid_bot": true}})
	assert.False(t, b.sweepOrphanBots(context.Background()))
	b.sweepOrphanBots(context.Background())

	requireGone(t, b, removedOld)
	requireKept(t, b, removedNew, invalidOld, ownOld, recordless)
	assert.False(t, storedAnywhere(t, b, "removed: OLD photo"))
	var waiting []FileCleanup
	require.NoError(t, b.db.Where("bot_id = ?", 50).Find(&waiting).Error)
	require.Len(t, waiting, 1)
	assert.Equal(t, "f-removed", waiting[0].FileID)
	assert.Equal(t, removedPhoto.ID, waiting[0].MessageID)
	var users int64
	require.NoError(t, b.db.Model(&User{}).Where("bot_id IN ?", []uint{50, 53}).Count(&users).Error)
	assert.Zero(t, users, "their plain users with no message left are pruned")
	assert.Contains(t, logs.String(),
		"retention: bot 50 does not run here (no config here names it, and it was last seen 31 days ago): its messages older than 90 days are deleted for good, and its users pruned; "+
			"0 upload(s) of its wait")
	assert.Contains(t, logs.String(), "[removed_bot] retention sweep: 2 message row(s) older than 90 days deleted")
	assert.Equal(t, 1, strings.Count(logs.String(), "retention: bot 50 does not run here"), "logged once")

	done, _ := b.runFileCleanup(context.Background())
	assert.Zero(t, done, "the running bot's cleanup job leaves another bot's uploads to it")
	assert.Empty(t, stub.deletedFiles())
}

// The steward sweeps the bots not run here in its own retention runs, as
// its background jobs run them.
func TestMaintenance_TheStewardSweepsBotsNotRunHere(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	b.jobs = jobSchedule{cleanup: time.Hour, hourly: time.Hour, catchUp: 10 * time.Millisecond}
	orphanBotRecord(t, b, 50, "removed_bot")
	seenAgo(t, b, 50, absentBeforeSwept+day)
	old := rowOfBot(t, b, 50, "removed: OLD", 100*day)
	b.orphans = newOrphanSweep([]BotConfig{b.config}, configsNotRun{})
	b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); b.maintaining.Wait() })

	b.Start(ctx)

	require.Eventually(t, func() bool {
		stored, _ := rowExists(t, b, old.ID)
		return !stored
	}, 5*time.Second, 5*time.Millisecond)
}

// Scoped M8: once Start's context ends, a bot's background jobs stop at
// the step they are in, and main waits for them, but only so long.
func TestMaintenance_ShutdownWaitsForTheJobsWithinABound(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	b.jobs = jobSchedule{cleanup: time.Hour, hourly: time.Hour, catchUp: time.Hour}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:hold_jobs", func(db *gorm.DB) {
		if db.Statement.Table == "messages" {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:hold_jobs") })
	b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
	ctx, cancel := context.WithCancel(context.Background())
	b.Start(ctx)
	<-entered // the first sweep's count is in its query

	cancel()
	start := time.Now()
	assert.False(t, b.awaitJobs(50*time.Millisecond), "a job still in its step is not waited for past the bound")
	assert.Less(t, time.Since(start), time.Second)
	close(release)
	assert.True(t, b.awaitJobs(5*time.Second), "once its step ends, the jobs stop")
}

// D8's prune looks each user's messages up by the index on their sender,
// never by the bot's: one run over thousands of users reads only their
// rows, not every row of the bot's for each of them (measured on 1M rows).
func TestRetention_ThePruneLooksUpEachUsersMessagesByTheirSender(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	var plan []struct{ Detail string }
	require.NoError(t, b.db.Raw("EXPLAIN QUERY PLAN SELECT * FROM users WHERE bot_id = ? AND "+noMessageLeft, b.botID).Scan(&plan).Error)
	var details []string
	for _, p := range plan {
		details = append(details, p.Detail)
	}
	t.Logf("plan: %q", details)
	assert.Contains(t, details, "SEARCH messages USING INDEX idx_messages_user_id (user_id=?)")
}
