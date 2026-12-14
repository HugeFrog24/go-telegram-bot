package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Q1 (H-B2 r5, scoped SR4-1, blind r4 #1 and #3): a Business deletion whose
// rows cannot be read does all the handler does once it reads them: the
// possibly delivered step (ruling R-f), at once in memory and on the
// running turn, and on the tick from the rows it reads; the deletion; and
// the hand replies' restoration (D5), off the tick. Its possibly delivered
// step takes no reply filed after it.

// maybeReplyIn files, in shopChat, a reply that may have gone out with no
// Telegram id (PossiblyDelivered), answering the customer's message tg,
// question, stored first.
func maybeReplyIn(t *testing.T, b *Bot, tg int, question, text string) Message {
	t.Helper()
	storeTgIn(t, b, shopChat, tg, question)
	return fileMaybeReply(t, b, text)
}

// fileMaybeReply files, in shopChat, a reply that may have gone out with no
// Telegram id, answering what is waiting there.
func fileMaybeReply(t *testing.T, b *Bot, text string) Message {
	t.Helper()
	turn := filingTurn(t, b, shopChat)
	b.noteSent(turn, delivered{text: text, maybe: true})
	reply, err := b.recordTurnReply(turn, shopChat, text)
	require.NoError(t, err)
	b.finishTurn(turn)
	require.Contains(t, memoryIn(b, shopChat), text)
	return reply
}

// unloadShop drops shopChat's memory, as an unload would, its debt kept:
// the next read loads it.
func unloadShop(b *Bot) {
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	delete(b.chatMemories, shopChat)
}

// Scoped SP1 and blind r4 BP1a, inverted: message 900, which no row stands
// for and may be the reply's, takes it out of memory at once, and the tick
// deletes it for good.
func TestDeletionDebt_APossiblyDeliveredReplyGoesWithADeletionWhoseRowsReadFails(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeReplyIn(t, b, 31, "QUESTION", "REPLY THAT MAY HAVE GONE OUT")
	reads := failRowsRead(t, b.db, "json_each")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 900))
	waitAllIdle(t, b)
	assert.NotContains(t, memoryIn(b, shopChat), "REPLY THAT MAY HAVE GONE OUT", "out of memory at once")
	unloadShop(b)
	assert.NotContains(t, memoryIn(b, shopChat), "REPLY THAT MAY HAVE GONE OUT", "a load leaves it out")
	reads.Store(false)
	b.payDebts()
	assert.False(t, owes(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "REPLY THAT MAY HAVE GONE OUT"), "deleted for good")
	assert.Equal(t, []string{"QUESTION"}, memoryIn(restarted(t, b), shopChat))
}

// Scoped SP1b and blind r4 BP1b, inverted: the reply still in flight as
// that deletion comes finds the note it leaves on its turn
// (noteUnplacedDeletion), and goes once filed.
func TestDeletionDebt_AnInFlightPossiblyDeliveredReplyGoesWithADeletionWhoseRowsReadFails(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	storeTgIn(t, b, shopChat, 31, "QUESTION")
	turn := filingTurn(t, b, shopChat)
	b.noteSent(turn, delivered{text: "REPLY IN FLIGHT", maybe: true})
	reads := failRowsRead(t, b.db, "json_each")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 900))
	reads.Store(false)
	_, err := b.recordTurnReply(turn, shopChat, "REPLY IN FLIGHT")
	require.NoError(t, err)
	b.finishTurn(turn)
	waitAllIdle(t, b)
	b.payDebts()
	assert.False(t, owes(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "REPLY IN FLIGHT"), "the note took it")
	assert.NotContains(t, memoryIn(b, shopChat), "REPLY IN FLIGHT")
	assert.Equal(t, []string{"QUESTION"}, memoryIn(restarted(t, b), shopChat))
}

// Scoped SP2, inverted: the owner's hand reply deleted while the rows' read
// fails: once the tick applies the deletion, what it answered is unanswered
// again and the bot answers it (D5), off the tick.
func TestDeletionDebt_AHandReplyDeletedAsItsRowsReadFailsBringsBackTheQuestion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: wrong chat, sorry"))
	require.False(t, b.hasPendingIntake(shopChat), "stood down")
	reads := failRowsRead(t, b.db, "json_each")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 81))
	settle(t, b)
	assert.Empty(t, stub.requestBetas(), "not before its rows are read")
	reads.Store(false)
	b.payDebts()
	b.maintaining.Wait() // the hand replies' step, off the tick
	settle(t, b)
	assert.False(t, owes(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "OWNER: wrong chat, sorry"), "the hand reply went for good")
	require.Len(t, stub.requestBetas(), 1, "the question is answered")
	row := storedRow(t, b, customer.ID, "CUSTOMER: price?")
	assert.Zero(t, row.StoodDownBy)
	assert.NotNil(t, row.AnsweredOn, "by the bot now")
}

// HC2-51: the restoration a payment starts (handRepliesDeletedLater) runs
// off the tick, and asks whether the bot serves the connection (servesNow),
// which its cached entry answers whatever the tick's context says. Once
// that context has ended, the bot stopping, it starts no turn: what it
// restores is written, and waits for the next turn, as for a connection
// not served.

// handReplyDeletedUnread has the owner's hand reply 81 stand the bot down
// on the customer's question 80, then its deletion owed unread (the rows'
// read failing as it is handled), the connection cached.
func handReplyDeletedUnread(t *testing.T, b *Bot) {
	t.Helper()
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: wrong chat, sorry"))
	require.False(t, b.hasPendingIntake(shopChat), "stood down")
	_, cached := b.cachedBusinessConn("bc1", 0)
	require.True(t, cached, "the connection cached")
	reads := failRowsRead(t, b.db, "json_each")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 81))
	settle(t, b)
	reads.Store(false)
	require.True(t, owes(b, shopChat))
}

// assertRestoredUnanswered asserts, once the restoration has run and before
// anything flushes (settle would), that the question is no longer stood
// down, and that no turn was started for it: with the debounce window on,
// a turn starts as an intake buffered for the conversation (bufferIntake),
// which a connection not served never buffers.
func assertRestoredUnanswered(t *testing.T, b *Bot) {
	t.Helper()
	assert.False(t, b.hasPendingIntake(shopChat), "no turn once the bot stops")
	assert.Zero(t, storedRow(t, b, customer.ID, "CUSTOMER: price?").StoodDownBy, "restored all the same: its writes go")
}

// The bot stops during the payment's soft delete (a gorm callback ends the
// tick's context there): the restoration, which runs all the same, starts
// no turn. At 647b7b0 it started one: its intake was buffered.
func TestDeletionDebt_AHandReplysRestorationStartsNoTurnOnceTheBotStops(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t, candleFarmStream()))
	_ = captureInfo(t)
	_ = captureErrors(t)
	handReplyDeletedUnread(t, b)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const name = "test:stop_at_the_soft_delete"
	require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == "messages" && !tx.Statement.Unscoped {
			cancel()
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Delete().Remove(name) })
	b.payDebtsIn(ctx)
	b.maintaining.Wait() // the hand replies' step, off the tick
	assertRestoredUnanswered(t, b)
	settle(t, b)
}

// The bot stops while the restoration's lookup waits (here for the cache's
// lock, held by the test until the restoration holds the conversation):
// the lookup answers from the cache, served, but the context is read after
// it, and no turn starts.
func TestDeletionDebt_AHandReplysRestorationReadsTheStopAfterItsLookup(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t, candleFarmStream()))
	_ = captureInfo(t)
	_ = captureErrors(t)
	handReplyDeletedUnread(t, b)
	holds := func() int {
		b.holdsMu.Lock()
		defer b.holdsMu.Unlock()
		return b.holds[shopChat]
	}
	require.Zero(t, holds())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.businessConnsMu.Lock() // the restoration's lookup waits for it
	locked := true
	defer func() {
		if locked {
			b.businessConnsMu.Unlock()
		}
	}()
	b.payDebtsIn(ctx)
	require.Eventually(t, func() bool { return holds() > 0 }, 5*time.Second, time.Millisecond, "the restoration holds the conversation, its lookup waiting")
	cancel() // the bot stops during the lookup
	b.businessConnsMu.Unlock()
	locked = false
	b.maintaining.Wait()
	assert.False(t, owes(b, shopChat), "paid")
	assertRestoredUnanswered(t, b)
	settle(t, b)
}

// Scoped F1b S1: a restoration whose cover is deleted meanwhile restores
// what that cover answers too (restoreIfHandReplyGone, from
// handRepliesDeleted's covers loop), whose lookup the connection's cached
// entry answers whatever ctx says, as here. Here the cover is the owner's
// later hand reply 82: its deletion lands (its tombstone laid) and the bot
// stops as the restoration marks the question answered by it. The
// cover's restoration, run on the ended context,
// restores the question and starts no turn, for a payment's restoration as
// for a retry's. At c7dbda1 it started one: its intake was buffered.
func TestDeletionDebt_ACoverDeletedAsTheBotStopsStartsNoTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, restoration := range []struct {
		name string
		owe  func(t *testing.T, b *Bot, logged *lockedBuffer)
		run  func(ctx context.Context, b *Bot)
	}{
		{"a payment's", func(t *testing.T, b *Bot, _ *lockedBuffer) {
			handReplyDeletedUnread(t, b)
		}, func(ctx context.Context, b *Bot) { b.payDebtsIn(ctx) }},
		{"a retry's", func(t *testing.T, b *Bot, logged *lockedBuffer) {
			standDownByHand(t, b)
			deleteHandReplyWhileAReadFails(t, b, logged, "hand_reply = ?", "reading the owner's hand replies in chat")
			require.Equal(t, 1, retriesPending(b))
		}, func(ctx context.Context, b *Bot) { b.retryHandReplies(ctx) }},
	} {
		t.Run(restoration.name, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			b, _ := historyTestBot(t, stub)
			_ = captureInfoLocked(t)
			logged := captureErrorsLocked(t)
			restoration.owe(t, b, logged)
			b.handleUpdate(context.Background(), nil, ownerText(82, "OWNER: it's $5")) // the cover: sent after the question, kept
			settle(t, b)
			require.Equal(t, 81, storedRow(t, b, customer.ID, "CUSTOMER: price?").StoodDownBy)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var fired atomic.Bool
			const name = "test:cover_deleted_as_the_bot_stops"
			require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(db *gorm.DB) {
				if stoodDownWrite(db, 82) && fired.CompareAndSwap(false, true) {
					b.buryMessages(shopChat, []int{82}) // the cover's deletion, handled meanwhile
					cancel()                            // and the bot stops
				}
			}))
			t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
			restoration.run(ctx, b)
			b.maintaining.Wait()
			require.True(t, fired.Load(), "the restoration marked the question answered by the cover")
			assertRestoredUnanswered(t, b)
			settle(t, b)
			assert.Empty(t, stub.requestBetas(), "no request")
		})
	}
}

// Scoped F1b T2 (its P2): the restoration an unread payment starts runs
// though one of the payment's writes failed (here its soft delete), as
// payUnread's call of handRepliesDeletedLater says: the payment fails, and
// the question is restored and answered all the same. A pin, green at
// c7dbda1: restoring only when no write failed (sc_restore_only_unbroken)
// fails it.
func TestDeletionDebt_ARestorationRunsThoughThePaymentsWriteFailed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	handReplyDeletedUnread(t, b)
	failMessageDeletes(t, b.db, true, false)
	assert.Zero(t, b.payDebts(), "a write failed: the payment fails")
	b.maintaining.Wait()
	assert.Zero(t, storedRow(t, b, customer.ID, "CUSTOMER: price?").StoodDownBy, "restored all the same")
	settle(t, b)
	assert.Len(t, stub.requestBetas(), 1, "and answered")
}

// runThenStop runs b as main does: Start on the run's context, whose
// Telegram client (go-telegram's Start returns once that context ends)
// runs running first, as an update's handler while the bot runs; then the
// stop, main's signal ending the run's context, and the bot's background
// jobs ending with it; then atWork on that ended context, as an update's
// handler still at work after the stop, which the stop does not wait for.
// Either may be nil.
func runThenStop(t *testing.T, b *Bot, running, atWork func(ctx context.Context)) {
	t.Helper()
	b.jobs = jobSchedule{cleanup: time.Hour, hourly: time.Hour, catchUp: time.Hour, reconcile: time.Hour, heartbeat: time.Hour}
	run, stop := context.WithCancel(context.Background())
	defer stop()
	b.tgBot.(*MockTelegramClient).StartFunc = func(ctx context.Context) {
		if running != nil {
			running(ctx)
		}
		stop()
		b.maintaining.Wait()
		if atWork != nil {
			atWork(ctx)
		}
	}
	b.Start(run)
	b.maintaining.Wait()
}

// flushAsItsTimer flushes shopChat's waiting batch, if one waits, as its
// timer would (armIntakeLocked: on the batch's own request context), and
// waits for its turns to end.
func flushAsItsTimer(t *testing.T, b *Bot) {
	t.Helper()
	b.intakeBuffersMu.Lock()
	var ctx context.Context
	var seq uint64
	if p := b.intakeBuffers[shopChat]; p != nil {
		ctx, seq = p.ctx, p.seq
	}
	b.intakeBuffersMu.Unlock()
	if ctx != nil {
		b.flushIntake(ctx, shopChat, seq)
	}
	waitAllIdle(t, b)
}

// keptOutBehindAnOwedReply sets up the blind F1b round 2 review's P6b: the
// customer's question 80; the owner's hand reply 81; the customer's 79,
// sent before 81 and handled after it, kept out, stood down by 81; and the
// owner's newer hand reply 82, whose deletion is owed unread (the rows'
// read failed): its tombstone laid, memory's boundary still 82.
func keptOutBehindAnOwedReply(t *testing.T, b *Bot) {
	t.Helper()
	bg := context.Background()
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(bg, nil, businessText("bc1", 80, customer, "CUSTOMER: price?"))
	b.handleUpdate(bg, nil, ownerText(81, "OWNER: it's $5"))
	b.handleUpdate(bg, nil, businessText("bc1", 79, customer, "CUSTOMER: and shipping?"))
	b.handleUpdate(bg, nil, ownerText(82, "OWNER: or $4 for two"))
	require.False(t, b.hasPendingIntake(shopChat), "stood down")
	require.Equal(t, 81, storedRow(t, b, customer.ID, "CUSTOMER: and shipping?").StoodDownBy, "79 kept out by 81")
	reads := failRowsRead(t, b.db, "json_each")
	b.handleUpdate(bg, nil, deletion("bc1", customer.ID, 82))
	settle(t, b)
	reads.Store(false)
	require.True(t, b.buried(shopChat, 82), "82's tombstone laid")
	require.True(t, owes(b, shopChat), "its deletion owed unread")
}

// The blind F1b round 2 review's P6a: an update's handler still at work
// after the stop joins the customer's text 79, sent before the owner's
// hand reply 81, whose deletion is owed unread (its tombstone laid,
// memory's boundary still 81). The join is refused by 81, gone, and
// restores 80 and 79 on the bot's run (join: runContext), which the stop
// ended: no turn starts. At 71010ac that restoration ran on
// context.Background, which no stop ends: its turn made a model request and
// a Telegram send.
func TestDeletionDebt_AJoinRefusedAfterTheBotStopsStartsNoTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	info := captureInfoLocked(t)
	_ = captureErrorsLocked(t)
	handReplyDeletedUnread(t, b)
	sent := len(tg.sent())
	runThenStop(t, b, nil, func(ctx context.Context) {
		b.handleUpdate(ctx, nil, businessText("bc1", 79, customer, "CUSTOMER: and shipping?"))
	})
	assert.False(t, b.hasPendingIntake(shopChat), "no turn once the bot stops")
	assert.Zero(t, storedRow(t, b, customer.ID, "CUSTOMER: price?").StoodDownBy, "80 restored all the same")
	assert.Zero(t, storedRow(t, b, customer.ID, "CUSTOMER: and shipping?").StoodDownBy, "79 restored all the same")
	assert.Contains(t, info.String(), "the bot is stopping, so it starts no turn", "held back by the stop check")
	flushAsItsTimer(t, b)
	assert.Empty(t, stub.requestBetas(), "no request")
	assert.Len(t, tg.sent(), sent, "nothing sent")
}

// The blind F1b round 2 review's P6b: the deletion of hand reply 81 is
// handled by an update's handler at work after the stop. Its restoration
// holds its own turn back (answerRestored), but its rejoin of 79 is
// refused by the newer hand reply 82, whose deletion is owed unread, and
// that refusal restores on the bot's run, which the stop ended: no turn
// starts there either, and 79 joins, to wait for the next turn. At
// 71010ac the refusal restored on context.Background, and its turn
// answered 80 and 79 (a model request and a Telegram send).
func TestDeletionDebt_ARejoinOnAStoppedRestorationStartsNoTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	info := captureInfoLocked(t)
	_ = captureErrorsLocked(t)
	keptOutBehindAnOwedReply(t, b)
	sent := len(tg.sent())
	runThenStop(t, b, nil, func(ctx context.Context) {
		b.handleUpdate(ctx, nil, deletion("bc1", customer.ID, 81))
	})
	assert.False(t, b.hasPendingIntake(shopChat), "no turn once the bot stops")
	q79 := storedRow(t, b, customer.ID, "CUSTOMER: and shipping?")
	assert.Zero(t, q79.StoodDownBy, "79 restored all the same")
	assert.False(t, q79.Aside, "79 joined: it waits for the next turn")
	assert.Zero(t, storedRow(t, b, customer.ID, "CUSTOMER: price?").StoodDownBy, "80 restored all the same")
	assert.Equal(t, 2, strings.Count(info.String(), "the bot is stopping, so it starts no turn"), "the deletion's restoration and its rejoin's both held back")
	flushAsItsTimer(t, b)
	assert.Empty(t, stub.requestBetas(), "no request")
	assert.Len(t, tg.sent(), sent, "nothing sent")
}

// The blind F1b round 2 review's P6c: P6a with the database closed, as
// main closes it once every bot's stop has returned, which does not wait
// for an update's handler, before the batch's timer would flush: no reply
// goes out, so none goes out unrecorded. At 71010ac the turn on
// context.Background sent one whose record failed on the closed database,
// its questions left unanswered on record, to be answered again after a
// restart.
func TestDeletionDebt_AJoinRefusedAfterTheBotStopsSendsNothingOnceTheDatabaseCloses(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	_ = captureInfoLocked(t)
	_ = captureErrorsLocked(t)
	handReplyDeletedUnread(t, b)
	sent := len(tg.sent())
	runThenStop(t, b, nil, func(ctx context.Context) {
		b.handleUpdate(ctx, nil, businessText("bc1", 79, customer, "CUSTOMER: and shipping?"))
	})
	assert.False(t, b.hasPendingIntake(shopChat), "no turn once the bot stops")
	sqlDB, err := b.db.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close()) // main's closeDB
	flushAsItsTimer(t, b)
	assert.Empty(t, stub.requestBetas(), "no request")
	assert.Len(t, tg.sent(), sent, "nothing sent, so nothing sent unrecorded")
}

// The blind F1b round 2 review's P6d: P6b with no quiet window (debounce_ms
// 0), so a restoration's turn would run at once (respondToChat), with no
// batch. The rejoin's restoration, on the bot's run, starts none. At
// 71010ac, as at c7dbda1, it ran on context.Background: a model request
// and a Telegram send.
func TestDeletionDebt_ARejoinOnAStoppedRestorationStartsNoTurnWithNoQuietWindow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	_ = captureInfoLocked(t)
	_ = captureErrorsLocked(t)
	keptOutBehindAnOwedReply(t, b)
	sent := len(tg.sent())
	b.config.DebounceMs = 0
	runThenStop(t, b, nil, func(ctx context.Context) {
		b.handleUpdate(ctx, nil, deletion("bc1", customer.ID, 81))
	})
	waitAllIdle(t, b)
	assert.Empty(t, stub.requestBetas(), "no request")
	assert.Len(t, tg.sent(), sent, "nothing sent")
}

// A join refused while the bot runs restores on the bot's run, and the
// turn that starts (its batch waiting out the quiet window) is cut short
// by the stop, as any turn: flushed as its timer would, on its own context,
// ended by then, it makes no model request and sends nothing. At 71010ac
// its batch's context was context.Background: flushed after the stop, it
// made a request and sent.
func TestDeletionDebt_ATurnARefusedJoinStartedIsCutShortByTheStop(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	_ = captureInfoLocked(t)
	_ = captureErrorsLocked(t)
	handReplyDeletedUnread(t, b)
	sent := len(tg.sent())
	runThenStop(t, b, func(ctx context.Context) {
		b.handleUpdate(ctx, nil, businessText("bc1", 79, customer, "CUSTOMER: and shipping?"))
	}, nil)
	assert.True(t, b.hasPendingIntake(shopChat), "a turn started while the bot ran")
	assert.Zero(t, storedRow(t, b, customer.ID, "CUSTOMER: and shipping?").StoodDownBy, "79 restored")
	flushAsItsTimer(t, b)
	assert.Empty(t, stub.requestBetas(), "no request")
	assert.Len(t, tg.sent(), sent, "nothing sent")
}

// HC2-52: a payment's restoration through a connection the bot cannot tell
// it serves restores the question and starts no turn: its own lookup holds
// the turn back (answerRestored, which logs so), as in the handler (blind
// r3 F3). The connection is either disabled by the business before the
// payment, its cached entry saying so, where the intake would refuse the
// turn as well (bufferIntake), so the log tells which held it back; or no
// longer to be looked up (no entry cached, the lookup failing), where no
// other check stands in the way. A pin, green at its parent: the served
// check inverted fails it.
func TestDeletionDebt_AHandReplysRestorationStartsNoTurnThroughAConnectionNotServed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, notServed := range []struct {
		name string
		make func(t *testing.T, b *Bot)
	}{
		{"disabled", func(t *testing.T, b *Bot) {
			b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))
			waitAllIdle(t, b)
			conn, cached := b.cachedBusinessConn("bc1", 0)
			require.True(t, cached && !conn.enabled, "disabled, and cached so")
		}},
		{"not looked up", func(t *testing.T, b *Bot) {
			b.businessConnsMu.Lock()
			b.businessConns = map[string]businessConn{}
			b.businessConnsMu.Unlock()
			b.tgBot.(*MockTelegramClient).GetBusinessConnectionFunc = func(context.Context, *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
				return nil, errors.New("telegram: 502 bad gateway")
			}
		}},
	} {
		t.Run(notServed.name, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			b, _ := historyTestBot(t, stub)
			logged := captureInfoLocked(t)
			_ = captureErrorsLocked(t)
			handReplyDeletedUnread(t, b)
			notServed.make(t, b)
			require.True(t, owes(b, shopChat), "the deletion still owed")
			b.payDebts()
			b.maintaining.Wait()
			assert.False(t, owes(b, shopChat), "paid")
			assertRestoredUnanswered(t, b)
			assert.Contains(t, logged.String(), "is not one the bot can tell it serves now", "held back by the restoration's own lookup")
			settle(t, b)
			assert.Empty(t, stub.requestBetas(), "no request")
		})
	}
}

// Blind r4 #3 (BP8), inverted: a possibly delivered reply filed after a
// deletion whose lookup failed cannot be the message it deleted: neither
// the debt's hide (as it joins, on a load) nor its payment takes it, while
// the one filed before goes (the later one answers an older message: a
// turn restarted, say). Each lookup's failure: the rows', and the
// possibly delivered replies'.
func TestDeletionDebt_APossiblyDeliveredReplyFiledAfterAnUnreadDeletionStays(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, read := range []string{"json_each", "possibly_delivered"} {
		t.Run(read, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureInfo(t)
			_ = captureErrors(t)
			maybeReplyIn(t, b, 31, "QUESTION", "EARLIER REPLY")
			storeTgIn(t, b, shopChat, 32, "QUESTION 2")
			reads := failRowsRead(t, b.db, read)
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 900))
			waitAllIdle(t, b)
			reads.Store(false)
			require.True(t, owes(b, shopChat))
			fileMaybeReply(t, b, "LATER REPLY, NOT DELETED") // the first row stored since
			unloadShop(b)
			assert.Equal(t, []string{"QUESTION", "QUESTION 2", "LATER REPLY, NOT DELETED"}, memoryIn(b, shopChat), "a load keeps the later one")
			b.payDebts()
			assert.False(t, owes(b, shopChat))
			assert.False(t, storedAnywhere(t, b, "EARLIER REPLY"), "the earlier one went")
			assert.True(t, storedAnywhere(t, b, "LATER REPLY, NOT DELETED"), "the later one stays")
			assert.Equal(t, []string{"QUESTION", "QUESTION 2", "LATER REPLY, NOT DELETED"}, memoryIn(restarted(t, b), shopChat))
		})
	}
}

// The bound starts from the rows stored before the bot started: after a
// restart, before it stores anything, a deletion whose rows' read fails
// still takes the possibly delivered reply filed before.
func TestDeletionDebt_AfterARestartAnUnreadDeletionReachesTheRepliesFiledBefore(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeReplyIn(t, b, 31, "QUESTION", "EARLIER REPLY")
	b = restarted(t, b)
	reads := failRowsRead(t, b.db, "json_each")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 900))
	waitAllIdle(t, b)
	require.True(t, owes(b, shopChat))
	reads.Store(false)
	b.payDebts()
	assert.False(t, owes(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "EARLIER REPLY"), "taken")
}

// The payment does the handler's possibly delivered step on the rows it
// reads (newestUnplaced): a record of message 900 alone, owed with no
// possibly delivered replies of its own and no bound on them, and 900 not
// the bot's own on it (owedWrite.own: a message the bot refused as the
// deletion came is, and takes none), takes the reply 900 may be, as no row
// stands for it.
func TestDeletionDebt_ThePaymentTakesTheRepliesAMessageNoRowStandsForMayBe(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeReplyIn(t, b, 31, "QUESTION", "REPLY THAT MAY HAVE GONE OUT")
	b.owe(shopChat, owedUnread, []uint{900}, owedWrite{gone: map[int]bool{900: true}})
	b.payDebts()
	assert.False(t, owes(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "REPLY THAT MAY HAVE GONE OUT"), "taken at the payment")
}

// Scoped M4: the payment's read of the possibly delivered replies fails:
// the record stays owed, and the next tick pays it.
func TestDeletionDebt_APaymentWhosePossiblyDeliveredReadFailsStaysOwed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeReplyIn(t, b, 31, "QUESTION", "REPLY THAT MAY HAVE GONE OUT")
	rowsRead := failRowsRead(t, b.db, "json_each")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 900))
	waitAllIdle(t, b)
	rowsRead.Store(false)
	maybeRead := failRowsRead(t, b.db, "possibly_delivered")
	assert.Zero(t, b.payDebts())
	assert.True(t, owes(b, shopChat), "still owed")
	assert.True(t, storedAnywhere(t, b, "REPLY THAT MAY HAVE GONE OUT"))
	maybeRead.Store(false)
	b.payDebts()
	assert.False(t, owes(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "REPLY THAT MAY HAVE GONE OUT"), "deleted for good")
}

// Q5 (blind r4 #6 BP9, inverted): a photo whose deletion is owed, its rows'
// read having failed (or its soft delete), is not live for its upload: it
// is neither uploaded nor, after its download, kept.
func TestDeletionDebt_APhotoWhoseDeletionIsOwedIsNotUploaded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, owed := range []string{"unread", "delete"} {
		t.Run(owed, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t))
			_ = captureInfo(t)
			_ = captureErrors(t)
			b.getOrCreateChatMemory(shopChat)
			to := replyTarget{chatID: shopChat.chatID, businessConnectionID: shopChat.businessConnectionID}
			row, err := b.storeMediaArrival(&models.Message{ID: 55, From: customer, Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, Caption: "PHOTO"}, to, 55, nil)
			require.NoError(t, err)
			require.True(t, b.photoRowLive(row))
			var arm interface{ Store(bool) }
			if owed == "unread" {
				arm = failRowsRead(t, b.db, "json_each")
			} else {
				arm = failMessageDeletes(t, b.db, true, true)
			}
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 55))
			waitAllIdle(t, b)
			arm.Store(false)
			require.True(t, owes(b, shopChat))
			assert.False(t, b.photoRowLive(row), "its deletion is owed")
		})
	}
}

// Q7 (scoped SR4-8 M2): an unread deletion owed again (a deletion of the
// same first message), a record of its own (HC2-49), leaves the messages
// owed before owed: the payments delete them all.
func TestDeletionDebt_AnUnreadDeletionOwedAgainKeepsWhatItOwed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	for _, tg := range []int{5, 6, 7} {
		storeTgIn(t, b, shopChat, tg, fmt.Sprintf("MESSAGE %d", tg))
	}
	reads := failRowsRead(t, b.db, "json_each")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 5, 6))
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 5, 7))
	waitAllIdle(t, b)
	assert.Empty(t, memoryIn(b, shopChat))
	reads.Store(false)
	b.payDebts()
	assert.False(t, owes(b, shopChat))
	for _, tg := range []int{5, 6, 7} {
		assert.False(t, storedAnywhere(t, b, fmt.Sprintf("MESSAGE %d", tg)), "message %d deleted for good", tg)
	}
}

// Q7 (scoped SR4-8 M3): owed again with an older newest message, an unread
// deletion keeps the possibly delivered replies it hides: a load still
// leaves the reply out.
func TestDeletionDebt_AnUnreadDeletionOwedAgainKeepsTheRepliesItHides(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	storeTgIn(t, b, shopChat, 5, "MESSAGE 5")
	maybeReplyIn(t, b, 31, "QUESTION", "REPLY THAT MAY HAVE GONE OUT")
	reads := failRowsRead(t, b.db, "json_each")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 5, 900))
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 5))
	waitAllIdle(t, b)
	unloadShop(b)
	assert.Equal(t, []string{"QUESTION"}, memoryIn(b, shopChat), "a load leaves the reply out")
	reads.Store(false)
	b.payDebts()
	assert.False(t, owes(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "REPLY THAT MAY HAVE GONE OUT"))
}

// HC2-49 (blind H-B2 r5 #2, PB2): an unread deletion owed again under the
// same first message is a record of its own, its bounds its own. The
// deletion of 5 and 900 (900: no row) is owed before a possibly delivered
// reply answering 100 is filed; the second deletion of 5, owed after it,
// names no message older than 100. Neither can be that reply: no load hides
// it, and no payment takes it. Merged, the first's 900 paired with the
// second's bound (filedBefore) hid it, and deleted it for good.
func TestDeletionDebt_AnUnreadDeletionOwedAgainKeepsItsOwnBounds(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	storeTgIn(t, b, shopChat, 5, "MESSAGE 5")
	reads := failRowsRead(t, b.db, "json_each")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 5, 900))
	waitAllIdle(t, b)
	reads.Store(false)
	maybeReplyIn(t, b, 100, "QUESTION", "REPLY FILED BETWEEN THE DELETIONS")
	reads.Store(true)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 5))
	waitAllIdle(t, b)
	reads.Store(false)
	assert.Equal(t, 2, unreadRecords(b), "a record each")
	assert.Contains(t, memoryIn(b, shopChat), "REPLY FILED BETWEEN THE DELETIONS", "neither deletion takes it out of memory")
	unloadShop(b)
	assert.Contains(t, memoryIn(b, shopChat), "REPLY FILED BETWEEN THE DELETIONS", "nor hides it from a load")
	b.payDebts()
	assert.False(t, owes(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "MESSAGE 5"), "the deleted message goes for good")
	assert.True(t, storedAnywhere(t, b, "REPLY FILED BETWEEN THE DELETIONS"), "neither payment takes it")
	assert.Equal(t, []string{"QUESTION", "REPLY FILED BETWEEN THE DELETIONS"}, memoryIn(restarted(t, b), shopChat))
}

// Q7 (scoped SR4-8 M6): an unread deletion's payment counts 2 against the
// tick's cap: after 63 payments of one, it waits for the next tick.
func TestDeletionDebt_AnUnreadPaymentCountsTwoAgainstTheCap(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	storeTgIn(t, b, shopChat, 21, "DELETED")
	reads := failRowsRead(t, b.db, "json_each")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21))
	waitAllIdle(t, b)
	reads.Store(false)
	for c := range debtTickStatements - 1 { // paid before shopChat's
		b.owe(chatKey(int64(60000+c)), owedDelete, []uint{uint(900000 + c)}, owedWrite{})
	}
	assert.Equal(t, debtTickStatements-1, b.payDebts())
	assert.Equal(t, 1, unreadRecords(b), "past the cap")
	b.payDebts()
	assert.False(t, owes(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "DELETED"))
}

// Q7 (scoped SR4-8 M12): the possibly delivered step's boundary: a reply
// that answers the newest message the deletion names went out after it,
// so it is not that message: the deletion of the question alone, its rows
// unread, leaves the reply in memory and its row.
func TestDeletionDebt_AnUnreadDeletionOfTheQuestionLeavesItsPossiblyDeliveredReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeReplyIn(t, b, 31, "QUESTION", "REPLY THAT MAY HAVE GONE OUT")
	reads := failRowsRead(t, b.db, "json_each")
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 31))
	waitAllIdle(t, b)
	assert.Equal(t, []string{"REPLY THAT MAY HAVE GONE OUT"}, memoryIn(b, shopChat), "the question alone left")
	reads.Store(false)
	b.payDebts()
	assert.False(t, owes(b, shopChat))
	assert.False(t, storedAnywhere(t, b, "QUESTION"))
	assert.True(t, storedAnywhere(t, b, "REPLY THAT MAY HAVE GONE OUT"))
}

// HC2-48 (blind r5 #1, PB1; H-C1 r1 F3): an unread deletion's payment goes
// by the rows it reads, as its handler does when it reads them (README: a
// deletion takes a possibly delivered reply only for a message no row
// stands for), and by the messages a row stood for that a write took off
// it since the deletion was owed (owedWrite.placed); its hide bound
// (maybeBefore) holds only until then.

// countRowsRead counts the reads of messages whose WHERE clause holds
// want.
func countRowsRead(t *testing.T, db *gorm.DB, want string) *atomic.Int32 {
	t.Helper()
	n := new(atomic.Int32)
	name := "test:count_rows_read_" + want
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == "messages" && strings.Contains(fmt.Sprint(tx.Statement.Clauses["WHERE"].Expression), want) {
			n.Add(1)
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Query().Remove(name) })
	return n
}

// deleteWhileReadFails has the Business deletion of ids handled while the
// reads of their rows fail: their tombstones laid and their deletion owed
// unread.
func deleteWhileReadFails(t *testing.T, b *Bot, ids ...int) {
	t.Helper()
	reads := failRowsRead(t, b.db, "json_each")
	defer reads.Store(false)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, ids...))
	waitAllIdle(t, b)
	require.True(t, owes(b, shopChat))
}

// assertReplyKept asserts that the debt is paid, and that the possibly
// delivered reply text is stored still, and back in memory at a load.
func assertReplyKept(t *testing.T, b *Bot, text string) {
	t.Helper()
	assert.False(t, owes(b, shopChat), "paid")
	assert.True(t, storedAnywhere(t, b, text), "no deleted message was the reply's: a row stood for each")
	assert.Contains(t, memoryIn(restarted(t, b), shopChat), text, "back at a load")
}

// A: message 5, which a row stands for, deleted while the rows' read
// fails: the payment reads its row, and takes no possibly delivered reply.
func TestDeletionDebt_AnUnreadPaymentTakesNoReplyForAMessageARowStandsFor(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeReplyIn(t, b, 3, "QUESTION", "REPLY THAT MAY HAVE GONE OUT")
	storeTgIn(t, b, shopChat, 5, "MESSAGE 5")
	deleteWhileReadFails(t, b, 5)
	assert.NotContains(t, memoryIn(b, shopChat), "REPLY THAT MAY HAVE GONE OUT", "hidden until the payment")
	b.payDebts()
	assert.False(t, storedAnywhere(t, b, "MESSAGE 5"), "the deleted message goes for good")
	assertReplyKept(t, b, "REPLY THAT MAY HAVE GONE OUT")
}

// The pin: the payment of a deletion whose messages all have rows makes no
// possibly delivered read; one of a message no row stands for makes one.
func TestDeletionDebt_AnUnreadPaymentOfMessagesWithRowsReadsNoPossiblyDeliveredReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	storeTgIn(t, b, shopChat, 5, "MESSAGE 5")
	storeTgIn(t, b, shopChat, 6, "MESSAGE 6")
	deleteWhileReadFails(t, b, 5, 6)
	maybeReads := countRowsRead(t, b.db, "possibly_delivered")
	b.payDebts()
	assert.False(t, owes(b, shopChat))
	assert.Zero(t, maybeReads.Load(), "a row stands for each: no possibly delivered read")
	deleteWhileReadFails(t, b, 900)
	b.payDebts()
	assert.False(t, owes(b, shopChat))
	assert.Equal(t, int32(1), maybeReads.Load(), "900 has no row: one read")
}

// B (the setup of ...APhotoWhoseDeletionIsOwedIsNotUploaded, an album's):
// item 56's deletion owed, the album is recorded without it (writeRecord
// leaves it off), and the payment, reading no row for it, counts it placed.
func TestDeletionDebt_AnAlbumItemItsRecordLeftOffTakesNoReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t, candleFarmStream()))
	_ = captureInfo(t)
	_ = captureErrors(t)
	countFetches(t, b.tgBot.(*MockTelegramClient), nil)
	maybeReplyIn(t, b, 31, "QUESTION", "REPLY THAT MAY HAVE GONE OUT")
	items := []*models.Message{shopPhoto(55, "alb", "ALBUM"), shopPhoto(56, "alb", "")}
	row, err := b.storeMediaArrival(items[0], shopTarget, 55, []int{55, 56})
	require.NoError(t, err)
	deleteWhileReadFails(t, b, 56)
	b.handleAlbumMessage(context.Background(), items, row, shopTarget, mediaRequest(context.Background(), shopTarget, customer.ID, customer.Username, "", "", false, "", 0), nil)
	waitAllIdle(t, b)
	require.Equal(t, []int{55}, albumRow(t, b, row.ID).TelegramMessageIDs, "recorded without item 56")
	b.payDebts()
	assertReplyKept(t, b, "REPLY THAT MAY HAVE GONE OUT")
}

// An album uploaded whole, its item 56's deletion owed before its record
// write: the write records both, and the deletion's tombstone then takes 56
// off the row (recordMediaRow, discardIfDeleted, applyDeletionOnce).
func TestDeletionDebt_AnAlbumItemItsTombstoneTookAfterTheRecordTakesNoReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t)
	stub.numberFiles = true
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	countFetches(t, b.tgBot.(*MockTelegramClient), nil)
	maybeReplyIn(t, b, 31, "QUESTION", "REPLY THAT MAY HAVE GONE OUT")
	items := []*models.Message{shopPhoto(55, "alb", "ALBUM"), shopPhoto(56, "alb", "")}
	row, err := b.storeMediaArrival(items[0], shopTarget, 55, []int{55, 56})
	require.NoError(t, err)
	up, err := b.uploadPhotoItems(context.Background(), items, row, shopTarget)
	require.NoError(t, err)
	require.Equal(t, []int{55, 56}, up.messageIDs)
	deleteWhileReadFails(t, b, 56)
	rec := mediaRecord{images: up.fileIDs, items: up.messageIDs, labels: up.labels, album: true, text: up.caption, own: up.captionID}
	kept, ok := b.recordMediaRow(context.Background(), row, rec, shopTarget, "photo")
	require.True(t, ok)
	require.Equal(t, []int{55}, kept.TelegramMessageIDs, "56 taken after the write")
	b.payDebts()
	assertReplyKept(t, b, "REPLY THAT MAY HAVE GONE OUT")
}

// An album's first item deleted as its row was stored, the rows' read
// failing: storeAlbumArrival's look after the store blanks it
// (blankDeletedArrival), and the payment, reading no row for it, counts it
// placed. With a caption the item is the row's own message too; with none
// the row names no message of its own (TelegramMessageID 0), only its item
// (TelegramMessageIDs), which the standing read must read too (H-C2 F1b's
// R6: F1a's m48_standing_own_only, reading the own message alone, failed no
// test before the uncaptioned case).
func TestDeletionDebt_AnAlbumItemBlankedAsItsRowWasStoredTakesNoReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, item := range []struct {
		name, caption string
		own           int
	}{{"captioned", "ALBUM", 55}, {"uncaptioned", "", 0}} {
		t.Run(item.name, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureInfo(t)
			_ = captureErrors(t)
			maybeReplyIn(t, b, 31, "QUESTION", "REPLY THAT MAY HAVE GONE OUT")
			row, err := b.storeMediaArrival(shopPhoto(55, "alb", item.caption), shopTarget, item.own, []int{55})
			require.NoError(t, err)
			require.Equal(t, item.own, row.TelegramMessageID, "its own message, if any")
			deleteWhileReadFails(t, b, 55)
			blanked := b.blankDeletedArrival(row)
			require.Zero(t, blanked.TelegramMessageID)
			require.Empty(t, albumRow(t, b, row.ID).TelegramMessageIDs, "blanked")
			b.payDebts()
			assertReplyKept(t, b, "REPLY THAT MAY HAVE GONE OUT")
		})
	}
}

// Two deletions of message 5, each owed unread (HC2-49: a record each):
// the first's payment deletes its row, and counts it placed in the second,
// whose payment then reads no row for it.
func TestDeletionDebt_AMessageAnEarlierPaymentDeletedTakesNoReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeReplyIn(t, b, 3, "QUESTION", "REPLY THAT MAY HAVE GONE OUT")
	storeTgIn(t, b, shopChat, 5, "MESSAGE 5")
	deleteWhileReadFails(t, b, 5)
	deleteWhileReadFails(t, b, 5)
	require.Equal(t, 2, unreadRecords(b))
	b.payDebts()
	assert.False(t, storedAnywhere(t, b, "MESSAGE 5"))
	assertReplyKept(t, b, "REPLY THAT MAY HAVE GONE OUT")
}

// R2-2 (blind F3): a row a deletion takes whole stood for every message
// it stood for, not only those the deletion named: they count as placed
// all (placedBy), and a deletion owed of one of them, reading no row at its
// payment, takes no possibly delivered reply.

// sentReplyIn files, in shopChat, a reply of the bot's sent as the
// Telegram messages ids (one row standing for all of them), answering the
// customer's message tg, question, stored first.
func sentReplyIn(t *testing.T, b *Bot, tg int, question, text string, ids ...int) Message {
	t.Helper()
	storeTgIn(t, b, shopChat, tg, question)
	turn := filingTurn(t, b, shopChat)
	b.noteSent(turn, delivered{text: text, ids: ids})
	reply, err := b.recordTurnReply(turn, shopChat, text)
	require.NoError(t, err)
	b.finishTurn(turn)
	require.Equal(t, ids, albumRow(t, b, reply.ID).TelegramMessageIDs)
	return reply
}

// The blind P9: a reply sent as messages 901 and 902. 902's deletion is
// owed unread while the reply's row stands for it; 901's, handled with the
// rows read, takes that row whole, for good, and counts 902 placed too: the
// handler, had it read the rows when 902's deletion came, would have found
// that row.
func TestDeletionDebt_AMessageOfARowAnotherDeletionTookWholeTakesNoReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeReplyIn(t, b, 3, "QUESTION", "REPLY THAT MAY HAVE GONE OUT")
	long := sentReplyIn(t, b, 10, "SECOND QUESTION", "LONG REPLY", 901, 902)
	deleteWhileReadFails(t, b, 902)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 901))
	waitAllIdle(t, b)
	require.Zero(t, albumRow(t, b, long.ID).ID, "901's deletion took the reply's row whole, for good")
	b.payDebts()
	assertReplyKept(t, b, "REPLY THAT MAY HAVE GONE OUT")
}

// A row a deletion trims stands for the rest still: the trim counts only
// what it takes off as placed. An album arriving as items 55 and 56; 56's
// deletion owed unread; 55's, handled, trims the row to 56; then the
// retention sweep deletes the row, a write that places nothing (placeOwed).
// 56's payment reads no row for it, and nothing placed it: it takes the
// possibly delivered reply, as one of a message no row stands for does.
func TestDeletionDebt_ATrimCountsOnlyWhatItTakesOffAsPlaced(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeReplyIn(t, b, 31, "QUESTION", "REPLY THAT MAY HAVE GONE OUT")
	row, err := b.storeMediaArrival(shopPhoto(55, "alb", "ALBUM"), shopTarget, 55, []int{55, 56})
	require.NoError(t, err)
	deleteWhileReadFails(t, b, 56)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 55))
	waitAllIdle(t, b)
	trimmed := albumRow(t, b, row.ID)
	require.Equal(t, []int{56}, trimmed.TelegramMessageIDs, "trimmed to 56")
	b.sweepRows([]Message{trimmed})
	require.Zero(t, albumRow(t, b, row.ID).ID, "swept")
	b.payDebts()
	assert.False(t, owes(b, shopChat), "paid")
	assert.False(t, storedAnywhere(t, b, "REPLY THAT MAY HAVE GONE OUT"), "56 was never placed: the reply goes")
}

// R2-3 (scoped A7): the bot's own messages, and those it refused, of an
// unread deletion are read as it is owed (owedWrite.own), as its handler
// reads them, not at its payment. Message 50, refused (noteRefused), is
// deleted while the rows' read fails: the handler counts it the bot's, and
// hides no reply for it. By the payment its refusal's window
// (tombstoneTTL) has lapsed, and notOwn would count it no longer; the
// payment still takes no possibly delivered reply for it.
func TestDeletionDebt_ARefusedMessagesDeletionIsPaidAsItWasOwed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	maybeReplyIn(t, b, 3, "QUESTION", "REPLY THAT MAY HAVE GONE OUT")
	b.noteRefused(shopTarget, 50)
	deleteWhileReadFails(t, b, 50)
	advance(b, tombstoneTTL+time.Second)
	require.Equal(t, []int{50}, b.notOwn(shopChat, []int{50}), "its refusal lapsed")
	b.payDebts()
	assertReplyKept(t, b, "REPLY THAT MAY HAVE GONE OUT")
}

// R2-4 (the scoped reviewer's P1 and P4, in the suite).

// P1: a reply of the bot's sent as two messages, 10 and 11, whose row a
// deletion of either takes whole (cutRow), and a possibly delivered reply
// answering message 3. Each scenario's deletions come in turn, handled (H:
// the rows read) or owed unread while the rows' read fails and paid after
// (F); the possibly delivered reply is kept as the handler keeps it reading
// the rows as each deletion comes: taken when no row stood for a message
// deleted then that is not the bot's own. Each owed scenario ends as its
// twin, handled: every F an H, except where the deletion applied first took
// the row whole while the other's was owed with the row standing for its
// message (both owed, or the second handled): there the twin is both at
// once, "H {10,11}", as the deletion applied counts both messages placed
// (placedBy, R2-2; at 6d56dae those four took the reply). "H 11; H 10" and
// "H 10; H 11" took it too until round 3's R3-1: the second deletion's
// message, left on screen when the first took the row whole, is the bot's
// own since, noted before the row went (noteOwnTaken). Each subtest runs
// its twin itself, on a bot of its own (the scoped F1a round 2 review's N2),
// so a run of any one subtest alone checks it too.
func TestDeletionDebt_ARowThatGoesWholeKeepsTheReplyAsItsHandlerWould(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	type step struct {
		owed bool
		ids  []int
	}
	h := func(ids ...int) step { return step{ids: ids} }
	f := func(ids ...int) step { return step{owed: true, ids: ids} }
	scenarios := []struct {
		name, twin string
		steps      []step
		kept       bool
	}{
		{"H 11", "", []step{h(11)}, true},
		{"F 11", "H 11", []step{f(11)}, true},
		{"H 10", "", []step{h(10)}, true},
		{"F 10", "H 10", []step{f(10)}, true},
		{"H {10,11}", "", []step{h(10, 11)}, true},
		{"F {10,11}", "H {10,11}", []step{f(10, 11)}, true},
		{"H 11; H 10", "", []step{h(11), h(10)}, true}, // 10's deletion came with the row gone: 10 the bot's own (R3-1)
		{"F 11; H 10", "H {10,11}", []step{f(11), h(10)}, true},
		{"F 11; F 10", "H {10,11}", []step{f(11), f(10)}, true},
		{"H 10; H 11", "", []step{h(10), h(11)}, true},
		{"F 10; H 11", "H {10,11}", []step{f(10), h(11)}, true},
		{"F 10; F 11", "H {10,11}", []step{f(10), f(11)}, true},
	}
	stepsOf := make(map[string][]step, len(scenarios))
	for _, sc := range scenarios {
		stepsOf[sc.name] = sc.steps
	}
	// keeps runs steps on a bot of its own, and reports whether the
	// possibly delivered reply is kept.
	keeps := func(t *testing.T, steps []step) bool {
		t.Helper()
		b, _ := historyTestBot(t, nil)
		maybeReplyIn(t, b, 3, "QUESTION", "REPLY THAT MAY HAVE GONE OUT")
		sentReplyIn(t, b, 7, "SECOND QUESTION", "BOT REPLY IN TWO PARTS", 10, 11)
		for _, s := range steps {
			if s.owed {
				deleteWhileReadFails(t, b, s.ids...)
				continue
			}
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, s.ids...))
			waitAllIdle(t, b)
		}
		for range 3 {
			b.payDebts()
		}
		require.False(t, owes(b, shopChat), "paid")
		require.False(t, storedAnywhere(t, b, "BOT REPLY IN TWO PARTS"), "the row went whole")
		return storedAnywhere(t, b, "REPLY THAT MAY HAVE GONE OUT")
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			_ = captureInfo(t)
			_ = captureErrors(t)
			kept := keeps(t, sc.steps)
			assert.Equal(t, sc.kept, kept, "the possibly delivered reply kept")
			if sc.twin != "" {
				assert.Equal(t, keeps(t, stepsOf[sc.twin]), kept, "as %s keeps it, run here", sc.twin)
			}
		})
	}
}

// P4: the deletion of a message of the bot's own (one it deleted itself:
// noteOwnMessages) or of one it refused (noteRefused), which no row stands
// for, takes no possibly delivered reply: handled, or owed unread and paid,
// and paid after the bot counts it its own no longer (pushed off
// ownMessagesPerChat; the refusal past tombstoneTTL): as the deletion was
// owed (owedWrite.own, R2-3).
func TestDeletionDebt_TheBotsOwnOrRefusedMessageTakesNoReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name                  string
		refused, owed, lapsed bool
	}{
		{"own, handled", false, false, false},
		{"own, owed", false, true, false},
		{"own, owed, pushed off before its payment", false, true, true},
		{"refused, handled", true, false, false},
		{"refused, owed", true, true, false},
		{"refused, owed, lapsed before its payment", true, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureInfo(t)
			_ = captureErrors(t)
			maybeReplyIn(t, b, 3, "QUESTION", "REPLY THAT MAY HAVE GONE OUT")
			if c.refused {
				b.noteRefused(shopTarget, 50)
			} else {
				b.noteOwnMessages(shopTarget, 50)
			}
			require.Empty(t, b.notOwn(shopChat, []int{50}), "the bot's")
			if c.owed {
				deleteWhileReadFails(t, b, 50)
			} else {
				b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 50))
				waitAllIdle(t, b)
			}
			if c.lapsed {
				if c.refused {
					advance(b, tombstoneTTL+time.Second)
				} else {
					for id := range ownMessagesPerChat {
						b.noteOwnMessages(shopTarget, 1000+id)
					}
				}
				require.Equal(t, []int{50}, b.notOwn(shopChat, []int{50}), "the bot's no longer")
			}
			b.payDebts()
			assertReplyKept(t, b, "REPLY THAT MAY HAVE GONE OUT")
		})
	}
}

// C1 (the blind F1a round 2 review's N1, its probes P11 and P11b ported):
// the deletions oweBuried owes, those whose application a record write's
// or an arrival's blanking read again leaves undone, are of messages a row
// stood for as they were owed (buriedOf). Their records are filed with
// every message placed, so the payment takes no possibly delivered reply:
// not one the deletion's handler kept, nor one filed after the deletion.
// It still applies the deletion to a row that stands for its message.

// failRowReadByID fails, while armed, a read of messages whose WHERE holds
// the condition "id = ?" among its own: a row read again by its id
// (writeRecord's, blankDeletedArrival's). The blind review's
// r2FailRowByIDRead.
func failRowReadByID(t *testing.T, db *gorm.DB) *atomic.Bool {
	t.Helper()
	arm := new(atomic.Bool)
	const name = "test:fail_row_read_by_id"
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		if !arm.Load() || tx.Statement.Table != "messages" {
			return
		}
		where, ok := tx.Statement.Clauses["WHERE"].Expression.(clause.Where)
		if !ok {
			return
		}
		for _, e := range where.Exprs {
			if x, ok := e.(clause.Expr); ok && x.SQL == "id = ?" {
				_ = tx.AddError(errors.New("disk I/O error"))
				return
			}
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Query().Remove(name) })
	return arm
}

// buryWhileReadAgainFails has album row's write miss its compare and its
// read again fail, the album's record write onto it (writeRecord) or the
// blanking of its first item (blankDeletedArrival) by path: the deletions
// of its messages handled by then are owed (oweBuried).
func buryWhileReadAgainFails(t *testing.T, b *Bot, row Message, path string) {
	t.Helper()
	reads := failRowReadByID(t, b.db)
	reads.Store(true)
	defer reads.Store(false)
	if path == "writeRecord" {
		rec := mediaRecord{images: []string{"file-55", "file-56"}, items: []int{55, 56}, album: true, text: "ALBUM", own: 55}
		_, ok, err := b.recordAlbum(row, rec)
		require.Error(t, err, "its read again failed")
		require.False(t, ok)
	} else {
		b.blankDeletedArrival(row)
	}
	require.True(t, owes(b, shopChat), "the buried deletion owed")
}

// P11: the album's item deleted with the database healthy: its handler
// finds the row, trims the item off it, and keeps the possibly delivered
// reply. The write then misses (the trim changed the row) and its read
// again fails: the buried deletion's payment keeps the reply too, and
// makes no possibly delivered read. At 742b9e3 it took the reply: the
// memory after a restart read ["QUESTION"].
func TestDeletionDebt_ABuriedDeletionsPaymentKeepsTheReplyItsHandlerKept(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		path    string
		deleted int
	}{
		{"writeRecord", 56},         // an item the record write finds taken off
		{"blankDeletedArrival", 55}, // the album's first item, deleted as its row was stored
	} {
		t.Run(c.path, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureInfo(t)
			_ = captureErrors(t)
			maybeReplyIn(t, b, 31, "QUESTION", "PD REPLY")
			row, err := b.storeMediaArrival(shopPhoto(55, "alb", "ALBUM"), shopTarget, 55, []int{55, 56})
			require.NoError(t, err)
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, c.deleted))
			waitAllIdle(t, b)
			require.False(t, owes(b, shopChat))
			require.True(t, storedAnywhere(t, b, "PD REPLY"), "the handler found the row: the reply stays")
			require.True(t, b.buried(shopChat, c.deleted), "its tombstone")
			buryWhileReadAgainFails(t, b, row, c.path)
			maybeReads := countRowsRead(t, b.db, "possibly_delivered")
			for range 3 {
				b.payDebts()
			}
			assert.Zero(t, maybeReads.Load(), "every message placed: no possibly delivered read")
			assert.False(t, owes(b, shopChat), "paid")
			assert.True(t, storedAnywhere(t, b, "PD REPLY"), "a row stood for the message: the reply stays")
			assert.Equal(t, []string{"QUESTION", "PD REPLY"}, memoryIn(restarted(t, b), shopChat), "back at a load")
		})
	}
}

// P11b: P11's record write, the possibly delivered reply filed after the
// item's deletion was handled (README: one filed after the deletion is
// never taken). At 742b9e3 the buried record's bound, set as it was owed,
// took it.
func TestDeletionDebt_ABuriedDeletionsPaymentKeepsAReplyFiledAfterTheDeletion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	row, err := b.storeMediaArrival(shopPhoto(55, "alb", "ALBUM"), shopTarget, 55, []int{55, 56})
	require.NoError(t, err)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 56))
	waitAllIdle(t, b)
	require.False(t, owes(b, shopChat))
	maybeReplyIn(t, b, 31, "QUESTION", "PD REPLY FILED AFTER")
	buryWhileReadAgainFails(t, b, row, "writeRecord")
	for range 3 {
		b.payDebts()
	}
	assert.False(t, owes(b, shopChat), "paid")
	assert.True(t, storedAnywhere(t, b, "PD REPLY FILED AFTER"), "filed after the deletion: never taken")
}

// The pin: a buried deletion whose row still stands for its message at the
// payment (its deletion handled before the row was stored, so no handler
// trimmed it) is applied to the row: the item goes off it.
func TestDeletionDebt_ABuriedDeletionsPaymentStillAppliesTheDeletion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 56)) // before its album's row is stored
	waitAllIdle(t, b)
	require.True(t, b.buried(shopChat, 56))
	row, err := b.storeMediaArrival(shopPhoto(55, "alb", "ALBUM"), shopTarget, 55, []int{55, 56})
	require.NoError(t, err)
	require.NoError(t, b.db.Model(&Message{}).Where("id = ?", row.ID).Update("text", "ALBUM, EDITED").Error) // the write's compare misses
	buryWhileReadAgainFails(t, b, row, "writeRecord")
	require.Equal(t, []int{55, 56}, albumRow(t, b, row.ID).TelegramMessageIDs, "the row stands for 56 still")
	for range 3 {
		b.payDebts()
	}
	assert.False(t, owes(b, shopChat), "paid")
	assert.Equal(t, []int{55}, albumRow(t, b, row.ID).TelegramMessageIDs, "the deletion applied to the row")
}
