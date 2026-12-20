package main

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// R7: what the bot knows of a Business connection. A forget (the
// progress-note path's "look the rights up again") never loses what an
// update said, and business_connection updates apply in update_id order.

// connectionUpdateNumbered is connectionUpdate with Telegram's update_id.
func connectionUpdateNumbered(updateID int64, id string, user int64, enabled bool) *models.Update {
	u := connectionUpdate(id, user, enabled)
	u.ID = updateID
	return u
}

// RV1-2 inverted: a lookup in flight across a disable and a forget does not
// bring the connection back: the forget keeps the disable and its order.
func TestBusiness_AForgetKeepsTheDisable(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := setupBotForTest(t, 123)
	release := make(chan struct{})
	var calls atomic.Int32
	tg.GetBusinessConnectionFunc = func(_ context.Context, p *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		calls.Add(1)
		<-release // the answer Telegram gave before the disable
		id, _ := p.BusinessConnectionID.(string)
		return &models.BusinessConnection{ID: id, User: models.User{ID: testShopID}, IsEnabled: true, Rights: fullBusinessRights()}, nil
	}
	var served bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, served = b.businessServed(context.Background(), "bc9", customer.ID, 1)
	}()
	require.Eventually(t, func() bool { return calls.Load() == 1 }, 5*time.Second, time.Millisecond)
	b.handleUpdate(context.Background(), nil, connectionUpdate("bc9", testShopID, false))
	require.True(t, b.connectionStopped("bc9"))

	b.forgetBusinessRights("bc9") // a status line's failed delete
	assert.True(t, b.connectionStopped("bc9"), "the forget keeps the disable")
	close(release)
	wg.Wait()

	assert.False(t, served, "the stale answer does not serve the update in flight")
	_, servedLater := b.businessServed(context.Background(), "bc9", customer.ID, 2)
	assert.False(t, servedLater, "nor any later one")
	assert.True(t, b.connectionStopped("bc9"))
}

// Blind #5 inverted (P4): after a forget, a send through a connection known
// to be disabled is still refused.
func TestBusiness_AForgetDoesNotUnstopAConnection(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := historyTestBot(t, nil)
	b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))
	to := replyTarget{chatID: customer.ID, businessConnectionID: "bc1", shared: true}
	_, err := b.sendSegment(context.Background(), to, "refused")
	require.Error(t, err)

	b.forgetBusinessRights("bc1")

	_, err = b.sendSegment(context.Background(), to, "late reply through a disabled connection")
	assert.Error(t, err)
	assert.Empty(t, tg.sent(), "nothing reaches Telegram")
}

// Blind #5 inverted (P4b): a message's lookup in flight across a revocation
// and a forget is not cached as served.
func TestBusiness_AStaleLookupAfterAForgetIsNotServed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	mock := b.tgBot.(*MockTelegramClient)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	mock.GetBusinessConnectionFunc = func(_ context.Context, p *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		once.Do(func() { close(entered) })
		<-release
		id, _ := p.BusinessConnectionID.(string)
		return &models.BusinessConnection{ID: id, User: models.User{ID: testShopID}, IsEnabled: true, Rights: fullBusinessRights()}, nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "first"))
	}()
	<-entered
	revoked := connectionUpdate("bc1", testShopID, true)
	revoked.BusinessConnection.Rights = &models.BusinessBotRights{CanReply: false}
	b.handleUpdate(context.Background(), nil, revoked)
	b.forgetBusinessRights("bc1")
	close(release)
	<-done
	waitAllIdle(t, b)

	_, served := b.businessServed(context.Background(), "bc1", customer.ID, 2)
	assert.False(t, served, "the reply-less connection stays refused")
	assert.Empty(t, stub.requestBetas(), "and the message in flight was not answered")
}

// R7: two business_connection updates of one getUpdates batch run on their
// own goroutines, in no order. The newer one (higher update_id) is what the
// bot keeps, whichever is applied last.
func TestBusiness_ConnectionUpdatesApplyInUpdateOrder(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)

	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(6, "bc1", testShopID, false))
	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(5, "bc1", testShopID, true))
	assert.True(t, b.connectionStopped("bc1"), "the older enable does not undo the newer disable")

	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(8, "bc2", testShopID, true))
	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(7, "bc2", testShopID, false))
	assert.False(t, b.connectionStopped("bc2"), "nor does the older disable stop the newer enable")
	_, served := b.businessServed(context.Background(), "bc2", customer.ID, 1)
	assert.True(t, served)

	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(9, "bc1", testShopID, true))
	assert.False(t, b.connectionStopped("bc1"), "a newer update applies")
}

// R7: update ids are ordered only for a while: after a week without updates
// Telegram picks the next one at random. An update long after the one the
// bot holds applies, whatever its id.
func TestBusiness_AnUpdateLongAfterTheLastAppliesWhateverItsID(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(900, "bc1", testShopID, true))
	b.clock.(*MockClock).Advance(8 * 24 * time.Hour)

	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(12, "bc1", testShopID, false))

	assert.True(t, b.connectionStopped("bc1"))
}

// R7: a forget only makes the progress-note path look the rights up again.
func TestBusiness_AForgetOnlyRenewsTheNoteRights(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := setupBotForTest(t, 123)
	calls := connectionsOf(tg, map[string]int64{"bc1": testShopID})
	require.True(t, b.businessNotesAllowed(context.Background(), "bc1"))
	require.Equal(t, int32(1), calls.Load())

	b.forgetBusinessRights("bc1")

	_, served := b.businessServed(context.Background(), "bc1", customer.ID, 1)
	assert.True(t, served)
	assert.Equal(t, int32(1), calls.Load(), "intake keeps the entry")
	assert.True(t, b.businessNotesAllowed(context.Background(), "bc1"))
	assert.Equal(t, int32(2), calls.Load(), "the note rights are looked up again")
}

// R7: a lookup that renews an entry (the note rights, after a forget) keeps
// the order of the update the entry came from: an update older than that
// one, applied after the lookup, is still stale.
func TestBusiness_ALookupKeepsTheOrderOfTheUpdateItRenews(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := setupBotForTest(t, 123)
	calls := connectionsOf(tg, map[string]int64{"bc1": testShopID})
	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(6, "bc1", testShopID, true))
	b.forgetBusinessRights("bc1")
	require.True(t, b.businessNotesAllowed(context.Background(), "bc1"))
	require.Equal(t, int32(1), calls.Load(), "the forget made the note rights be looked up")

	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(5, "bc1", testShopID, false))

	assert.False(t, b.connectionStopped("bc1"), "update 5 came before update 6, which the lookup renewed")
}

// R15: strangers' connections (made by users the bot may not serve) do not
// grow what the bot keeps of connections without limit; what it keeps of
// the connections of users it may serve is never dropped for them.
func TestBusiness_StrangersConnectionsAreBounded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := setupBotForTest(t, 123)
	_ = captureInfo(t) // a refusal is logged once per connection
	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(1, "shop-off", testShopID, false))
	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(2, "shop-on", testShopID, true))
	const stranger = int64(5555)
	tg.GetBusinessConnectionFunc = func(_ context.Context, p *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		id, _ := p.BusinessConnectionID.(string)
		return &models.BusinessConnection{ID: id, User: models.User{ID: stranger}, IsEnabled: true, Rights: fullBusinessRights()}, nil
	}

	for i := 0; i < strangerConnCap+200; i++ {
		id := fmt.Sprintf("stranger-%d", i)
		if i%2 == 0 { // told of by an update; else looked up
			b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(int64(10+i), id, stranger, true))
		}
		b.businessServed(context.Background(), id, stranger, i) // refused, and logged once
	}

	b.businessConnsMu.Lock()
	conns, refused := len(b.businessConns), len(b.businessRefused)
	b.businessConnsMu.Unlock()
	assert.LessOrEqual(t, conns, strangerConnCap+2)
	assert.LessOrEqual(t, refused, strangerConnCap)
	assert.True(t, b.connectionStopped("shop-off"), "the disable of a connection the bot may serve is kept")
	_, served := b.businessServed(context.Background(), "shop-on", customer.ID, 1)
	assert.True(t, served, "and so is a served one")
}
