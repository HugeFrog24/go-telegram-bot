package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// S4 (scoped r2 F1, blind r2 #4; D1): the owner's hand reply answers the
// customer messages sent before it, by Telegram's message ids, which grow in
// a chat: a customer message stands down only if its id (an album's lowest)
// is below a hand reply's, whatever order the bot handles them in, and
// whatever it is doing with the message then: waiting in its quiet window,
// read by a running turn, downloading, uploading or transcribing, buffered
// as an album, or collected for a rerun. One handled after the reply joins
// nothing: it is marked answered, a photo keeping its uploads for the
// reply's deletion to bring it back (D5, T4). A message
// with a higher id never stands down, even when it is handled first. The
// stand-down stays in its conversation.

// RV2-A: the customer's photo is still downloading when the owner answers
// it by hand: the bot does not answer it too.
func TestStandDown_AnOwnerReplyWhileAPhotoUploads(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	entered, release := gateDownloads(t, b.tgBot.(*MockTelegramClient))
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, rv2Photo(10, "PHOTO: is this crack covered?"))
	}()
	<-entered

	b.handleUpdate(context.Background(), nil, ownerText(11, "OWNER: yes, it is covered, bring it in"))
	close(release)
	<-done
	waitAllIdle(t, b)

	assert.Empty(t, stub.requestBetas(), "the owner already answered the photo sent before the reply")
	assert.Empty(t, tg.sent())
	row := storedRow(t, b, customer.ID, "PHOTO: is this crack covered?")
	assert.NotNil(t, row.AnsweredOn, "marked answered")
	assert.Equal(t, 11, row.StoodDownBy, "by the owner's reply")
	assert.True(t, row.Aside, "it never joined")
	assert.Equal(t, []string{"file_stub"}, row.ImageFileIDs, "it keeps its upload, should the reply be deleted (T4)")
	assert.Empty(t, stub.deletedFiles())
}

// S4: the owner answers a photo whose turn is asking the model and has
// shown nothing: that turn stops silently, sending and filing nothing.
func TestStandDown_AnOwnerReplyWhileAPhotoIsAnswered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	b, tg := historyTestBot(t, stub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, rv2Photo(10, "PHOTO: is this crack covered?"))
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, time.Millisecond)

	b.handleUpdate(context.Background(), nil, ownerText(11, "OWNER: yes, it is covered"))
	open()
	<-done
	waitAllIdle(t, b)

	assert.Empty(t, tg.sent(), "the bot stood down")
	assert.Equal(t, []string{"PHOTO: is this crack covered?", "OWNER: yes, it is covered"}, memoryIn(b, shopChat), "nothing filed")
	assert.Equal(t, 11, storedRow(t, b, customer.ID, "PHOTO: is this crack covered?").StoodDownBy)
}

// RV2-B: the owner's reply is handled before the question it answers (both
// of one getUpdates batch, the bot down meanwhile): the question, with the
// lower id, was sent before the reply, and is not answered.
func TestStandDown_AnOwnerReplyHandledBeforeTheQuestionItAnswers(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)

	b.handleUpdate(context.Background(), nil, ownerText(11, "OWNER: it's $5"))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 10, customer, "CUSTOMER: price?"))
	waitAllIdle(t, b)

	assert.Empty(t, stub.requestBetas())
	assert.Empty(t, tg.sent())
	assert.NotNil(t, storedRow(t, b, customer.ID, "CUSTOMER: price?").AnsweredOn)
}

// RV2-B2: the same two handled concurrently, as go-telegram/bot handles a
// batch, with the connection not cached yet (a restart): never answered, in
// any round. Which of the two the bot handles first is up to the scheduler:
// now and then the question's turn asks the model before the owner's reply
// is handled; it has shown nothing then, and stops (D1), so nothing is sent
// or filed. The rounds where that happened are logged. The model answers
// only once the owner's reply is handled, as a real one, seconds away, does
// (C5): with a stub that answered at once, a starved owner's handler let
// the turn finish first, a 3-in-100 flake of the test, not of the bot,
// which cannot stand down for a reply it has not seen yet.
func TestStandDown_AnOwnerReplyAndItsQuestionInOneBatch(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const rounds = 20
	answered, asked := 0, 0
	for i := 0; i < rounds; i++ {
		stub, answer := newGatedAnthropicStub(t, candleFarmStream(), 0)
		b, tg := historyTestBot(t, stub)
		slowLookups(b.tgBot.(*MockTelegramClient))
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			b.handleUpdate(context.Background(), nil, businessText("bc1", 10, customer, "CUSTOMER: price?"))
		}()
		go func() {
			defer wg.Done()
			defer answer() // the model answers once the owner's reply is handled
			b.handleUpdate(context.Background(), nil, ownerText(11, "OWNER: it's $5"))
		}()
		wg.Wait()
		waitAllIdle(t, b)
		if len(tg.sent()) > 0 || len(filedReplies(t, b, shopChat)) > 0 {
			answered++
		}
		if len(stub.requestBetas()) > 0 {
			asked++
		}
		assert.Equal(t, 11, storedRow(t, b, customer.ID, "CUSTOMER: price?").StoodDownBy, "round %d: answered by the owner", i)
	}
	t.Logf("the question's turn asked the model, then stopped, in %d of %d rounds", asked, rounds)
	assert.Zero(t, answered, "the bot answered what the owner answered in %d of %d rounds", answered, rounds)
}

// Blind r2 #4 inverted (probe 3): the customer's next message (id 11), sent
// after the owner's reply (id 10), is handled first: it is no message the
// reply answered, and the bot answers it.
func TestStandDown_AnOwnerReplyHandledLateLeavesALaterQuestion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)

	b.handleUpdate(context.Background(), nil, businessText("bc1", 11, customer, "CUSTOMER (after the owner's reply): and the delivery time?"))
	b.handleUpdate(context.Background(), nil, ownerText(10, "OWNER: one sec, checking the price"))
	require.True(t, b.hasPendingIntake(shopChat), "its batch is kept")
	flushAllPending(t, b)
	waitAllIdle(t, b)

	require.Len(t, stub.requestBetas(), 1, "answered")
	assert.Len(t, tg.sent(), 1)
	row := storedRow(t, b, customer.ID, "CUSTOMER (after the owner's reply): and the delivery time?")
	assert.Zero(t, row.StoodDownBy)
}

// S4: a voice note being transcribed when the owner answers it by hand is
// not answered too.
func TestStandDown_AnOwnerReplyWhileAVoiceNoteIsTranscribed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	mock := b.tgBot.(*MockTelegramClient)
	grantUserScope(t, b, ScopeTTSUse) // customers may use voice here (T8: in a Business chat everyone is an ordinary user)
	release := make(chan struct{})
	(&voiceStubs{text: transcript, release: release}).install(t, b, mock)
	entered := make(chan struct{})
	var once sync.Once
	inner := mock.GetFileFunc
	mock.GetFileFunc = func(ctx context.Context, p *bot.GetFileParams) (*models.File, error) {
		once.Do(func() { close(entered) })
		return inner(ctx, p)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 10,
			Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
			Voice: &models.Voice{FileID: "voice-file"}}})
	}()
	<-entered

	b.handleUpdate(context.Background(), nil, ownerText(11, "OWNER: table booked, see you at eight"))
	close(release)
	<-done
	waitAllIdle(t, b)

	assert.Empty(t, stub.requestBetas())
	assert.Empty(t, tg.sent())
	assert.NotNil(t, storedRow(t, b, customer.ID, transcript).AnsweredOn)
}

// S4: an album whose lowest item came before the owner's reply stands down
// whole, though a later item came after it: it is not answered, and keeps
// its uploads, should the reply be deleted (T4).
func TestStandDown_AnAlbumStandsDownByItsLowestItem(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	stub.numberFiles = true
	b, tg := historyTestBot(t, stub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	for _, u := range albumUpdates(18, 20) {
		b.handleUpdate(context.Background(), nil, u)
	}
	b.handleUpdate(context.Background(), nil, ownerText(19, "OWNER: nice photos, both items are in stock"))
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAllIdle(t, b)

	assert.Empty(t, stub.requestBetas())
	assert.Empty(t, tg.sent())
	assert.Empty(t, stub.deletedFiles(), "it keeps its uploads")
	row := storedRow(t, b, customer.ID, "ALBUM")
	assert.Equal(t, 19, row.StoodDownBy)
	assert.Len(t, row.ImageFileIDs, 2)
}

// S4 (rerun): a customer message sent after the owner's reply, collected
// behind a turn that shows its answer, still runs once that turn is done,
// though the reply was handled after it.
func TestStandDown_ALaterMessageCollectedBehindATurnStillRuns(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, evStream(evTextBlock(0, "PART ONE"), evTextBlock(1, "PART TWO"), evMessageEnd("end_turn")), 4)
	b, tg := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 1000, 10000
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	}()
	require.Eventually(t, func() bool { return len(tg.sent()) == 1 }, 5*time.Second, time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 83, customer, "CUSTOMER: and shipping to Riga?"))
	require.NotNil(t, collectedBehind(b, shopChat))

	b.handleUpdate(context.Background(), nil, ownerText(82, "OWNER: $5")) // sent before 83, handled after it
	open()
	<-done
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 2 }, 5*time.Second, time.Millisecond, "the later message runs")
	waitAllIdle(t, b)
	assert.Equal(t, "CUSTOMER: and shipping to Riga?", lastText(t, stub, 1))
}

// lastText is the text of the last message of request i.
func lastText(t *testing.T, stub *anthropicStub, i int) string {
	t.Helper()
	_, text := stub.lastMessage(t, i)
	return text
}

// RV2-P (S16): the owner's hand reply in a Business chat stands down only
// that Business conversation: the same customer's direct chat with the bot,
// waiting in its window, is still answered.
func TestStandDown_TheOwnersReplyStandsDownOnlyItsConversation(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	b.handleUpdate(context.Background(), nil, directText(5, customer, "DIRECT: hi bot"))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))
	flushAllPending(t, b)
	waitAllIdle(t, b)

	assert.Len(t, stub.requestBetas(), 1, "the direct chat is answered")
	assert.Contains(t, memoryIn(b, chatKey(customer.ID)), "Open the Farm tab.")
	assert.Zero(t, storedRow(t, b, customer.ID, "DIRECT: hi bot").StoodDownBy)
}

// S4: the stand-down survives a reload: a message the owner answered stays
// answered, and a late one with a lower id is still refused.
func TestStandDown_AReloadKeepsTheOwnersReplyAsTheBoundary(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(82, "OWNER: it's $5"))

	dropMemory(b, shopChat) // a restart
	b.handleUpdate(context.Background(), nil, businessText("bc1", 81, customer, "CUSTOMER: before the reply, handled after the restart"))
	if b.hasPendingIntake(shopChat) {
		flushAllPending(t, b)
	}
	waitAllIdle(t, b)

	assert.Empty(t, stub.requestBetas())
	assert.Empty(t, tg.sent())
}

// S4: rows record which hand reply stood them down; the owner's row records
// that it is one.
func TestStandDown_TheRowsRecordTheHandReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t, candleFarmStream()))
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))
	away := ownerText(82, "AWAY: back at 9")
	away.BusinessMessage.IsFromOffline = true
	b.handleUpdate(context.Background(), nil, away)

	assert.Equal(t, 81, storedRow(t, b, customer.ID, "CUSTOMER: price?").StoodDownBy)
	assert.True(t, storedRow(t, b, customer.ID, "OWNER: it's $5").HandReply)
	assert.False(t, storedRow(t, b, customer.ID, "AWAY: back at 9").HandReply, "an away message is no hand reply")
	mem := b.loadedChatMemory(shopChat)
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	assert.Equal(t, 81, mem.handReplyID, "the conversation's boundary")
}
