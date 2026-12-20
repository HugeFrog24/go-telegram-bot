package main

import (
	"cmp"
	"slices"
	"sync"
	"time"
)

// L1 (H3, EXT-4): a conversation's memory is unloaded once it is idle, and
// loaded again from the database on its next use (getOrCreateChatMemory),
// so a bot's memory stays bounded however many users, chats and topics it
// has, and nothing a conversation that comes back sees changes. A memory is
// idle only while nothing of its conversation is in flight (busyKeysLocked):
// no turn (its collected work with it), no waiting batch, no media turn
// waiting, no text on its way, and no hold (hold): an update being handled,
// an album being buffered or flushed, a deferred restart, a clear whose
// rows are being deleted. What the memory holds that no row does, its
// clears' cutoffs and marks, is kept apart while it is unloaded (keptClears)
// and restored as it loads; everything else (stand-downs, answered marks,
// stripped uploads, edits, the window) is in its rows, and a load reads it
// as after a restart.
const (
	// memoryIdle is how long a memory goes unused before the minute sweep
	// unloads it.
	memoryIdle = 60 * time.Minute
	// memoryCap is how many memories a bot keeps loaded at most: loading
	// one more unloads the least recently used of those not in flight,
	// down to memoryLowWater, so the pass runs once a thousand loads.
	memoryCap      = 10000
	memoryLowWater = 9000
	// clearKeep is how long the clear state of an unloaded memory is kept
	// after its newest clear, and a bot-wide cutoff after its clear: a row
	// cutoff decides only for a row stored before its clear that has not
	// joined, which every path re-reads or re-writes just before it places a
	// message, so once the clear's delete is done it decides for moments; a
	// mark of a clear (siblingCleared) only for an update still to come,
	// which Telegram keeps 24 hours at most. One whose delete failed is kept
	// for the process's life (clearFailed), as before eviction.
	clearKeep = 24 * time.Hour
	// memorySweepChunk is how many memories one hold of chatMemoriesMu sweeps at
	// most (A1: a few milliseconds a hold at 10,000).
	memorySweepChunk = 2000
	// capRetryMargin is how many more memories a load must find loaded,
	// after a cap pass that could not get down to the low water mark (most
	// in flight), before it runs the pass again (M9); the next tidy tick
	// lets the next load run it anyway (rearmCapPass).
	capRetryMargin = 100
)

// hold marks conversation k in flight until the returned release runs: its
// memory is not unloaded meanwhile, and counts as used when it is released
// (released, read by the next sweep or cap pass: noteReleasesLocked).
// Releasing twice is releasing once. holdsMu is a leaf, and hold and its
// release take no other lock (M1): either may run under any lock.
func (b *Bot) hold(k convKey) (release func()) {
	b.holdsMu.Lock()
	if b.holds == nil {
		b.holds = make(map[convKey]int)
	}
	b.holds[k]++
	b.holdsMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			now := b.monotonic()
			b.holdsMu.Lock()
			defer b.holdsMu.Unlock()
			if b.holds[k]--; b.holds[k] <= 0 {
				delete(b.holds, k)
			}
			if b.released == nil {
				b.released = make(map[convKey]time.Duration)
			}
			b.released[k] = max(b.released[k], now)
		})
	}
}

// noteReleasesLocked notes each loaded memory whose hold was released
// since it last ran as used when it was (hold), and forgets those times.
// The caller holds chatMemoriesMu, for reading at least, and holdsMu.
func (b *Bot) noteReleasesLocked() {
	for k, at := range b.released {
		mem := b.chatMemories[k]
		for mem != nil {
			used := mem.lastUsed.Load()
			if int64(at) <= used || mem.lastUsed.CompareAndSwap(used, int64(at)) {
				break
			}
		}
	}
	clear(b.released)
}

// busyKeysLocked is every conversation with anything in flight: a turn, a
// media turn waiting, a batch, a text on its way, a hold; and it notes the
// memories whose holds were released as used then (noteReleasesLocked). The
// caller holds chatMemoriesMu; it takes turnsMu, then intakeBuffersMu, then
// holdsMu, each released by defer.
func (b *Bot) busyKeysLocked() map[convKey]bool {
	busy := make(map[convKey]bool)
	func() {
		b.turnsMu.Lock()
		defer b.turnsMu.Unlock()
		for k := range b.turns {
			busy[k] = true
		}
		for k := range b.mediaWaiters {
			busy[k] = true
		}
		b.intakeBuffersMu.Lock()
		defer b.intakeBuffersMu.Unlock()
		for k := range b.intakeBuffers {
			busy[k] = true
		}
		for k := range b.textsOnWay {
			busy[k] = true
		}
	}()
	b.holdsMu.Lock()
	defer b.holdsMu.Unlock()
	for k := range b.holds {
		busy[k] = true
	}
	b.noteReleasesLocked()
	return busy
}

// memoryLimits is the bot's idle time and cap (fields so tests can shrink
// them), or the production values.
func (b *Bot) memoryLimits() (idle time.Duration, capacity, lowWater int) {
	idle, capacity, lowWater = b.memoryIdle, b.memoryCap, b.memoryLowWater
	if idle <= 0 {
		idle = memoryIdle
	}
	if capacity <= 0 {
		capacity, lowWater = memoryCap, memoryLowWater
	}
	if lowWater <= 0 || lowWater > capacity {
		lowWater = capacity
	}
	return idle, capacity, lowWater
}

// evictableLocked reports whether mem, conversation k's, not in flight, may
// be unloaded: not one whose clear's delete failed (clearFailed), nor one
// that owes a write that keeps it loaded (its debt, M2: any but a delete
// for good alone, owesLocked). The caller holds chatMemoriesMu.
func (b *Bot) evictableLocked(k convKey, mem *ChatMemory) bool {
	return !mem.clearFailed && !b.owesLocked(k)
}

// unloadLocked unloads conversation k's memory, keeping its clear state
// apart while it still decides anything (keptClears). The caller holds
// chatMemoriesMu, and checked k is not in flight.
func (b *Bot) unloadLocked(k convKey, mem *ChatMemory, now time.Duration) {
	if clears := clearsOf(mem); clears != nil && (clears.failed || now-clears.at < clearKeep) {
		if b.keptClears == nil {
			b.keptClears = make(map[convKey]*convClears)
		}
		b.keptClears[k] = clears
	}
	delete(b.chatMemories, k)
}

// evictOverCapLocked unloads, once more than the cap of memories are
// loaded, those not in flight, the least recently used first, down to the
// low water mark; never fresh, the memory being loaded. After a pass that
// could not get there (most in flight), the next runs only once
// capRetryMargin more are loaded, or after the tidy tick (M9); a pass logs
// when it unloaded something, or once a minute. The caller holds
// chatMemoriesMu.
func (b *Bot) evictOverCapLocked(fresh convKey) {
	_, capacity, lowWater := b.memoryLimits()
	if n := len(b.chatMemories); n <= capacity || (b.capStuckAt > 0 && n < b.capStuckAt+capRetryMargin) {
		return // under the cap, or still close to where the last pass got stuck (M9)
	}
	busy := b.busyKeysLocked()
	type candidate struct {
		k    convKey
		used int64
	}
	candidates := make([]candidate, 0, len(b.chatMemories))
	for k, mem := range b.chatMemories {
		if k != fresh && !busy[k] && b.evictableLocked(k, mem) {
			candidates = append(candidates, candidate{k, mem.lastUsed.Load()})
		}
	}
	slices.SortFunc(candidates, func(a, c candidate) int { return cmp.Compare(a.used, c.used) })
	now := b.monotonic()
	unloaded := 0
	for _, c := range candidates {
		if len(b.chatMemories) <= lowWater {
			break
		}
		b.unloadLocked(c.k, b.chatMemories[c.k], now)
		unloaded++
	}
	b.capStuckAt = 0
	if len(b.chatMemories) > lowWater {
		b.capStuckAt = len(b.chatMemories)
	}
	if unloaded > 0 || now >= b.capLogDue {
		b.capLogDue = now + time.Minute
		InfoLogger.Printf("[%s] %d conversation memories unloaded, the least recently used: %d are loaded (cap %d)",
			b.config.ID, unloaded, len(b.chatMemories), capacity)
	}
}

// rearmCapPass lets the next load over the cap run the cap pass again,
// however few memories were loaded since one got stuck (M9): the tidy tick.
func (b *Bot) rearmCapPass() {
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	b.capStuckAt = 0
}

// sweepIdleMemories unloads every memory not in flight that went unused
// for the idle time, memorySweepChunk memories a hold of chatMemoriesMu, the
// conversations in flight read again each hold (A1). It returns how many it
// unloaded. Its locks are released by defer: a panic leaves none held
// (blind r4 #7).
func (b *Bot) sweepIdleMemories() int {
	idle, _, _ := b.memoryLimits()
	keys := func() []convKey {
		b.chatMemoriesMu.RLock()
		defer b.chatMemoriesMu.RUnlock()
		keys := make([]convKey, 0, len(b.chatMemories))
		for k := range b.chatMemories {
			keys = append(keys, k)
		}
		b.holdsMu.Lock()
		defer b.holdsMu.Unlock()
		b.noteReleasesLocked() // the release times of every minute go, whatever is loaded
		return keys
	}()
	unloaded := 0
	for chunk := range slices.Chunk(keys, memorySweepChunk) {
		unloaded += b.sweepIdleChunk(chunk, idle)
	}
	if unloaded > 0 {
		InfoLogger.Printf("[%s] %d idle conversation memories unloaded", b.config.ID, unloaded)
	}
	return unloaded
}

// sweepIdleChunk is sweepIdleMemories for the memories of keys, in one hold
// of chatMemoriesMu.
func (b *Bot) sweepIdleChunk(keys []convKey, idle time.Duration) int {
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	busy := b.busyKeysLocked()
	now := b.monotonic()
	unloaded := 0
	for _, k := range keys {
		mem := b.chatMemories[k]
		if mem == nil || busy[k] || !b.evictableLocked(k, mem) || now-time.Duration(mem.lastUsed.Load()) < idle {
			continue
		}
		b.unloadLocked(k, mem, now)
		unloaded++
	}
	return unloaded
}

// convClears is what a memory holds of its clears, apart from it while it
// is unloaded (keptClears): the row cutoffs of the clear that created it and
// of the clears sent in it, the highest of those a /clear_hard set
// (clearedHard), its senders' own clears' cutoffs, and the marks of its
// clears (siblingCleared), an admin's form's too; when the newest of them
// was taken, and whether one's delete failed (but for a form's, which its
// clear held bot-wide keeps: userClearFailed).
type convClears struct {
	clearedThrough    uint
	clearedHard       uint
	sentClear         clearReach
	userCutoffs       map[int64]clearReach
	clearedBefore     clearMarks
	userClearedBefore map[int64]clearMarks
	at                time.Duration
	failed            bool
}

// clearsOf is mem's clear state, nil when it holds none.
func clearsOf(mem *ChatMemory) *convClears {
	if mem.clearedThrough == 0 && mem.sentClear == (clearReach{}) && len(mem.userCutoffs) == 0 &&
		mem.clearedBefore == (clearMarks{}) && len(mem.userClearedBefore) == 0 {
		return nil
	}
	return &convClears{clearedThrough: mem.clearedThrough, clearedHard: mem.clearedHard, sentClear: mem.sentClear, userCutoffs: mem.userCutoffs,
		clearedBefore: mem.clearedBefore, userClearedBefore: mem.userClearedBefore, at: mem.clearedAt, failed: mem.clearFailed}
}

// restore puts c back on mem, a memory being loaded.
func (c *convClears) restore(mem *ChatMemory) {
	mem.clearedThrough, mem.clearedHard, mem.sentClear, mem.userCutoffs = c.clearedThrough, c.clearedHard, c.sentClear, c.userCutoffs
	mem.clearedBefore, mem.userClearedBefore = c.clearedBefore, c.userClearedBefore
	mem.clearedAt, mem.clearFailed = c.at, c.failed
}

// keptClearsLocked is conversation k's clear state kept while its memory is
// unloaded, if it still decides anything at now; an expired one is dropped.
// The caller holds chatMemoriesMu for writing.
func (b *Bot) keptClearsLocked(k convKey, now time.Duration) *convClears {
	c := b.keptClears[k]
	if c != nil && !c.failed && now-c.at >= clearKeep {
		delete(b.keptClears, k)
		return nil
	}
	return c
}

// heldCutoff is a bot-wide cutoff of an admin's clear of a user's whole
// private chat (chatClears): the clear's cutoff, when it was taken, and
// whether its delete failed (never expired then); hard is the highest
// cutoff among those of its clears that were /clear_hard, 0 for none
// (deletedHard).
type heldCutoff struct {
	cutoff uint
	at     time.Duration
	failed bool
	hard   uint
}

// hardFor is h's hard cutoff once a clear whose cutoff is cutoff, and which
// deletes for good when hard is set, is added to it.
func (h heldCutoff) hardFor(cutoff uint, hard bool) uint {
	if hard {
		return max(h.hard, cutoff)
	}
	return h.hard
}

// maxHeldClears is how many of an admin's clears of one user's messages a
// key of chatCutoffs or allChatsCutoffs holds at most: one more merges two
// of them into one (heldClears.with).
const maxHeldClears = 8

// heldClear is an admin's clear of a user's messages (/clear <user_id>
// [chat_id], beginUserClear) held bot-wide (chatCutoffs, allChatsCutoffs):
// its cutoff; its command (sent: the chat it was sent in and its message
// there, none for one sent in a private chat), in which it never deleted a
// message sent after it (clearSent, HC2-63); whether it deleted for good
// (hard, a /clear_hard); when it was taken (at); and whether its delete
// failed (held for the process's life then). low is the lowest cutoff of
// the clears merged into it (heldClear.merge), its own if none were.
type heldClear struct {
	cutoff, low uint
	sent        clearSent
	hard        bool
	at          time.Duration
	failed      bool
}

// reaches reports whether clear h deleted m: m is at or below its cutoff,
// and not sent after its command in the chat it was sent in; or takes it:
// a message of that chat sent before its command, though stored after the
// cutoff (handled after it: clearSent.before, blind G1 F3).
func (h heldClear) reaches(m Message) bool {
	return m.ID != 0 && (m.ID <= h.cutoff && !h.sent.after(m) || h.sent.before(m))
}

// merge is one clear of h's kind (hard, or not) that reaches everything h
// and o reached by their cutoffs: the higher cutoff, the earlier low, the
// later time, failed if either failed. Sent in one chat, it keeps the later
// command: it then reaches just what they did, as what either took sent
// before its command there the later one's takes too. Sent in two chats (or
// one of them in none), it keeps none and goes by its cutoff alone: it can
// refuse what neither did, a message sent after one of their commands in
// its chat, at or below the higher cutoff; and it no longer takes, at its
// join or load, a message sent before one of their commands but stored
// after the higher cutoff (one of a conversation of that chat in memory
// when the command ran is still taken by its mark there).
func (h heldClear) merge(o heldClear) heldClear {
	merged := heldClear{cutoff: max(h.cutoff, o.cutoff), low: min(h.low, o.low), hard: h.hard, at: max(h.at, o.at), failed: h.failed || o.failed}
	if h.sent.chat == o.sent.chat {
		merged.sent = h.sent
		if o.sent.msgID > h.sent.msgID {
			merged.sent = o.sent
		}
	}
	return merged
}

// heldClears are an admin's clears of one user's messages held bot-wide for
// one chat ID, or for every chat, oldest first: each by its own cutoff and
// command, as clears handled in any order (T1) each deleted what it deleted.
type heldClears []heldClear

// reaches reports whether any clear of hs deleted m.
func (hs heldClears) reaches(m Message) bool {
	return slices.ContainsFunc(hs, func(h heldClear) bool { return h.reaches(m) })
}

// reachesHard reports whether any /clear_hard of hs deleted m.
func (hs heldClears) reachesHard(m Message) bool {
	return slices.ContainsFunc(hs, func(h heldClear) bool { return h.hard && h.reaches(m) })
}

// live is hs without the clears that decide nothing at now any more: taken
// clearKeep ago or more, their deletes done.
func (hs heldClears) live(now time.Duration) heldClears {
	return slices.DeleteFunc(hs, func(h heldClear) bool { return !h.failed && now-h.at >= clearKeep })
}

// with is hs once clear h, taken at now, is added: live, then h last. One
// past maxHeldClears, two of the same kind are merged (heldClear.merge): the
// oldest two sent in one chat, or in none, which the merged clear reaches
// just as they did; else the oldest two, whose commands it then drops. It
// reports whether it merged.
func (hs heldClears) with(h heldClear, now time.Duration) (heldClears, bool) {
	hs = append(hs.live(now), h)
	if len(hs) <= maxHeldClears {
		return hs, false
	}
	i, j := hs.mergeable(func(a, b heldClear) bool { return a.sent.chat == b.sent.chat })
	if j < 0 {
		i, j = hs.mergeable(func(heldClear, heldClear) bool { return true })
	}
	hs[i] = hs[i].merge(hs[j])
	return slices.Delete(hs, j, j+1), true
}

// mergeable is the oldest pair of clears of hs of the same kind (hard, or
// not) that also match: j -1 for none. Of more than two kinds' worth of
// clears, two are of one kind.
func (hs heldClears) mergeable(match func(a, b heldClear) bool) (i, j int) {
	for j := 1; j < len(hs); j++ {
		for i := 0; i < j; i++ {
			if hs[i].hard == hs[j].hard && match(hs[i], hs[j]) {
				return i, j
			}
		}
	}
	return 0, -1
}

// fail marks failed the clear of hs whose cutoff is cutoff and whose kind is
// hard's, or the merged one holding it (from its low to its cutoff): it is
// held for the process's life (sweepClears).
func (hs heldClears) fail(cutoff uint, hard bool) {
	for i, h := range hs {
		if h.hard == hard && h.low <= cutoff && cutoff <= h.cutoff {
			hs[i].failed = true
		}
	}
}

// sweepHeld drops from held, at now, the clears that decide nothing any
// more (heldClears.live), and the keys left with none.
func sweepHeld[K comparable](held map[K]heldClears, now time.Duration) {
	for k, hs := range held {
		if hs = hs.live(now); len(hs) == 0 {
			delete(held, k)
		} else {
			held[k] = hs
		}
	}
}

// sweepClears drops the clear state kept apart for unloaded memories, and
// the bot-wide cutoffs and held clears, that decide nothing any more: older
// than clearKeep, their deletes done.
func (b *Bot) sweepClears() {
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	now := b.monotonic()
	for k := range b.keptClears {
		b.keptClearsLocked(k, now)
	}
	sweepHeld(b.allChatsCutoffs, now)
	sweepHeld(b.chatCutoffs, now)
	for whole, c := range b.chatClears {
		if !c.failed && now-c.at >= clearKeep {
			delete(b.chatClears, whole)
		}
	}
}
