package main

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// R4 (blind #4): two businesses the bot serves that message each other
// would keep it answering itself: its reply through one connection reaches
// the other as the first business's message. A Business message whose
// sender is the user of another connection the bot serves (the bot's owner
// among them, once their own business is connected: D6) is kept as context
// and never answered.

// Blind ping-pong probe inverted: the mock plays Telegram, delivering every
// send through one connection to the other as an incoming message. The
// exchange ends at once.
func TestPeer_TwoServedBusinessesDoNotTalkToEachOther(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	const shopA, shopC = testShopID, int64(4343)
	b.config.Business.AllowedConnectionUsers = append(b.config.Business.AllowedConnectionUsers, shopC)
	mock := b.tgBot.(*MockTelegramClient)
	owners := map[string]int64{"bcA": shopA, "bcC": shopC}
	mock.GetBusinessConnectionFunc = func(_ context.Context, p *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		id, _ := p.BusinessConnectionID.(string)
		return &models.BusinessConnection{ID: id, User: models.User{ID: owners[id]}, IsEnabled: true, Rights: fullBusinessRights()}, nil
	}
	const maxHops = 80
	var sends, nextID, notices atomic.Int32
	nextID.Store(5000)
	var wg sync.WaitGroup
	deliver := func(conn string, chat, from int64, text string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{
				ID: int(nextID.Add(1)), Chat: models.Chat{ID: chat, Type: models.ChatTypePrivate},
				From: &models.User{ID: from}, BusinessConnectionID: conn, Text: text}})
		}()
	}
	mock.SendMessageFunc = func(_ context.Context, p *bot.SendMessageParams) (*models.Message, error) {
		n := sends.Add(1)
		if strings.HasPrefix(p.Text, "Rate limit exceeded") {
			notices.Add(1)
		}
		if n <= maxHops {
			switch p.BusinessConnectionID {
			case "bcA": // A wrote to C: C's connection sees an incoming message from A
				deliver("bcC", shopA, shopA, p.Text)
			case "bcC":
				deliver("bcA", shopC, shopC, p.Text)
			}
		}
		return &models.Message{ID: int(nextID.Add(1))}, nil
	}

	// C types one message to A by hand: through A's connection it is a
	// customer's message; through C's, the owner's own.
	deliver("bcA", shopC, shopC, "hi from shop C")
	deliver("bcC", shopA, shopC, "hi from shop C")
	wg.Wait()
	time.Sleep(200 * time.Millisecond)
	wg.Wait()
	waitAllIdle(t, b)

	assert.LessOrEqual(t, int(sends.Load()), 1, "at most one reply, and nothing answers it")
	assert.Zero(t, notices.Load())
	assert.LessOrEqual(t, len(stub.requestBetas()), 1)
}

// R4: with both connections known, the other business's message is kept as
// context in the chat, and not answered.
func TestPeer_AServedBusinessesMessageIsContext(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	const shopC = int64(4343)
	b.config.Business.AllowedConnectionUsers = append(b.config.Business.AllowedConnectionUsers, shopC)
	b.handleUpdate(context.Background(), nil, connectionUpdate("bcC", shopC, true))
	other := &models.User{ID: shopC, Username: "shopc"}

	b.handleUpdate(context.Background(), nil, businessText("bc1", 90, other, "SHOP C: do you sell wholesale?"))
	waitAllIdle(t, b)

	assert.Empty(t, stub.requestBetas(), "not answered")
	assert.Empty(t, tg.sent())
	peerChat := convKey{businessConnectionID: "bc1", chatID: shopC}
	assert.Equal(t, []string{"SHOP C: do you sell wholesale?"}, memoryIn(b, peerChat), "kept as context")
	assert.Zero(t, b.newestAnswerableSeqInChat(peerChat), "and nothing is left there to answer")
	row := storedRow(t, b, shopC, "SHOP C: do you sell wholesale?")
	assert.True(t, row.IsUser)
	assert.False(t, row.Aside)

	// Once C's connection is disabled, C is a customer like any other: its
	// next message is answered, its earlier one read as context.
	b.handleUpdate(context.Background(), nil, connectionUpdate("bcC", shopC, false))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 91, other, "SHOP C: hello?"))
	waitAllIdle(t, b)
	require.Len(t, stub.requestBetas(), 1)
	assert.Contains(t, string(stub.body(t, 0)), "do you sell wholesale?")
}

// D6 (S6): the bot's owner writing in a client's Business chat, as a
// customer, is answered like any customer: their own business is not
// connected to this bot, so nothing could answer the bot back.
func TestPeer_TheBotsOwnerAsACustomerIsAnswered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	owner := &models.User{ID: b.config.OwnerTelegramID, Username: "owner"}

	b.handleUpdate(context.Background(), nil, businessText("bc1", 92, owner, "OWNER OF THE BOT: do you deliver?"))
	waitAllIdle(t, b)

	require.Len(t, stub.requestBetas(), 1, "answered")
	assert.Len(t, tg.sent(), 1)
	ownerChat := convKey{businessConnectionID: "bc1", chatID: owner.ID}
	assert.Equal(t, []string{"OWNER OF THE BOT: do you deliver?", "Open the Farm tab."}, memoryIn(b, ownerChat))
}

// D6 (S6): once the owner's own business is connected to this bot and
// served, the owner writing in a client's Business chat is another business
// it serves: kept as context, never answered, as any peer is (R4).
func TestPeer_TheBotsOwnerWithTheirBusinessServedIsAPeer(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	owner := &models.User{ID: b.config.OwnerTelegramID, Username: "owner"}
	b.handleUpdate(context.Background(), nil, connectionUpdate("bcO", owner.ID, true))

	b.handleUpdate(context.Background(), nil, businessText("bc1", 92, owner, "OWNER OF THE BOT: hi shop"))
	waitAllIdle(t, b)

	assert.Empty(t, stub.requestBetas())
	assert.Empty(t, tg.sent())
	assert.Equal(t, []string{"OWNER OF THE BOT: hi shop"},
		memoryIn(b, convKey{businessConnectionID: "bc1", chatID: owner.ID}))
}

// D6 (S6): the ping-pong probe between a client's business and the owner's
// own, both served: the exchange ends at once.
func TestPeer_TheOwnersBusinessAndAClientsDoNotTalkToEachOther(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	shopA, mine := testShopID, b.config.OwnerTelegramID
	mock := b.tgBot.(*MockTelegramClient)
	owners := map[string]int64{"bcA": shopA, "bcO": mine}
	mock.GetBusinessConnectionFunc = func(_ context.Context, p *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		id, _ := p.BusinessConnectionID.(string)
		return &models.BusinessConnection{ID: id, User: models.User{ID: owners[id]}, IsEnabled: true, Rights: fullBusinessRights()}, nil
	}
	const maxHops = 80
	var sends, nextID atomic.Int32
	nextID.Store(5000)
	var wg sync.WaitGroup
	deliver := func(conn string, chat, from int64, text string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{
				ID: int(nextID.Add(1)), Chat: models.Chat{ID: chat, Type: models.ChatTypePrivate},
				From: &models.User{ID: from}, BusinessConnectionID: conn, Text: text}})
		}()
	}
	mock.SendMessageFunc = func(_ context.Context, p *bot.SendMessageParams) (*models.Message, error) {
		if sends.Add(1) <= maxHops {
			switch p.BusinessConnectionID {
			case "bcA": // A wrote to the owner: the owner's connection sees an incoming message from A
				deliver("bcO", shopA, shopA, p.Text)
			case "bcO":
				deliver("bcA", mine, mine, p.Text)
			}
		}
		return &models.Message{ID: int(nextID.Add(1))}, nil
	}

	// The owner types one message to A by hand: through A's connection a
	// customer's message; through the owner's, their own.
	deliver("bcA", mine, mine, "hi from the owner's shop")
	deliver("bcO", shopA, mine, "hi from the owner's shop")
	wg.Wait()
	time.Sleep(200 * time.Millisecond)
	wg.Wait()
	waitAllIdle(t, b)

	assert.LessOrEqual(t, int(sends.Load()), 1, "at most one reply, and nothing answers it")
	assert.LessOrEqual(t, len(stub.requestBetas()), 1)
}
