package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// T7 (blind r3 F4, F5; scoped r3 F3): the tombstones of the connections the
// bot serves are bounded per chat, per connection and in all, so that one
// customer's mass deletion drops its own before another's, a large
// deletion keeps its newest messages, and no served connection within its
// quota keeps another from laying its own; the provisional tombstones of
// connections not looked up yet are a pool of their own, which crowds out
// no served one.

// idsFrom is n message ids from first up.
func idsFrom(first, n int) []int {
	ids := make([]int, n)
	for i := range ids {
		ids[i] = first + i
	}
	return ids
}

// Blind r3 F4 inverted (TestProbeB3_OneCustomersMassDeletionDropsAnothersTombstone):
// customer A's deletion is handled before A's message; another customer of
// the same business then deletes a thousand messages of their own chat. A's
// tombstone stays, and A's deleted message is never stored or answered.
func TestTombstone_AnotherCustomersMassDeletionLeavesOnesTombstone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	other := &models.User{ID: 8077, Username: "other"}
	b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "CUSTOMER: hello"))
	waitAllIdle(t, b)
	require.Len(t, stub.requestBetas(), 1)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 500))
	b.handleUpdate(context.Background(), nil, deletion("bc1", other.ID, idsFrom(10000, 1000)...))
	assert.True(t, b.buried(shopChat, 500), "A's tombstone stays")

	b.handleUpdate(context.Background(), nil, businessText("bc1", 500, customer, "CUSTOMER: DELETED-SECRET"))
	waitAllIdle(t, b)
	assert.False(t, storedAnywhere(t, b, "CUSTOMER: DELETED-SECRET"))
	assert.Len(t, stub.requestBetas(), 1)
}

// Blind r3 F4 inverted (TestProbeB3_LargeEventKeepsOnlyItsLastIDs): one
// deletion of more messages than a chat keeps tombstones for, listed newest
// first, keeps the newest: those most likely still on their way.
func TestTombstone_ALargeDeletionKeepsItsNewest(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	ids := make([]int, 1500)
	for i := range ids {
		ids[i] = 3000 - i // newest first
	}
	b.buryMessages(shopChat, ids)
	assert.True(t, b.buried(shopChat, 3000), "the newest is kept")
	assert.True(t, b.buried(shopChat, 3000-tombstoneChatQuota+1))
	assert.False(t, b.buried(shopChat, 3000-tombstoneChatQuota), "past the chat's quota, the oldest go")
	assert.False(t, b.buried(shopChat, 1501))
	assert.Equal(t, tombstoneChatQuota, tombstoneCount(b))
}

// T7: a connection over its quota drops the oldest of its fullest chat: a
// chat with a few tombstones keeps them while others of the same business
// fill the quota.
func TestTombstone_AConnectionOverItsQuotaDropsFromItsFullestChat(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	b.buryMessages(shopChat, []int{6})
	for chat := int64(1); chat <= 2; chat++ {
		b.buryMessages(convKey{businessConnectionID: "bc1", chatID: chat}, idsFrom(100, tombstoneChatQuota))
	}
	require.True(t, b.buried(shopChat, 6), "the small chat keeps its own")
	require.False(t, b.buried(convKey{businessConnectionID: "bc1", chatID: 2}, 100), "the fullest chat drops its oldest")

	b.buryMessages(shopChat, []int{7}) // the connection is at its quota: its fullest chat makes room
	assert.True(t, b.buried(shopChat, 6))
	assert.True(t, b.buried(shopChat, 7))
	assert.Equal(t, tombstoneQuota, tombstoneCount(b), "the connection keeps its quota")
}

// Blind r3 F5 and scoped r3 F3 inverted
// (TestProbeB3_ProvisionalTombstonesFillTheGlobalCap,
// TestR3S_StrangersProvisionalTombstonesStarveAServedDeletion): ten
// connections the bot knows nothing of each delete a thousand messages while
// their lookups hang. A served connection's deletion still lays its
// tombstone, and the message it deletes, handled after it, is never stored
// or answered. The strangers' tombstones go with their lookups.
func TestTombstone_ProvisionalTombstonesNeverStarveAServedDeletion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	mtg := b.tgBot.(*MockTelegramClient)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "hi")) // bc1 known and served
	waitAllIdle(t, b)
	before := len(stub.requestBetas())

	release := make(chan struct{})
	var asked, floods sync.WaitGroup
	served := mtg.GetBusinessConnectionFunc
	mtg.GetBusinessConnectionFunc = func(ctx context.Context, p *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		id, _ := p.BusinessConnectionID.(string)
		if strings.HasPrefix(id, "evil") {
			asked.Done()
			<-release
			return &models.BusinessConnection{ID: id, User: models.User{ID: strangerID}, IsEnabled: true, Rights: fullBusinessRights()}, nil
		}
		return served(ctx, p)
	}
	for c := 0; c < 10; c++ {
		asked.Add(1)
		floods.Add(1)
		go func(c int) {
			defer floods.Done()
			b.handleUpdate(context.Background(), nil, deletion(fmt.Sprintf("evil%d", c), int64(7000+c), idsFrom(1, tombstoneQuota)...))
		}(c)
	}
	asked.Wait()

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 50))
	assert.True(t, b.buried(shopChat, 50), "the served connection's deletion lays its tombstone")
	b.handleUpdate(context.Background(), nil, businessText("bc1", 50, customer, "DELETED-BEFORE-STORED"))
	waitAllIdle(t, b)
	close(release)
	floods.Wait()
	assert.False(t, storedAnywhere(t, b, "DELETED-BEFORE-STORED"))
	assert.Equal(t, before, len(stub.requestBetas()), "R1: the deleted message is never answered")
	assert.Equal(t, 1, tombstoneCount(b), "no stranger's tombstone outlives its lookup")
}

// T7: the provisional pool is bounded on its own: past provisionalTombstoneCap
// its oldest go, and a served connection's tombstones are untouched.
func TestTombstone_TheProvisionalPoolIsBoundedOnItsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	b.buryMessages(shopChat, []int{7})
	stranger := convKey{businessConnectionID: "unknown", chatID: 4}
	b.buryProvisionally(stranger, idsFrom(1, provisionalTombstoneCap+10))
	assert.True(t, b.buried(shopChat, 7))
	assert.False(t, b.buried(stranger, 1), "the oldest provisional went")
	assert.True(t, b.buried(stranger, provisionalTombstoneCap+10))
	assert.Equal(t, provisionalTombstoneCap+1, tombstoneCount(b))
}

// T7 (starvation): with ten users on the allowlist besides the owner, eleven
// served connections each at their quota all keep theirs: the bot's cap is
// sized from the users who may connect it.
func TestTombstone_ElevenServedConnectionsAtTheirQuotaKeepTheirs(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	for i := int64(1); i <= 9; i++ {
		b.config.Business.AllowedConnectionUsers = append(b.config.Business.AllowedConnectionUsers, 9000+i)
	}
	require.Len(t, b.config.Business.AllowedConnectionUsers, 10)
	for c := 0; c < 11; c++ {
		for chat := int64(1); chat <= 2; chat++ {
			b.buryMessages(convKey{businessConnectionID: fmt.Sprintf("served-%d", c), chatID: chat}, idsFrom(1, tombstoneChatQuota))
		}
	}
	assert.Equal(t, 11*tombstoneQuota, tombstoneCount(b))
	for c := 0; c < 11; c++ {
		k := convKey{businessConnectionID: fmt.Sprintf("served-%d", c), chatID: 2}
		assert.True(t, b.buried(k, 1), "connection %d keeps its oldest", c)
		assert.True(t, b.buried(k, tombstoneChatQuota), "and its newest")
	}
}

// T7: re-laying the same tombstones again and again keeps the counts and
// the queues exact: the newest laying is what expires.
func TestTombstone_LayingTheSameAgainRenewsIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	clock := b.clock.(*MockClock)
	for i := 0; i < 5*tombstoneChatQuota; i++ {
		b.buryMessages(shopChat, []int{1, 2})
	}
	assert.Equal(t, 2, tombstoneCount(b))
	clock.Advance(tombstoneTTL / 2)
	b.buryMessages(shopChat, []int{1})
	clock.Advance(tombstoneTTL/2 + time.Second)
	assert.True(t, b.buried(shopChat, 1), "laid again since: it lasts from then")
	assert.False(t, b.buried(shopChat, 2), "expired")
	b.buryMessages(shopChat, []int{3}) // expires what is due
	assert.Equal(t, 2, tombstoneCount(b))

	// Laid again, a tombstone keeps its place by its message's id: the
	// chat's quota drops the oldest message first, whenever it was laid
	// (H-B2 L4; this case once went by laying).
	other := convKey{businessConnectionID: "bc1", chatID: 99}
	b.buryMessages(other, idsFrom(1, tombstoneChatQuota))
	b.buryMessages(other, []int{1})
	b.buryMessages(other, []int{tombstoneChatQuota + 1})
	assert.False(t, b.buried(other, 1), "renewed, it is still the oldest message")
	assert.True(t, b.buried(other, 2))
}

// Scoped r4 R4S-1: the bot's cap keeps a quota beyond its users' as a
// margin: a user's connection made again (a new connection id, the old
// one's tombstones still young) and another user's, each at its quota, all
// keep theirs.
func TestTombstone_TheCapKeepsAMarginForAConnectionMadeAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	require.Len(t, b.config.Business.AllowedConnectionUsers, 1, "the owner and the shop may connect: two users")
	conns := []string{"owner-before", "owner-again", "shop"}
	for _, conn := range conns {
		for chat := int64(1); chat <= 2; chat++ {
			b.buryMessages(convKey{businessConnectionID: conn, chatID: chat}, idsFrom(1, tombstoneChatQuota))
		}
	}
	assert.Equal(t, 3*tombstoneQuota, tombstoneCount(b))
	for _, conn := range conns {
		k := convKey{businessConnectionID: conn, chatID: 2}
		assert.True(t, b.buried(k, 1), "%s keeps its oldest", conn)
		assert.True(t, b.buried(k, tombstoneChatQuota), "%s keeps its newest", conn)
	}
}

// Scoped r4 R4S-2: a provisional laying never replaces a served tombstone:
// withdrawn after its lookup, it leaves the served one.
func TestTombstone_AProvisionalLayingLeavesAServedTombstone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	b.buryMessages(shopChat, []int{5})
	lay := b.buryProvisionally(shopChat, []int{5, 6})
	b.unburyMessages(shopChat, []int{5, 6}, lay)
	assert.True(t, b.buried(shopChat, 5), "the served tombstone stays")
	assert.False(t, b.buried(shopChat, 6), "the provisional one is withdrawn")
}

// Scoped r4 R4S-3: a withdrawal takes only its own laying's provisional
// tombstones: one laid again since, by another laying, stays.
func TestTombstone_AWithdrawalTakesOnlyItsOwnLaying(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	k := convKey{businessConnectionID: "unknown", chatID: 4}
	first := b.buryProvisionally(k, []int{5})
	second := b.buryProvisionally(k, []int{5})
	b.unburyMessages(k, []int{5}, first)
	assert.True(t, b.buried(k, 5), "laid again by another laying, it stays")
	b.unburyMessages(k, []int{5}, second)
	assert.False(t, b.buried(k, 5), "its own laying's withdrawal takes it")
}

// Scoped r4 R4S-8: the provisional pool holds a thousand tombstones: a
// laying of a thousand keeps them all, and the next one drops the oldest.
func TestTombstone_TheProvisionalPoolHoldsAThousand(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	k := convKey{businessConnectionID: "unknown", chatID: 4}
	b.buryProvisionally(k, idsFrom(1, 1000))
	assert.True(t, b.buried(k, 1), "the oldest of a thousand stays")
	b.buryProvisionally(k, []int{1001})
	assert.False(t, b.buried(k, 1), "the thousand and first drops it")
	assert.True(t, b.buried(k, 1001))
}

// Task B r4 nit (task-B-review-r4.md, ruling 2): a chat over its quota drops
// by Telegram's message ids, whenever each was laid: a later deletion of
// older messages leaves a newer message's tombstone, laid before, which is
// the likelier still on its way.
func TestTombstone_ALaterDeletionOfOlderMessagesLeavesANewerOnesTombstone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	b.buryMessages(shopChat, []int{900})
	b.buryMessages(shopChat, idsFrom(1, 600))
	assert.True(t, b.buried(shopChat, 900), "the newer message's tombstone stays")
	assert.False(t, b.buried(shopChat, 101), "the oldest messages go: 1 to 101")
	assert.True(t, b.buried(shopChat, 102))
	assert.True(t, b.buried(shopChat, 600))
	assert.Equal(t, tombstoneChatQuota, tombstoneCount(b))
}

// Task B r4 nit (task-B-review-r4.md): the tombstones of connections the bot
// no longer serves count within its cap, and go first past it: a served
// connection laying its quota keeps it all, and a stale connection that
// lays again as one the bot serves is stale no more.
func TestTombstone_StaleConnectionsGoFirstAtTheCap(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	require.Len(t, b.config.Business.AllowedConnectionUsers, 1, "the owner and the shop may connect: a cap of three quotas")
	lay := func(conn string) {
		for chat := int64(1); chat <= 2; chat++ {
			b.buryMessages(convKey{businessConnectionID: conn, chatID: chat}, idsFrom(1, tombstoneChatQuota))
		}
	}
	for _, conn := range []string{"old-1", "old-2", "old-3"} {
		lay(conn)
	}
	require.Equal(t, 3*tombstoneQuota, tombstoneCount(b), "at the cap")
	b.stopConnection("old-1")
	b.stopConnection("old-2")
	b.buryMessages(convKey{businessConnectionID: "old-2", chatID: 9}, []int{5}) // served again
	lay("shop")
	assert.Equal(t, 3*tombstoneQuota, tombstoneCount(b), "the cap holds")
	for chat := int64(1); chat <= 2; chat++ {
		k := convKey{businessConnectionID: "shop", chatID: chat}
		assert.True(t, b.buried(k, 1), "the served connection keeps its oldest")
		assert.True(t, b.buried(k, tombstoneChatQuota), "and its newest")
	}
	assert.False(t, b.buried(convKey{businessConnectionID: "old-1", chatID: 2}, tombstoneChatQuota), "the stale connection's went")
	assert.True(t, b.buried(convKey{businessConnectionID: "old-2", chatID: 9}, 5), "one served again is not stale")
	assert.True(t, b.buried(convKey{businessConnectionID: "old-3", chatID: 2}, 1), "another served connection's stay (S2)")
}

// A connection a disable stopped, whose running turn lays its tombstones
// (ruling R-a), stays stale: they go first at the cap.
func TestTombstone_ARunningTurnsLayingKeepsItsConnectionStale(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	for _, conn := range []string{"old-1", "served-1", "served-2"} {
		for chat := int64(1); chat <= 2; chat++ {
			b.buryMessages(convKey{businessConnectionID: conn, chatID: chat}, idsFrom(1, tombstoneChatQuota))
		}
	}
	b.stopConnection("old-1")
	b.buryForRunningTurn(convKey{businessConnectionID: "old-1", chatID: 3}, []int{7})
	for chat := int64(1); chat <= 2; chat++ {
		b.buryMessages(convKey{businessConnectionID: "shop", chatID: chat}, idsFrom(1, tombstoneChatQuota))
	}
	assert.True(t, b.buried(convKey{businessConnectionID: "shop", chatID: 2}, 1), "the served connection keeps its quota")
	assert.True(t, b.buried(convKey{businessConnectionID: "served-1", chatID: 2}, 1), "another served one's stay")
	assert.True(t, b.buried(convKey{businessConnectionID: "served-2", chatID: 2}, 1))
	assert.False(t, b.buried(convKey{businessConnectionID: "old-1", chatID: 1}, 1), "the stale one's went first")
	assert.Equal(t, 3*tombstoneQuota, tombstoneCount(b))
}

// Re-laying the same messages again and again keeps the expiry queue and
// the chat's heap within a bound, not one entry per laying.
func TestTombstone_LayingTheSameAgainKeepsItsQueuesBounded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	b.buryMessages(shopChat, []int{3}) // kept at the expiry queue's front, live
	for i := 0; i < 20*tombstoneChatQuota; i++ {
		b.buryMessages(shopChat, []int{1, 2})
	}
	b.tombstonesMu.Lock()
	defer b.tombstonesMu.Unlock()
	s := b.tombstonesLocked()
	assert.LessOrEqual(t, len(s.expiry), 2*len(s.all)+tombstoneChatQuota+2)
	chat := s.chats[tombstoneChat{conn: shopChat.businessConnectionID, chatID: shopChat.chatID}]
	require.NotNil(t, chat)
	assert.LessOrEqual(t, chat.Len(), 2*chat.n+tombstoneChatQuota+2)
	assert.Equal(t, 3, chat.n)
}
