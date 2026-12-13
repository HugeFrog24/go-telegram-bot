package main

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// N3 (H-B2 r3, blind r2 #3, scoped SR2-2): a tidy tick's debt payments are
// bounded. They run after the in-memory sweeps; they stop at the first
// payment that fails (debtTickFailures), so a failing database costs a
// tick one payment whatever the debt (an owed delete's: one statement; the
// others' are in debt.go's bounds comment); the next tick starts after the
// payment that failed, so none starves the others; owed deletes and purges
// go in batches of deletionChunk rows, one statement each, payments
// weighing at most debtTickStatements a tick (each 1); and they end with
// the context of the tick, the bot's.

// countDeletes counts, from now on, the deletes of messages, failing them
// while fail says so, in a callback before their transactions.
func countDeletes(t *testing.T, db *gorm.DB, fail func(tx *gorm.DB) bool) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	name := "test:count_deletes"
	require.NoError(t, db.Callback().Delete().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table != "messages" {
			return
		}
		n.Add(1)
		if fail(tx) {
			_ = tx.AddError(errors.New("database is locked"))
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Delete().Remove(name) })
	return &n
}

// owedTotal is how many writes b owes in all.
func owedTotal(b *Bot) int {
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	total := 0
	for _, debt := range b.owed {
		total += len(debt)
	}
	return total
}

// rowIDs is n row ids from first on.
func rowIDs(first, n int) []uint {
	ids := make([]uint, n)
	for i := range ids {
		ids[i] = uint(first + i)
	}
	return ids
}

// A failing database costs a tick one statement when it owes deletes,
// however many.
func TestDebtPay_AFailingDatabaseCostsATickOneStatement(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	for chat := int64(1); chat <= 20; chat++ {
		b.owe(chatKey(7800+chat), owedDelete, rowIDs(int(chat)*1000, 10), owedWrite{})
	}
	statements := countDeletes(t, b.db, func(*gorm.DB) bool { return true })
	b.payDebts()
	assert.EqualValues(t, 1, statements.Load(), "the first failure ends the tick's payments")
	assert.Equal(t, 200, owedTotal(b), "nothing paid")
}

// A write that always fails starves no other: each tick starts after the
// write that failed last.
func TestDebtPay_AWriteThatAlwaysFailsStarvesNoOther(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.owe(chatKey(7901), owedSettle, []uint{500000}, owedWrite{fix: true, marks: []uint{1}}) // first in the order
	for chat := int64(7902); chat <= 7905; chat++ {
		b.owe(chatKey(chat), owedDelete, rowIDs(int(chat)*10, 3), owedWrite{})
	}
	failSettles(t, b.db) // the settle always fails
	for range 2 {
		b.payDebts()
	}
	assert.Equal(t, 1, owedTotal(b), "everything else paid")
	assert.True(t, owes(b, chatKey(7901)), "the failing write is still owed")
}

// Owed deletes and purges go in batches of deletionChunk rows, one
// statement each, each weighing 1 against the tick's cap
// (debtTickStatements): a debt of 10,000 rows owed a delete and a purge
// each is paid in one tick of 40 statements.
func TestDebtPay_DeletesAndPurgesGoInBatches(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	ids := rowIDs(1, 10000)
	b.owe(chatKey(8001), owedDelete, ids, owedWrite{})
	b.owe(chatKey(8001), owedPurge, ids, owedWrite{})
	statements := countDeletes(t, b.db, func(*gorm.DB) bool { return false })
	b.payDebts()
	assert.EqualValues(t, 40, statements.Load(), "20 batches of deletes, 20 of purges")
	assert.Zero(t, owedTotal(b), "paid in one tick")

	// Past the cap, the rest waits for the next tick.
	b.owe(chatKey(8002), owedDelete, rowIDs(20001, deletionChunk*(debtTickStatements+6)), owedWrite{})
	statements.Store(0)
	b.payDebts()
	assert.EqualValues(t, debtTickStatements, statements.Load(), "a tick makes at most its cap")
	assert.Equal(t, 6*deletionChunk, owedTotal(b))
	b.payDebts()
	assert.Zero(t, owedTotal(b), "the next tick pays the rest")
}

// A batched purge marks the database erased; a batch that fails settles
// nothing.
func TestDebtPay_ABatchedPurgeMarksTheDatabaseErasedAndAFailedBatchSettlesNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	b.owe(chatKey(8101), owedPurge, rowIDs(1, 3), owedWrite{})
	fail := new(atomic.Bool)
	fail.Store(true)
	countDeletes(t, b.db, func(*gorm.DB) bool { return fail.Load() })
	b.walErased().Store(false)
	b.payDebts()
	assert.Equal(t, 3, owedTotal(b), "a failed batch settles none of its rows")
	assert.False(t, b.walErased().Load())
	fail.Store(false)
	b.payDebts()
	assert.Zero(t, owedTotal(b), "a batch that goes through settles each of its rows")
	assert.True(t, b.walErased().Load(), "a paid purge marks the database erased")
}

// The payments end with their context: a tick whose context ended (the bot
// stopping) makes no statement, and one whose context ends during a
// statement makes none after it.
func TestDebtPay_PaymentsEndWithTheirContext(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	b.owe(chatKey(8201), owedDelete, rowIDs(1, 3), owedWrite{})
	b.owe(chatKey(8202), owedDelete, rowIDs(10, 3), owedWrite{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	statements := countDeletes(t, b.db, func(*gorm.DB) bool { return false })
	b.payDebtsIn(ctx)
	assert.Zero(t, statements.Load(), "an ended context: no statement")

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, b.db.Callback().Delete().Before("gorm:begin_transaction").Register("test:stop_mid_tick", func(*gorm.DB) { cancel() }))
	t.Cleanup(func() { _ = b.db.Callback().Delete().Remove("test:stop_mid_tick") })
	b.payDebtsIn(ctx)
	assert.EqualValues(t, 1, statements.Load(), "the bot stops during the first statement: none after it")
	assert.Equal(t, 6, owedTotal(b), "the statement it ended fails, and stays owed")
}

// The in-memory sweeps run before the payments: a database that answers
// each statement only after a wait delays none of them.
func TestDebtPay_TheInMemorySweepsRunBeforeThePayments(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	storeUserText(t, b, 8301, "hello")
	b.owe(chatKey(8302), owedDelete, rowIDs(1, 3), owedWrite{})
	advance(b, 2*memoryIdle)
	var loadedAtPayment atomic.Bool
	countDeletes(t, b.db, func(*gorm.DB) bool {
		if loaded(b, chatKey(8301)) {
			loadedAtPayment.Store(true) // any payment that ran before the idle sweep
		}
		time.Sleep(20 * time.Millisecond)
		return true
	})
	b.sweepState()
	assert.False(t, loadedAtPayment.Load(), "the idle memory was unloaded before the payments ran")
}

// M2S-d: a payment takes off only the record it paid: a trim owed again
// during its payment, merged with another message, stays owed, and the tick
// counts no write paid, as its record is still owed (settleUnit; scoped E1
// L4).
func TestDebtPay_AWriteOwedAgainDuringItsPaymentStaysOwed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, album := albumOwedIn(t)
	b.owe(shopChat, owedTrim, []uint{album.ID}, owedWrite{gone: map[int]bool{11: true}})
	var once sync.Once
	name := "test:owe_again_mid_trim"
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == "messages" && slices.Contains(tx.Statement.Selects, "TelegramMessageIDs") {
			once.Do(func() { b.owe(shopChat, owedTrim, []uint{album.ID}, owedWrite{gone: map[int]bool{12: true}}) })
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
	paid := b.payDebts()
	w := owedRecord(t, b, shopChat, album.ID, owedTrim)
	assert.True(t, w.gone[12], "the message owed again is still owed")
	assert.Zero(t, paid, "the tick counts no write paid")
}

// P6 (H-B2 r4, scoped SR3-2): a settle's statements take the tick's
// context: a stop during its statement ends it, and nothing is paid.
// Scoped RP3, inverted.
func TestDebtPay_ASettlesStatementsEndWithTheTick(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	k := chatKey(7451)
	storeUserText(t, b, 7451, "Q-CTX")
	turn := filingTurn(t, b, k)
	settles := failSettles(t, b.db)
	_, err := b.recordTurnReply(turn, k, "REPLY-CTX")
	require.NoError(t, err)
	b.finishTurn(turn)
	settles.Store(false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var fired atomic.Bool
	name := "test:stop_mid_settle"
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		if set, ok := tx.Statement.Dest.(map[string]any); ok {
			if _, settling := set["answers_telegram_id"]; settling && fired.CompareAndSwap(false, true) {
				cancel() // the bot stops during the settle's statement
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove(name) })
	assert.Zero(t, b.payDebtsIn(ctx), "the settle ends with the tick's context")
	assert.True(t, owes(b, k), "still owed")
}

// P6: the tidy loop's ticks pay with the bot's context: a stop during a
// tick's first payment makes no other.
func TestDebtPay_TheTidyTicksPayWithTheBotsContext(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	for chat := int64(8401); chat <= 8403; chat++ {
		b.owe(chatKey(chat), owedDelete, rowIDs(int(chat)*10, 3), owedWrite{})
	}
	b.jobs.tidy = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var statements atomic.Int32
	name := "test:stop_after_first_payment"
	require.NoError(t, b.db.Callback().Delete().After("gorm:commit_or_rollback_transaction").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == "messages" && statements.Add(1) == 1 {
			cancel() // the bot stops as the first payment goes through
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Delete().Remove(name) })
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.tidy(ctx)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("tidy did not stop")
	}
	assert.EqualValues(t, 1, statements.Load(), "no payment after the stop")
	assert.Equal(t, 6, owedTotal(b))
}

// P8 (scoped SR3-7): each sweep of the tick runs on its own: one that
// panics skips none of the others, nor the payments.
func TestDebtPay_ASweepThatPanicsSkipsNothingElse(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.userLimitersMu.Lock()
	b.userLimiters[424242] = nil // the limiter sweep panics on it
	b.userLimitersMu.Unlock()
	b.owe(chatKey(8501), owedDelete, rowIDs(1, 3), owedWrite{})
	storeUserText(t, b, 8502, "hello")
	advance(b, 2*memoryIdle)
	assert.NotPanics(t, b.sweepState)
	assert.Zero(t, owedTotal(b), "the payments ran")
	assert.False(t, loaded(b, chatKey(8502)), "and the idle sweep")
	require.True(t, b.userLimitersMu.TryLock(), "the sweep that panicked holds no lock")
	delete(b.userLimiters, 424242)
	b.userLimitersMu.Unlock()
}

// HC2-54: a tick builds its payments in debtPos order from where it
// resumes, one conversation at a time, and only as many as its cap takes:
// the payments the base's tick made, in its order, which built and sorted
// every one of every conversation.

// baseDebtPosBefore is debtPos.before as the base had it (51d5a5e).
func baseDebtPosBefore(p, q debtPos) bool {
	switch {
	case p.k.businessConnectionID != q.k.businessConnectionID:
		return p.k.businessConnectionID < q.k.businessConnectionID
	case p.k.chatID != q.k.chatID:
		return p.k.chatID < q.k.chatID
	case p.k.threadID != q.k.threadID:
		return p.k.threadID < q.k.threadID
	case p.op != q.op:
		return p.op < q.op
	}
	return p.id < q.id
}

// baseAllUnits is every payment b's debts make, in debtPos order, built
// and sorted as the base's debtUnitsLocked did. The caller holds
// chatMemoriesMu.
func baseAllUnits(b *Bot) []debtUnit {
	var units []debtUnit
	for k, debt := range b.owed {
		batches := map[owedOp][]uint{}
		for key, w := range debt {
			switch key.op {
			case owedDelete, owedPurge:
				batches[key.op] = append(batches[key.op], key.id)
			default:
				units = append(units, debtUnit{pos: debtPos{k: k, op: key.op, id: key.id}, w: w})
			}
		}
		for op, ids := range batches {
			slices.Sort(ids)
			for chunk := range slices.Chunk(ids, deletionChunk) {
				u := debtUnit{pos: debtPos{k: k, op: op, id: chunk[0]}, ids: chunk}
				for _, id := range chunk {
					u.ws = append(u.ws, debt[owedKey{id: id, op: op}])
				}
				units = append(units, u)
			}
		}
	}
	slices.SortFunc(units, func(a, c debtUnit) int {
		switch {
		case baseDebtPosBefore(a.pos, c.pos):
			return -1
		case baseDebtPosBefore(c.pos, a.pos):
			return 1
		}
		return 0
	})
	return units
}

// baseTickUnits is the payments the base's tick (payDebtsIn at 51d5a5e)
// went through, in its order, as far as its cap reached: every unit
// (baseAllUnits) from the first after resume (the first, unless resumed)
// around, until the first whose cost would pass the cap. The caller holds
// chatMemoriesMu.
func baseTickUnits(b *Bot, resume debtPos, resumed bool) []debtUnit {
	units := baseAllUnits(b)
	start := 0
	if resumed {
		start = len(units)
		for i, u := range units {
			if baseDebtPosBefore(resume, u.pos) {
				start = i
				break
			}
		}
	}
	var reached []debtUnit
	spent := 0
	for i := range units {
		u := units[(start+i)%len(units)]
		if spent > 0 && spent+u.cost() > debtTickStatements {
			break
		}
		spent += u.cost()
		reached = append(reached, u)
	}
	return reached
}

// logDebtBuilds logs, for a resume whose two builds differ (R7: the scoped
// F1b review's S9, as its P5 dumps one), both builds made again and
// whether they still differ, the places each reaches, each one's units of
// the resume conversation, and the debt's keys there, sorted. The caller
// holds chatMemoriesMu.
func logDebtBuilds(t *testing.T, b *Bot, resume debtPos, resumed bool) {
	t.Helper()
	want, got := baseTickUnits(b, resume, resumed), b.debtUnitsLocked(resume, resumed)
	places := func(units []debtUnit, k *convKey) []debtPos {
		var ps []debtPos
		for _, u := range units {
			if k == nil || u.pos.k == *k {
				ps = append(ps, u.pos)
			}
		}
		return ps
	}
	keys := slices.SortedFunc(maps.Keys(b.owed[resume.k]), func(p, q owedKey) int {
		return cmp.Or(cmp.Compare(p.op, q.op), cmp.Compare(p.id, q.id))
	})
	t.Logf("built again: the base's %d, the code's %d, equal %v\nthe base's build: %+v\nthe code's build: %+v\n"+
		"the base's units of %+v: %+v\nthe code's units there: %+v\nthe debt's keys there: %+v",
		len(want), len(got), assert.ObjectsAreEqual(want, got), places(want, nil), places(got, nil),
		resume.k, places(baseAllUnits(b), &resume.k), places(b.convUnitsLocked(resume.k), nil), keys)
}

// owesUnitsMix owes, over five conversations (a private chat first, with
// 70 settles: a tick from it fills its cap of 64 exactly), deletes and
// purges in batches (1,200 deletes make three), trims, settles and unread
// deletions, each costing 1 or 2.
func owesUnitsMix(b *Bot) {
	for id := range 70 {
		b.owe(chatKey(81001), owedSettle, []uint{uint(9000 + id)}, owedWrite{})
	}
	b.owe(chatKey(81002), owedDelete, rowIDs(20000, 1200), owedWrite{})
	b.owe(chatKey(81002), owedPurge, rowIDs(30000, 10), owedWrite{})
	for id := range 5 {
		b.owe(chatKey(81002), owedTrim, []uint{uint(40000 + id)}, owedWrite{gone: map[int]bool{id + 1: true}})
	}
	shop, topic := convKey{businessConnectionID: "bc1", chatID: 81003}, convKey{businessConnectionID: "bc1", chatID: 81003, threadID: 4}
	for id := range 10 {
		b.owe(shop, owedUnread, []uint{0}, owedWrite{gone: map[int]bool{100 + id: true}})
	}
	b.owe(shop, owedSettle, rowIDs(50000, 3), owedWrite{})
	b.owe(shop, owedDelete, []uint{50100}, owedWrite{})
	for id := range 3 {
		b.owe(topic, owedTrim, []uint{uint(60000 + id)}, owedWrite{gone: map[int]bool{id + 1: true}})
	}
	b.owe(topic, owedUnread, []uint{0, 0}, owedWrite{gone: map[int]bool{200: true}})
	b.owe(convKey{businessConnectionID: "bc1", chatID: 81009}, owedDelete, rowIDs(70000, 600), owedWrite{})
}

// The tick's build, from each place it may resume at (none; before every
// payment; at a payment; within a batch of rows, between it and the next
// payment; in a conversation that owes nothing; after every payment), is
// the base's: the same payments, in the same order, stopping where its cap
// does.
func TestDebtPay_ATickBuildsThePaymentsTheBaseMadeInItsOrder(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	owesUnitsMix(b)
	small, _ := historyTestBot(t, nil) // a debt under the cap: a tick reaches round to where it resumed
	small.owe(chatKey(82001), owedSettle, rowIDs(100, 4), owedWrite{})
	small.owe(chatKey(82001), owedDelete, rowIDs(200, 3), owedWrite{})
	small.owe(chatKey(82002), owedSettle, rowIDs(300, 2), owedWrite{})
	for _, bot := range []*Bot{b, small} {
		bot.chatMemoriesMu.RLock()
		all := baseAllUnits(bot)
		require.NotEmpty(t, all)
		batch := slices.IndexFunc(all, func(u debtUnit) bool { return len(u.ids) > 1 })
		require.GreaterOrEqual(t, batch, 0, "a batch of rows")
		resumes := []debtPos{{}, all[0].pos, all[len(all)/2].pos, all[len(all)-1].pos,
			{k: all[batch].pos.k, op: all[batch].pos.op, id: all[batch].pos.id + 1}, // within a batch: between it and the next
			{k: convKey{businessConnectionID: "bc1", chatID: 81005}},
			{k: convKey{businessConnectionID: "zz", chatID: 1}}}
		for i := range all {
			if i%7 == 3 {
				resumes = append(resumes, all[i].pos)
			}
		}
		assert.Equal(t, baseTickUnits(bot, debtPos{}, false), bot.debtUnitsLocked(debtPos{}, false), "not resumed")
		for _, resume := range resumes {
			assert.Equal(t, baseTickUnits(bot, resume, true), bot.debtUnitsLocked(resume, true), "resumed at %+v", resume)
		}
		bot.chatMemoriesMu.RUnlock()
	}
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	units := b.debtUnitsLocked(debtPos{}, false)
	require.Len(t, units, debtTickStatements, "from the first conversation's 70 settles: the cap, exactly")
}

// Ticks pay the payments the base's ticks paid, in its order, across where
// each resumes: a settle that always fails ends each tick, and the next
// starts after it, so the rest is paid around it.
func TestDebtPay_TicksPayWhatTheBasePaidAcrossWhereTheyResume(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	owesUnitsMix(b)
	failing := convKey{businessConnectionID: "bc1", chatID: 81004}
	b.owe(failing, owedSettle, []uint{555}, owedWrite{fix: true, marks: []uint{1}})
	failSettles(t, b.db)
	for tick := 0; owedTotal(b) > 1; tick++ {
		require.Less(t, tick, 20, "the debt is paid around the failing settle")
		b.chatMemoriesMu.RLock()
		want := baseTickUnits(b, b.debtResume, b.debtResumed)
		b.chatMemoriesMu.RUnlock()
		paid, owed := 0, owedTotal(b)
		last := want[len(want)-1]
		for _, u := range want {
			if u.pos.k == failing {
				last = u // the tick ends with it
				break
			}
			paid += max(len(u.ids), 1)
		}
		assert.Equal(t, paid, b.payDebts(), "tick %d", tick)
		assert.Equal(t, owed-paid, owedTotal(b), "tick %d", tick)
		b.chatMemoriesMu.RLock()
		assert.Equal(t, last.pos, b.debtResume, "tick %d resumes after what it reached last", tick)
		b.chatMemoriesMu.RUnlock()
	}
	assert.True(t, owes(b, failing), "only the failing settle is left")
}

// R2-4 (the scoped reviewer's P3, in the suite): the build against the
// base's (baseTickUnits) over random debts, from every kind of place a tick
// may resume at. Each round owes, over up to 12 conversations (private
// chats, groups, topics, two connections), random settles, deletes and
// purges (past 500, in batches), trims and unread deletions, a quarter of
// the rounds up to 40 times as many; the places: none, every payment's (past
// 40 payments: the first and last, each conversation's first and last, and
// 30 at random), each one's id one less and one more, each conversation's
// start and end, conversations owing nothing (between, before every one,
// after every one), and the zero place resumed. The seed is logged. A fixed
// case comes first (N3, below).
func TestDebtPay_ATickBuildsTheBasesPaymentsFromEveryPlaceItResumesAt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewPCG(seed, 0x54)) //nolint:gosec // G404: a test's sequence, not a secret
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	var pool []convKey
	for _, conn := range []string{"", "bc1", "bc2"} {
		for _, chat := range []int64{-1001, -7, 5, 81001, 81002} {
			for _, thread := range []int{0, 4} {
				if conn == "" || chat > 0 {
					pool = append(pool, convKey{businessConnectionID: conn, chatID: chat, threadID: thread})
				}
			}
		}
	}
	// N3 (the scoped F1a round 2 review): a fixed case first, that a build
	// going on past a payment of the resume conversation's own part that
	// does not fit (s54_last_skips_on) fails on every run. Resumed at A's
	// settle, the tick builds C's 63 settles (63), then A's part at or
	// before it: its trim (2) does not fit, and the build stops there,
	// though A's settle (1) would.
	a, c := convKey{chatID: 5}, convKey{chatID: 81001}
	b.owe(a, owedTrim, []uint{1}, owedWrite{gone: map[int]bool{1: true}})
	b.owe(a, owedSettle, []uint{1}, owedWrite{})
	for id := range debtTickStatements - 1 {
		b.owe(c, owedSettle, []uint{uint(1 + id)}, owedWrite{})
	}
	b.chatMemoriesMu.RLock()
	resume := debtPos{k: a, op: owedSettle, id: 1}
	want, got := baseTickUnits(b, resume, true), b.debtUnitsLocked(resume, true)
	b.chatMemoriesMu.RUnlock()
	require.Len(t, want, debtTickStatements-1, "C's settles: A's trim does not fit after them")
	require.Equal(t, want, got, "the fixed case")
	randomIDs := func(n int) []uint {
		ids := make([]uint, rng.IntN(1+n))
		for i := range ids {
			ids[i] = uint(1 + rng.IntN(3000))
		}
		return ids
	}
	for round := range 60 {
		b.chatMemoriesMu.Lock()
		b.owed, b.unread, b.unreadSeq = nil, nil, 0
		b.chatMemoriesMu.Unlock()
		convs := slices.Clone(pool)
		rng.Shuffle(len(convs), func(i, j int) { convs[i], convs[j] = convs[j], convs[i] })
		scale := 1
		if rng.IntN(4) == 0 {
			scale = 40
		}
		for _, k := range convs[:1+rng.IntN(12)] {
			n := 1 + rng.IntN(scale)
			for range rng.IntN(1 + 3*n) {
				b.owe(k, owedSettle, []uint{uint(1 + rng.IntN(3000))}, owedWrite{})
			}
			if rng.IntN(2) == 0 {
				b.owe(k, owedDelete, randomIDs(60*n), owedWrite{hard: rng.IntN(2) == 0})
			}
			if rng.IntN(3) == 0 {
				b.owe(k, owedPurge, randomIDs(30*n), owedWrite{})
			}
			for range rng.IntN(1 + 2*n) {
				b.owe(k, owedTrim, []uint{uint(1 + rng.IntN(3000))}, owedWrite{gone: map[int]bool{1 + rng.IntN(50): true}})
			}
			for range rng.IntN(1 + 3*n) {
				b.owe(k, owedUnread, []uint{0}, owedWrite{gone: map[int]bool{1 + rng.IntN(50): true}, maybeBefore: rng.IntN(3)})
			}
		}
		b.chatMemoriesMu.RLock()
		all := baseAllUnits(b)
		picked := all
		if len(all) > 40 {
			picked = []debtUnit{all[0], all[len(all)-1]}
			for i := 1; i < len(all); i++ {
				if all[i].pos.k != all[i-1].pos.k {
					picked = append(picked, all[i-1], all[i])
				}
			}
			for range 30 {
				picked = append(picked, all[rng.IntN(len(all))])
			}
		}
		resumes := []debtPos{{}, {k: convKey{businessConnectionID: "zzz", chatID: 1}}, {k: convKey{chatID: -999999}}}
		for _, u := range picked {
			resumes = append(resumes, u.pos, debtPos{k: u.pos.k, op: u.pos.op, id: u.pos.id + 1})
			if u.pos.id > 0 {
				resumes = append(resumes, debtPos{k: u.pos.k, op: u.pos.op, id: u.pos.id - 1})
			}
		}
		for _, k := range pool {
			resumes = append(resumes, debtPos{k: k}, debtPos{k: k, op: owedUnread + 1}, debtPos{k: k, op: owedUnread, id: 1 << 30})
		}
		same := func(resume debtPos, resumed bool) bool { // none built is none, nil or empty
			want, got := baseTickUnits(b, resume, resumed), b.debtUnitsLocked(resume, resumed)
			if len(want) == 0 && len(got) == 0 {
				return true
			}
			if assert.Equal(t, want, got, "seed %d, round %d: resumed (%v) at %+v", seed, round, resumed, resume) {
				return true
			}
			logDebtBuilds(t, b, resume, resumed)
			return false
		}
		ok := same(debtPos{}, false)
		for _, resume := range resumes {
			if !ok {
				break
			}
			ok = same(resume, true)
		}
		b.chatMemoriesMu.RUnlock()
		if !ok {
			return
		}
	}
}
