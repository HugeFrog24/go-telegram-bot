package main

import (
	"context"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// L6 (blind B r2 #7): peer businesses are told across the bots of one
// process. Two bots each serve one business; each business's owner writes
// to the other's. With the process's registry shared, neither bot answers
// the other's business; with a registry each (two processes), each does.

// peerShopBot is a bot that serves one business, of user owner, through
// connection conn.
func peerShopBot(t *testing.T, stub *anthropicStub, conn string, owner int64, peers *peerRegistry) *Bot {
	t.Helper()
	b, _ := historyTestBot(t, stub)
	b.config.Business.AllowedConnectionUsers = []int64{owner}
	b.tgBot.(*MockTelegramClient).GetBusinessConnectionFunc = func(_ context.Context, p *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		id, _ := p.BusinessConnectionID.(string)
		return &models.BusinessConnection{ID: id, User: models.User{ID: owner}, IsEnabled: true, Rights: fullBusinessRights()}, nil
	}
	if peers != nil {
		b.peers = peers
	}
	// The bot knows its connection, as after its first update through it.
	_, err := b.businessConnection(context.Background(), conn, 0)
	require.NoError(t, err)
	return b
}

// writeTo has from write text to the business of bot b, through its
// connection conn: a customer's message there.
func writeTo(b *Bot, conn string, from int64, id int, text string) {
	b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{
		ID: id, Chat: models.Chat{ID: from, Type: models.ChatTypePrivate},
		From: &models.User{ID: from}, BusinessConnectionID: conn, Text: text}})
}

// peerRows is how many rows of b's are kept as a peer business's message.
func peerRows(t *testing.T, b *Bot) int64 {
	t.Helper()
	var n int64
	require.NoError(t, b.db.Model(&Message{}).Where("user_role = ?", rolePeerBusiness).Count(&n).Error)
	return n
}

func TestPeer_TwoBotsOfAProcessDoNotAnswerEachOthersBusinesses(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureInfo(t)
	const ownerA, ownerB = int64(5101), int64(5202)
	stubA, stubB := newAnthropicStub(t, candleFarmStream()), newAnthropicStub(t, candleFarmStream())
	peers := newPeerRegistry()
	a := peerShopBot(t, stubA, "bcA", ownerA, peers)
	b := peerShopBot(t, stubB, "bcB", ownerB, peers)

	writeTo(b, "bcB", ownerA, 11, "A writes to B")
	writeTo(a, "bcA", ownerB, 12, "B writes to A")
	waitAllIdle(t, a)
	waitAllIdle(t, b)
	assert.Empty(t, stubA.requestBetas(), "bot A does not answer business B")
	assert.Empty(t, stubB.requestBetas(), "bot B does not answer business A")
	assert.EqualValues(t, 1, peerRows(t, a), "kept as the other party's words")
	assert.EqualValues(t, 1, peerRows(t, b))
}

// The control: two bots with registries of their own (as two processes
// would be) each answer the other's business, as before.
func TestPeer_TwoBotsWithRegistriesOfTheirOwnAnswer(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureInfo(t)
	const ownerA, ownerB = int64(5101), int64(5202)
	stubA, stubB := newAnthropicStub(t, candleFarmStream()), newAnthropicStub(t, candleFarmStream())
	a := peerShopBot(t, stubA, "bcA", ownerA, nil)
	b := peerShopBot(t, stubB, "bcB", ownerB, nil)

	writeTo(b, "bcB", ownerA, 11, "A writes to B")
	writeTo(a, "bcA", ownerB, 12, "B writes to A")
	waitAllIdle(t, a)
	waitAllIdle(t, b)
	assert.Len(t, stubA.requestBetas(), 1)
	assert.Len(t, stubB.requestBetas(), 1)
}

// A4: a connection a bot stops serving leaves the registry: that
// business's owner is a customer of the other bot's business again (D6).
func TestPeer_AConnectionNoLongerServedLeavesTheRegistry(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureInfo(t)
	const ownerA, ownerB = int64(5101), int64(5202)
	stubB := newAnthropicStub(t, candleFarmStream())
	peers := newPeerRegistry()
	a := peerShopBot(t, newAnthropicStub(t), "bcA", ownerA, peers)
	b := peerShopBot(t, stubB, "bcB", ownerB, peers)

	writeTo(b, "bcB", ownerA, 11, "A writes to B")
	waitAllIdle(t, b)
	require.Empty(t, stubB.requestBetas(), "a peer while bot A serves A's business")

	a.handleBusinessConnection(&models.BusinessConnection{ID: "bcA", User: models.User{ID: ownerA}, IsEnabled: false,
		Rights: fullBusinessRights()}, 100)
	writeTo(b, "bcB", ownerA, 13, "A writes to B again")
	waitAllIdle(t, b)
	assert.Len(t, stubB.requestBetas(), 1, "answered once A's connection is no longer served")
}

// A4: a bot that stops leaves the registry: its business's owner is a
// customer of the other bot's business again (D6).
func TestPeer_AStoppedBotLeavesTheRegistry(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureInfo(t)
	const ownerA, ownerB = int64(5101), int64(5202)
	stubA := newAnthropicStub(t, candleFarmStream())
	peers := newPeerRegistry()
	a := peerShopBot(t, stubA, "bcA", ownerA, peers)
	b := peerShopBot(t, newAnthropicStub(t), "bcB", ownerB, peers)

	writeTo(a, "bcA", ownerB, 14, "B writes to A")
	waitAllIdle(t, a)
	require.Empty(t, stubA.requestBetas(), "a peer while bot B runs")
	b.stop(time.Now().Add(time.Second))
	writeTo(a, "bcA", ownerB, 15, "B writes to A again")
	waitAllIdle(t, a)
	assert.Len(t, stubA.requestBetas(), 1, "answered once bot B stopped")
}

// SR-L6a': the bots main makes (processBots.newBot) share the process's
// registry: two of them do not answer each other's businesses.
func TestPeer_TheBotsMainMakesShareOneRegistry(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureInfo(t)
	const ownerA, ownerB = int64(5101), int64(5202)
	stubA, stubB := newAnthropicStub(t, candleFarmStream()), newAnthropicStub(t, candleFarmStream())
	template := peerShopBot(t, stubA, "bcA", ownerA, nil)
	owners := map[string]int64{"bcA": ownerA, "bcB": ownerB}
	template.tgBot.(*MockTelegramClient).GetBusinessConnectionFunc = func(_ context.Context, p *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		id, _ := p.BusinessConnectionID.(string)
		return &models.BusinessConnection{ID: id, User: models.User{ID: owners[id]}, IsEnabled: true, Rights: fullBusinessRights()}, nil
	}
	shared := newProcessBots(nil, configsNotRun{})
	made := func(id, conn string, stub *anthropicStub) *Bot {
		cfg := template.config
		cfg.ID = id
		business := *template.config.Business
		business.AllowedConnectionUsers = []int64{owners[conn]}
		cfg.Business = &business
		b, err := shared.newBot(context.Background(), template.db, cfg, template.clock, template.tgBot)
		require.NoError(t, err)
		useAnthropicStub(b, stub)
		_, err = b.businessConnection(context.Background(), conn, 0)
		require.NoError(t, err)
		return b
	}
	a, b := made("process-a", "bcA", stubA), made("process-b", "bcB", stubB)
	require.Same(t, a.peers, b.peers, "one registry")
	require.Same(t, a.orphans, b.orphans, "one orphan sweep")
	writeTo(b, "bcB", ownerA, 11, "A writes to B")
	writeTo(a, "bcA", ownerB, 12, "B writes to A")
	waitAllIdle(t, a)
	waitAllIdle(t, b)
	assert.Empty(t, stubA.requestBetas(), "bot A does not answer business B")
	assert.Empty(t, stubB.requestBetas(), "bot B does not answer business A")
	var kept int64
	require.NoError(t, template.db.Model(&Message{}).Where("user_role = ? AND bot_id IN ?", rolePeerBusiness, []uint{a.botID, b.botID}).Count(&kept).Error)
	assert.EqualValues(t, 2, kept, "each kept as the other party's words")
}

// SR-L6b: a connection of a user the bot may not serve (a stranger's) is
// never in the process's registry: its user is no peer of any bot's
// business, and is answered as any customer.
func TestPeer_AStrangersConnectionIsNeverRegistered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureInfo(t)
	const owner, stranger = int64(5101), int64(5999)
	stub := newAnthropicStub(t, candleFarmStream())
	peers := newPeerRegistry()
	b := peerShopBot(t, stub, "bcA", owner, peers)
	b.handleBusinessConnection(&models.BusinessConnection{ID: "bcStranger", User: models.User{ID: stranger}, IsEnabled: true,
		Rights: fullBusinessRights()}, 101)
	assert.False(t, peers.peer(&Bot{}, stranger, "elsewhere"), "the stranger's connection is not registered")
	writeTo(b, "bcA", stranger, 21, "a stranger writes to the business")
	waitAllIdle(t, b)
	assert.Len(t, stub.requestBetas(), 1, "and is answered as a customer")
}
