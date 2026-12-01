package main

import (
	"context"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// R9 (scoped F6, blind #9): a deletion lands like the sender's own clear of
// those messages on a turn that read them: a turn that answers only deleted
// messages stops silently; one that also answers others restarts without
// them if it has shown nothing, or else finishes with its reply set aside,
// never in memory or a later request.

// RV1-4 inverted: the turn reads the message, which is then deleted: the
// turn stops, and nothing it wrote is sent or filed.
func TestDeleted_ATurnAnsweringOnlyADeletedMessageStops(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, evStream(evTextBlock(0, "REPLY quoting card 4111"), evMessageEnd("end_turn")), 1)
	b, tg := historyTestBot(t, stub)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 5, customer, "SECRET: my card is 4111"))
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, time.Millisecond)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 5))
	open()
	<-done
	waitAllIdle(t, b)

	assert.Empty(t, memoryIn(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "REPLY quoting card 4111"), "nothing filed")
	assert.NotContains(t, sentTexts(tg.sent), "REPLY quoting card 4111", "nor sent")
}

// R9: the turn also answers a message that stays: having shown nothing, it
// restarts, and its request no longer holds the deleted one.
func TestDeleted_AMixedTurnRestartsWithoutTheDeletedMessage(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newHoldingStubOf(t, [][]string{candleFarmStream()}, 1, 0)
	b, tg := historyTestBot(t, stub.anthropicStub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 5, customer, "SECRET: my card is 4111"))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 6, customer, "ALSO: and the price?"))
	done := make(chan struct{})
	go func() { defer close(done); flushAllPending(t, b) }()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, time.Millisecond)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 5))
	stub.open(0)
	<-done
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 2 }, 5*time.Second, time.Millisecond, "rerun")
	waitAllIdle(t, b)

	assert.NotContains(t, string(stub.body(t, 1)), "SECRET", "the rerun's request lacks the deleted message")
	assert.Contains(t, string(stub.body(t, 1)), "ALSO: and the price?")
	assert.Equal(t, []string{"ALSO: and the price?", "Open the Farm tab."}, memoryIn(b, shopChat))
	assert.Len(t, sentTexts(tg.sent), 1, "one answer")
}

// R9: the mixed turn has shown its answer already: it finishes, its reply
// set aside, out of memory and every later request.
func TestDeleted_AShownMixedTurnSetsItsReplyAside(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, evStream(evTextBlock(0, "PART ONE about 4111"), evTextBlock(1, "PART TWO"), evMessageEnd("end_turn")), 4)
	b, tg := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 5, customer, "SECRET: my card is 4111"))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 6, customer, "ALSO: and the price?"))
	done := make(chan struct{})
	go func() { defer close(done); flushAllPending(t, b) }()
	require.Eventually(t, func() bool { return len(tg.sent()) == 1 }, 5*time.Second, time.Millisecond, "the first part is out")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 5))
	open()
	<-done
	waitAllIdle(t, b)

	assert.Equal(t, []string{"ALSO: and the price?"}, memoryIn(b, shopChat), "the reply is not in memory")
	row := storedRow(t, b, customer.ID, "PART ONE about 4111\n\nPART TWO")
	assert.True(t, row.Aside, "but stored aside")
	dropMemory(b, shopChat)
	assert.Equal(t, []string{"ALSO: and the price?"}, memoryIn(b, shopChat), "nor after a reload")
}

// R9: a deletion of the bot's earlier reply, which a running turn read,
// restarts that turn without it.
func TestDeleted_ADeletedReplyARunningTurnReadRestartsIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newHoldingStubOf(t, [][]string{evStream(evTextBlock(0, "FIRST REPLY: your code is 777"), evMessageEnd("end_turn")),
		candleFarmStream()}, 1, 1)
	b, _ := historyTestBot(t, stub.anthropicStub)
	numberSends(b.tgBot.(*MockTelegramClient))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 5, customer, "QUESTION one"))
	waitAllIdle(t, b)
	require.Contains(t, memoryIn(b, shopChat), "FIRST REPLY: your code is 777")
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 7, customer, "QUESTION two"))
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 2 }, 5*time.Second, time.Millisecond)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 1001))
	stub.open(1)
	<-done
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 3 }, 5*time.Second, time.Millisecond, "rerun")
	waitAllIdle(t, b)

	assert.False(t, strings.Contains(string(stub.body(t, 2)), "your code is 777"), "the rerun's request lacks the deleted reply")
	assert.NotContains(t, memoryIn(b, shopChat), "FIRST REPLY: your code is 777")
}

// R9: a photo of an album deleted while the album's turn reads it: the
// turn's reply, written from the deleted photo too, is set aside.
func TestDeleted_APhotoDeletedWhileItsAlbumIsAnsweredSetsTheReplyAside(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	stub.numberFiles = true
	b, _ := historyTestBot(t, stub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	for _, u := range albumUpdates(20, 21, 22) {
		b.handleUpdate(context.Background(), nil, u)
	}
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 10*time.Second, 10*time.Millisecond)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
	open()
	waitAllIdle(t, b)

	assert.Equal(t, []string{"ALBUM"}, memoryIn(b, shopChat), "the reply is not in memory")
	assert.True(t, storedRow(t, b, customer.ID, "Open the Farm tab.").Aside, "it is stored aside")
}

// R9: a running turn whose context held an album that then loses a photo
// restarts, and its rerun's request no longer holds that photo.
func TestDeleted_ATurnThatReadAnAlbumLosingAPhotoRestarts(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newHoldingStubOf(t, [][]string{candleFarmStream()}, 1, 1)
	stub.numberFiles = true
	b, _ := historyTestBot(t, stub.anthropicStub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	for _, u := range albumUpdates(20, 21, 22) {
		b.handleUpdate(context.Background(), nil, u)
	}
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 10*time.Second, 10*time.Millisecond)
	waitAllIdle(t, b)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 30, customer, "and the second photo?"))
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 2 }, 5*time.Second, time.Millisecond)
	require.Equal(t, 3, strings.Count(string(stub.body(t, 1)), `"type":"image"`))

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
	stub.open(1)
	<-done
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 3 }, 5*time.Second, time.Millisecond, "rerun")
	waitAllIdle(t, b)

	assert.Equal(t, 2, strings.Count(string(stub.body(t, 2)), `"type":"image"`), "the rerun reads the album without the deleted photo")
}

// rv2Photo is a single photo with a caption the customer sends in the
// Business chat.
func rv2Photo(id int, caption string) *models.Update {
	return &models.Update{BusinessMessage: &models.Message{ID: id,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
		Photo: []models.PhotoSize{{FileID: "p" + strconv.Itoa(id), Width: 1, Height: 1}}, Caption: caption}}
}

// photoThenTypo answers a photo and then a text in the Business chat, each
// in a turn of its own, the model answering at once, and stores message 9
// aside (as a refused or handled message is): it is in no turn's context.
func photoThenTypo(t *testing.T, b *Bot, stub *anthropicStub) {
	t.Helper()
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	numberSends(b.tgBot.(*MockTelegramClient))
	b.handleUpdate(context.Background(), nil, rv2Photo(5, "PHOTO: my receipt"))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 6, customer, "TYPO: wrnog"))
	waitAllIdle(t, b)
	require.Len(t, stub.requestBetas(), 2)
	aside := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ASIDE: never read", true)
	aside.TelegramMessageID, aside.Aside = 9, true
	require.NoError(t, b.storeMessage(&aside))
}

// S8 (scoped r2 F3, RV2-D): a deletion touches no photo row it did not
// change: a running turn that read a photo nobody deleted, and nothing the
// deletion took, is not restarted. (RV2-D deleted the typo, which the turn
// read: that restarts it now, as RV2-R below requires.)
func TestDeleted_ADeletionElsewhereDoesNotRestartATurnThatReadAPhoto(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	first := newAnthropicStub(t, candleFarmStream())
	first.numberFiles = true
	b, _ := historyTestBot(t, first)
	photoThenTypo(t, b, first)
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	useAnthropicStub(b, stub)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 8, customer, "Q: and the refund?"))
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, time.Millisecond)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 9)) // a message the turn never read
	require.False(t, storedAnywhere(t, b, "ASIDE: never read"))
	open()
	<-done
	waitAllIdle(t, b)

	assert.Len(t, stub.requestBetas(), 1, "the turn read nothing the deletion took")
}

// S8 (RV2-D2): the same deletion once the turn has shown its reply: the
// reply still joins the conversation, not set aside.
func TestDeleted_ADeletionElsewhereDoesNotSetAsideAShownReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	first := newAnthropicStub(t, candleFarmStream())
	first.numberFiles = true
	b, _ := historyTestBot(t, first)
	photoThenTypo(t, b, first)
	stub, open := newGatedAnthropicStub(t, evStream(evTextBlock(0, "PART ONE"), evTextBlock(1, "PART TWO"), evMessageEnd("end_turn")), 4)
	useAnthropicStub(b, stub)
	mock := b.tgBot.(*MockTelegramClient)
	var sends atomic.Int32
	inner := mock.SendMessageFunc
	mock.SendMessageFunc = func(ctx context.Context, p *bot.SendMessageParams) (*models.Message, error) {
		sends.Add(1)
		return inner(ctx, p)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 8, customer, "Q: and the refund?"))
	}()
	require.Eventually(t, func() bool { return sends.Load() == 1 }, 5*time.Second, time.Millisecond, "PART ONE is out")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 9)) // a message the turn never read
	require.False(t, storedAnywhere(t, b, "ASIDE: never read"))
	open()
	<-done
	waitAllIdle(t, b)

	assert.Contains(t, memoryIn(b, shopChat), "PART ONE\n\nPART TWO", "the reply joins the conversation")
}

// S8 (scoped r2 F8, RV2-R): a running turn read an answered customer
// message that the customer now deletes: as for a deleted reply of the
// bot's, the turn restarts without it.
func TestDeleted_ADeletedAnsweredMessageARunningTurnReadRestartsIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	first := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, first)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	numberSends(b.tgBot.(*MockTelegramClient))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 6, customer, "SECRET: my card is 4111"))
	waitAllIdle(t, b)
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	useAnthropicStub(b, stub)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 8, customer, "Q: and the refund?"))
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, time.Millisecond)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 6))
	open()
	<-done
	waitAllIdle(t, b)

	require.Len(t, stub.requestBetas(), 2, "restarted")
	assert.NotContains(t, string(stub.body(t, 1)), "SECRET: my card is 4111", "without the deleted message")
	assert.NotContains(t, memoryIn(b, shopChat), "SECRET: my card is 4111")
}
