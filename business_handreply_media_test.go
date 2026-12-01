package main

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// T4 (scoped r3 F2, F5): D5 answers photos and other media too. A photo
// handled after the hand reply that answered it is refused at its join, as
// text is, but keeps its uploads; when that reply is deleted, it joins and
// is answered. A media message stood down while its own turn ran, joined
// below what replies answered meanwhile, joins again with a fresh sequence
// and is answered. A photo that is never brought back loses its uploads with
// its row: when it is deleted, or cleared for good.

// latePhoto has the customer's photo 10 answered by the owner's hand reply
// 11, handled while the photo downloads: the photo is refused at its join.
func latePhoto(t *testing.T, b *Bot, stub *anthropicStub) {
	t.Helper()
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	entered, release := gateDownloads(t, b.tgBot.(*MockTelegramClient))
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, rv2Photo(10, "PHOTO: is it covered?"))
	}()
	<-entered
	b.handleUpdate(context.Background(), nil, ownerText(11, "OWNER: let me check"))
	close(release)
	<-done
	settle(t, b)
	require.Empty(t, stub.requestBetas(), "the owner answered it")
	row := storedRow(t, b, customer.ID, "PHOTO: is it covered?")
	require.Equal(t, 11, row.StoodDownBy)
	require.True(t, row.Aside, "refused at its join")
}

// TestR3S_ALatePhotoBroughtBackByD5 inverted: the late photo keeps its
// uploads, and is answered once the hand reply is deleted.
func TestHandReply_ALatePhotoIsAnsweredOnceItsReplyIsDeleted(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	latePhoto(t, b, stub)
	assert.Empty(t, stub.deletedFiles(), "the refused photo keeps its uploads")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 11))
	settle(t, b)

	require.Len(t, stub.requestBetas(), 1, "D5: the photo is answered")
	assert.Equal(t, 1, strings.Count(string(stub.body(t, 0)), `"type":"image"`), "with its image")
	assert.Equal(t, "PHOTO: is it covered?", lastText(t, stub, 0))
	assert.Len(t, tg.sent(), 1)
	row := storedRow(t, b, customer.ID, "PHOTO: is it covered?")
	assert.False(t, row.Aside, "it joined the conversation")
	assert.Zero(t, row.StoodDownBy)
	assert.NotNil(t, row.AnsweredOn)
	assert.Empty(t, stub.deletedFiles())
}

// T4: a late photo never brought back loses its uploads with its row: the
// customer's deletion of it deletes them.
func TestHandReply_ALatePhotosUploadsGoWithItsDeletion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	latePhoto(t, b, stub)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 10))
	settle(t, b)

	assert.False(t, storedAnywhere(t, b, "PHOTO: is it covered?"))
	assert.Equal(t, []string{"/v1/files/file_stub"}, stub.deletedFiles(), "its upload went with it")
	assert.Empty(t, stub.requestBetas())
}

// businessSticker is a sticker the customer sends in the Business chat.
func businessSticker(id int) *models.Update {
	return &models.Update{BusinessMessage: &models.Message{ID: id,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
		Sticker: &models.Sticker{FileID: "s", Emoji: "😀"}}}
}

// T11 (RS-3) and T4 (scoped r3 F5, concern 5): the customer's sticker waits
// behind the turn for their first text, which their next text restarts; the
// rerun answers both texts, past the sticker's ticket, so the sticker joins
// below what was answered. The owner's hand reply, sent after the sticker,
// answers it while its turn asks the model: its own media message, below the
// watermark, stands down all the same, and its turn stops unsent. When that
// hand reply is deleted, the sticker joins again with a fresh sequence and
// is answered, once.
func TestHandReply_AStickerStoodDownBelowTheWatermarkIsAnsweredOnItsDeletion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newHoldingStub(t, candleFarmStream(), 1, 0, 2) // the first text's request, and the sticker's
	b, tg := historyTestBot(t, nil)
	useAnthropicStub(b, stub.anthropicStub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	ctx := context.Background()

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		b.handleUpdate(ctx, nil, businessText("bc1", 10, customer, "CUSTOMER: hello"))
	}()
	stub.waitRequests(t, 1)
	stickerDone := make(chan struct{})
	go func() { defer close(stickerDone); b.handleUpdate(ctx, nil, businessSticker(11)) }()
	waitForMediaWaiter(t, b, customer.ID)
	b.handleUpdate(ctx, nil, businessText("bc1", 12, customer, "CUSTOMER: are you open?")) // restarts the first turn
	stub.waitRequests(t, 3)                                                                // the rerun answered, the sticker asked
	<-firstDone

	b.handleUpdate(ctx, nil, ownerText(13, "OWNER: 👍"))
	stub.open(2)
	<-stickerDone
	waitAllIdle(t, b)
	require.Equal(t, []string{"Open the Farm tab."}, sentTexts(tg.sent), "only the rerun's reply: the sticker's stopped unsent")
	sticker := storedRow(t, b, customer.ID, "Sent a sticker: 😀")
	require.Equal(t, 13, sticker.StoodDownBy, "the owner answered the sticker")

	b.handleUpdate(ctx, nil, deletion("bc1", customer.ID, 13))
	waitAllIdle(t, b)

	require.Len(t, stub.requestBetas(), 4, "D5: the sticker is answered")
	assert.Equal(t, "Sent a sticker: 😀", lastText(t, stub.anthropicStub, 3))
	assert.Len(t, tg.sent(), 2, "once")
	assert.Zero(t, storedRow(t, b, customer.ID, "Sent a sticker: 😀").StoodDownBy)
}

// The own-media exception holds only until the media turn shows its answer
// (stress seed 151461, var variant): a sticker's turn has filed its reply,
// and is sending it, when the owner's hand reply, sent after the sticker,
// is handled. The bot answered the sticker: it does not stand down, and
// the hand reply's deletion answers nothing again (I3).
func TestHandReply_AMediaMessageItsTurnAnsweredDoesNotStandDown(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	var mu sync.Mutex
	var sent []string
	sentNow := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), sent...)
	}
	var once sync.Once
	b.tgBot.(*MockTelegramClient).SendMessageFunc = func(ctx context.Context, p *bot.SendMessageParams) (*models.Message, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		mu.Lock()
		sent = append(sent, p.Text)
		id := 1000 + len(sent)
		mu.Unlock()
		once.Do(func() { b.handleUpdate(context.Background(), nil, ownerText(12, "OWNER: 👍")) }) // as the reply goes out
		return &models.Message{ID: id}, nil
	}

	b.handleUpdate(context.Background(), nil, businessSticker(11))
	waitAllIdle(t, b)
	require.Equal(t, []string{"Open the Farm tab."}, sentNow())
	assert.Zero(t, storedRow(t, b, customer.ID, "Sent a sticker: 😀").StoodDownBy, "the bot answered it")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 12))
	waitAllIdle(t, b)

	assert.Len(t, stub.requestBetas(), 1, "nothing is answered twice")
	assert.Equal(t, []string{"Open the Farm tab."}, sentNow())
}
