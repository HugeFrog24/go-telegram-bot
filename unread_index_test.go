package main

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// HC2-50 with HC2-34: the unread deletions owed are kept indexed per
// conversation (unreadIndex) as they are owed and paid, and a view of the
// debt (owedViewer) reads the index, gathering nothing.

// baseOwedViewer is owedViewer as the base built it (51d5a5e), kept as the
// reference the index is checked against: every unread record's gone set
// copied into one map, and every record with a maybeBefore checked for
// every row. The caller holds chatMemoriesMu.
func baseOwedViewer(b *Bot, k convKey) func(Message) (Message, bool) {
	debt := b.owed[k]
	if len(debt) == 0 {
		return func(message Message) (Message, bool) { return message, true }
	}
	var unread map[int]bool
	var maybe []*owedWrite
	for key, w := range debt {
		if key.op != owedUnread {
			continue
		}
		if unread == nil {
			unread = make(map[int]bool)
		}
		maps.Copy(unread, w.gone)
		if w.maybeBefore > 0 {
			maybe = append(maybe, w)
		}
	}
	return func(message Message) (Message, bool) {
		if debt[owedKey{id: message.ID, op: owedDelete}] != nil || debt[owedKey{id: message.ID, op: owedPurge}] != nil {
			return Message{}, false
		}
		if w := debt[owedKey{id: message.ID, op: owedTrim}]; w != nil {
			cut, _, all := cutRow(message, w.gone)
			if all {
				return Message{}, false
			}
			message = cut
		}
		if slices.ContainsFunc(maybe, func(w *owedWrite) bool { return possiblyReplying(message, w.maybeBefore, w.filedBefore) }) {
			return Message{}, false
		}
		if standsFor(message, unread) {
			cut, _, all := cutRow(message, unread)
			if all {
				return Message{}, false
			}
			message = cut
		}
		return message, true
	}
}

// indexFromRecords is the unread index conversation k's records make, as
// indexLocked would build it from nothing (nil: none), each message's keys
// in order (sortedIndex). The caller holds chatMemoriesMu.
func indexFromRecords(b *Bot, k convKey) *unreadIndex {
	var idx *unreadIndex
	for key, w := range b.owed[k] {
		if key.op != owedUnread {
			continue
		}
		if idx == nil {
			idx = &unreadIndex{names: map[int][]uint{}, gone: map[int]bool{}, hides: map[owedKey]unreadHide{}}
		}
		for id := range w.gone {
			idx.names[id] = append(idx.names[id], key.id)
			idx.gone[id] = true
		}
		if w.maybeBefore > 0 {
			idx.hides[key] = unreadHide{maybeBefore: w.maybeBefore, filedBefore: w.filedBefore}
		}
	}
	if idx != nil && len(idx.names) == 0 && len(idx.hides) == 0 {
		return nil
	}
	return sortedIndex(idx)
}

// sortedIndex is idx with each message's keys (names) in order, a copy:
// the records that name a message, whatever the order they were filed and
// taken off in (R2-1). nil for nil.
func sortedIndex(idx *unreadIndex) *unreadIndex {
	if idx == nil {
		return nil
	}
	sorted := &unreadIndex{names: make(map[int][]uint, len(idx.names)), gone: idx.gone, hides: idx.hides}
	for id, keys := range idx.names {
		sorted.names[id] = slices.Sorted(slices.Values(keys))
	}
	return sorted
}

// placedWith is the unread records of conversation k that hold item
// placed already, by their pointers. The caller holds chatMemoriesMu.
func placedWith(b *Bot, k convKey, item int) map[*owedWrite]bool {
	placed := map[*owedWrite]bool{}
	for key, w := range b.owed[k] {
		if key.op == owedUnread && w.placed[item] {
			placed[w] = true
		}
	}
	return placed
}

// checkPlaced asserts that placeOwed(k, item) placed item in every unread
// record of k that names it, and in no other (what it held before, before
// kept), as the base's walk of every record did (R2-1).
func checkPlaced(t *testing.T, b *Bot, k convKey, item int, before map[*owedWrite]bool, step int) bool {
	t.Helper()
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	for key, w := range b.owed[k] {
		if key.op != owedUnread {
			continue
		}
		if !assert.Equal(t, before[w] || w.gone[item], w.placed[item], "step %d (place), %v: record %d's placed %d", step, k, key.id, item) {
			return false
		}
	}
	return true
}

// indexProbes is rows of every shape a view meets, of row ids 1 to 20 and
// Telegram messages 1 to 12: a user's message, an album recorded and one
// still arriving (its items alone), a reply, one of the bot's sent as
// several messages, an album of the business owner's, and a possibly
// delivered reply answering a message or none, alone or carrying the
// messages it went out as (R2-4).
func indexProbes(rng *rand.Rand) []Message {
	var probes []Message
	tg := func() int { return 1 + rng.IntN(12) }
	for id := uint(1); id <= 20; id++ {
		probes = append(probes,
			Message{ID: id, IsUser: true, Text: "TEXT", TelegramMessageID: tg()},
			Message{ID: id, IsUser: false, Text: "REPLY", TelegramMessageID: tg(), AnswersTelegramID: tg()},
			Message{ID: id, IsUser: false, Text: "MAYBE", PossiblyDelivered: true, AnswersTelegramID: rng.IntN(14)})
		items := []int{tg(), tg(), tg()}
		slices.Sort(items)
		items = slices.Compact(items)
		files := make([]string, len(items))
		for i := range items {
			files[i] = fmt.Sprintf("f%d-%d", id, items[i])
		}
		probes = append(probes,
			Message{ID: id, IsUser: true, Text: "ALBUM", TelegramMessageID: items[0], TelegramMessageIDs: items, ImageFileIDs: files},
			Message{ID: id, IsUser: true, Text: "ARRIVING", TelegramMessageID: items[0], TelegramMessageIDs: items},
			Message{ID: id, IsUser: false, Text: "REPLY IN PARTS", TelegramMessageID: items[0], TelegramMessageIDs: items, AnswersTelegramID: tg()},
			Message{ID: id, IsUser: false, UserRole: roleBusinessOwner, Text: "OWNER ALBUM", TelegramMessageID: items[0], TelegramMessageIDs: items, ImageFileIDs: files},
			Message{ID: id, IsUser: false, Text: "MAYBE IN PARTS", PossiblyDelivered: true, TelegramMessageID: items[0], TelegramMessageIDs: items, AnswersTelegramID: rng.IntN(14)})
	}
	return probes
}

// randomGone is up to n Telegram messages of 1 to 12.
func randomGone(rng *rand.Rand, n int) map[int]bool {
	gone := map[int]bool{}
	for range rng.IntN(n + 1) {
		gone[1+rng.IntN(12)] = true
	}
	return gone
}

// checkIndex asserts that each of convs' unread index is what its records
// make, and that its view of every probe is the base's.
func checkIndex(t *testing.T, b *Bot, convs []convKey, probes []Message, step int, what string) bool {
	t.Helper()
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	for _, k := range convs {
		if !assert.Equal(t, indexFromRecords(b, k), sortedIndex(b.unread[k]), "step %d (%s), %v: the index as its records make it", step, what, k) {
			return false
		}
		view, want := b.owedViewer(k), baseOwedViewer(b, k)
		for _, probe := range probes {
			got, gotOK := view(probe)
			wantRow, wantOK := want(probe)
			if !assert.Equal(t, wantOK, gotOK, "step %d (%s), %v: kept, %+v", step, what, k, probe) ||
				!assert.Equal(t, wantRow, got, "step %d (%s), %v: as viewed, %+v", step, what, k, probe) {
				return false
			}
		}
	}
	for k := range b.unread {
		if !assert.Contains(t, convs, k, "step %d (%s): an index of a conversation with no debt", step, what) {
			return false
		}
	}
	return true
}

// The correctness pin: a random sequence of owes (unread records, trims,
// deletes and purges, over three conversations, the same messages named by
// several), settles (of a record owed, or of one replaced or paid since),
// payments and placings: after each step, each conversation's index is
// what its records make (each message's keys too: R2-1), and its view of
// every row is the base's; after a placing, every record that names the
// message holds it placed, and no other gained it. The sequence runs from
// the clock's seed, logged, and from each seed of unreadIndexSeeds (I-11),
// a subtest named by its seed, so a run whose clock seed lets a fault
// through still meets the fixed ones.
func TestDebt_TheUnreadIndexViewsAsTheRecordsDo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	unreadIndexSequence(t, seed)
	for _, seed := range unreadIndexSeeds {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) { unreadIndexSequence(t, seed) })
	}
}

// unreadIndexSeeds are TestDebt_TheUnreadIndexViewsAsTheRecordsDo's fixed
// seeds (I-11): the first 16 of seeds 1 to 400 whose sequence catches a
// message's entry taken out of the index while one record's key is left in
// it, not none (367 of the 400 do; seed 11 does not). The six other faults
// measured with it (a settled record left in the index, a hide never taken
// out, an emptied index kept, in two forms, a record taken off whose key
// stays in its messages' names, possiblyReplying without its
// PossiblyDelivered) are caught by every seed of the 400, these 16 among
// them.
var unreadIndexSeeds = []uint64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 12, 13, 14, 15, 16, 17}

// unreadIndexSequence is TestDebt_TheUnreadIndexViewsAsTheRecordsDo's
// sequence of 300 steps from seed, on a bot of its own.
func unreadIndexSequence(t *testing.T, seed uint64) {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, 0x48c2)) //nolint:gosec // G404: a test's sequence, not a secret
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	convs := []convKey{chatKey(70001), chatKey(70002), {businessConnectionID: "bc1", chatID: 70003}}
	probes := indexProbes(rng)
	for step := range 300 {
		k := convs[rng.IntN(len(convs))]
		row := uint(1 + rng.IntN(20))
		var what string
		switch r := rng.IntN(20); {
		case r < 7:
			what = "unread"
			w := owedWrite{gone: randomGone(rng, 4)}
			if rng.IntN(2) == 0 || len(w.gone) == 0 {
				w.maybeBefore, w.filedBefore = 1+rng.IntN(14), uint(rng.IntN(3)*(1+rng.IntN(20)))
			}
			b.owe(k, owedUnread, []uint{0}, w)
		case r < 10:
			what = "trim"
			b.owe(k, owedTrim, []uint{row}, owedWrite{gone: randomGone(rng, 3)})
		case r < 12:
			what = "delete"
			b.owe(k, owedDelete, []uint{row}, owedWrite{hard: rng.IntN(2) == 0})
		case r < 13:
			what = "purge"
			b.owe(k, owedPurge, []uint{row}, owedWrite{})
		case r < 17:
			what = "settle"
			b.chatMemoriesMu.Lock()
			keys := slices.SortedFunc(maps.Keys(b.owed[k]), func(a, c owedKey) int {
				return int(a.op)*1_000_000 + int(a.id) - int(c.op)*1_000_000 - int(c.id)
			})
			if len(keys) > 0 {
				key := keys[rng.IntN(len(keys))]
				w := b.owed[k][key]
				if rng.IntN(4) == 0 {
					w = &owedWrite{gone: w.gone} // replaced since: no settle
				}
				b.settleLocked(k, key, w)
			}
			b.chatMemoriesMu.Unlock()
		case r < 18:
			what = "place"
			item := 1 + rng.IntN(12)
			b.chatMemoriesMu.RLock()
			before := placedWith(b, k, item)
			b.chatMemoriesMu.RUnlock()
			b.placeOwed(k, item)
			if !checkPlaced(t, b, k, item, before, step) {
				return
			}
		default:
			what = "pay"
			b.payDebts()
		}
		if !checkIndex(t, b, convs, probes, step, what) {
			return
		}
	}
}
