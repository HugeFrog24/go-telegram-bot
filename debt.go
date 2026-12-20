package main

import (
	"cmp"
	"context"
	"maps"
	"slices"

	"gorm.io/gorm"
)

// M2 (H-B2 r2, blind #1): a conversation's debt is the database writes it
// still owes, those of a Business deletion (or a reply's fix-up, M3) that
// failed: a row to delete (soft: it leaves the history), to delete for good
// (its content), an album row to trim. Memory had it out at once; the debt
// keeps it out of every load of the conversation (owedView), keeps its
// memory from being unloaded (evictableLocked), but for a debt made only of
// deletes for good, of rows soft-deleted or aside, which no load reads
// (owesLocked), and is written again each tidy tick (payDebts) until the
// write goes through. It is kept in memory only: a database failure
// followed by a restart leaves the row as it was, as before eviction; and
// so do the narrow windows where a write goes through just as a deletion of
// its row is owed (P7): a settle's retry writing a reply live (written
// aside again by the same tick, P2, or first by the next when the cap falls
// between), a join's second step making a row live (put back aside at once,
// unless that write fails too, P4), a reply's first settle writing it live
// after its decision (settleNow) as its deletion is owed: nothing puts that
// row back aside; the deletion's payment removes it. A restart within one
// of them, before the debt is paid, loads the row.

// owedOp is a write a conversation owes onto one of its rows.
type owedOp int

const (
	// owedDelete: the row of a deleted message leaves the history (a soft
	// delete), and goes for good with its uploads too when hard (a
	// /clear_hard's sibling, N5, or a join it refused, deleteCleared,
	// HC2-59; a row kept for uploads whose cleanup records were lost,
	// HC2-55).
	owedDelete owedOp = iota + 1
	// owedPurge: a row deleted, its uploads gone, goes for good.
	owedPurge
	// owedTrim: an album row loses the deleted messages gone (trimAlbumRow).
	owedTrim
	// owedSettle: a reply's row, stored aside, is settled as its filing's
	// second step found it (settleRow, M3).
	owedSettle
	// owedUnread: a Business deletion whose rows could not be read (P1),
	// by the Telegram messages it named (gone, up to deletionChunk a
	// record), and the replies that may have gone out as one of them
	// (maybeBefore: possibly delivered replies answering a message before
	// it, their rows below filedBefore; a record of its own, naming no
	// message, when the rows were read but those replies could not be):
	// the tick reads the rows again and applies the deletion as its
	// handler would have (payUnread). Each record is filed under a key of
	// its own, the bot's next unreadSeq, not a row's id nor a message's
	// (owe): its key's id is its place in the order the debt is paid in
	// (debtPos), no more.
	owedUnread
)

// owedKey is one owed write: its row and what it owes.
type owedKey struct {
	id uint
	op owedOp
}

// owedWrite is what an owed write needs: whether a delete is for good too
// (hard); an album's deleted messages (gone); an unread deletion's
// (gone, own, maybeBefore, filedBefore, placed); a reply's settling (fix: whether its row is aside, and what it
// answers; marks: the user messages it answered; reply: the reply as it was
// filed, which a clear since may hide, settleNow).
//
// An unread deletion's own is the messages of gone that were the bot's own,
// or that it had refused, as the deletion was owed: those its caller's
// notOwn left out then (oweUnread), nil for none, as in the usual record.
// Its payment leaves them out of its bound as the handler did (unplacedOf),
// whatever notOwn says by then: a refusal past tombstoneTTL, or an own
// message pushed off ownMessagesPerChat, counts as the bot's still. Gone
// less own is that notOwn, kept as its complement so that the usual record
// holds nothing more.
//
// An unread deletion's placed is the messages of gone that a row stood for
// when a write took them off it, or took the row away, after the deletion
// was owed (placeOwed), and, for a buried deletion's record (oweBuried),
// every message of gone as it is filed: a row stood for each as its
// deletion was owed, the row as read or stored whose read again failed.
// Its payment counts them as placed though no row stands for them by then
// (payUnread). They count as placed before the write, whether or not it
// goes through: that is safe, as a row stood for them after the deletion
// was owed either way. A write that fails leaves the row standing for them
// in the database; a deletion's that fails is owed in its turn (M2), and
// its row stands until that is paid. It is the one field written after the
// record is filed, under chatMemoriesMu for writing, and read under it
// (unplacedOf); the others stay as filed.
type owedWrite struct {
	hard        bool
	gone        map[int]bool
	maybeBefore int
	filedBefore uint
	own         map[int]bool
	placed      map[int]bool
	fix         bool
	aside       bool
	answers     int
	marks       []uint
	reply       Message
}

// owe records that conversation k owes op onto the rows ids. A trim owed
// again takes in the messages owed before, and a delete owed for good
// stays so. An unread deletion (owedUnread) names no row: it is filed once
// for each of ids, whatever their values, each under a key of its own, the
// bot's next unreadSeq (HC2-49). So it is never merged with one owed
// before, of the same first message or not: each keeps its own messages
// (gone) and its own bounds (maybeBefore, filedBefore), which a merge would
// widen, taking at its payment a possibly delivered reply that neither
// deletion could be (one filed between them). Within a conversation, unread
// deletions are then paid in the order they were owed, except that a
// payment that fails ends the tick and the next resumes after it
// (debtResume): those owed after it are then paid first, and it again once
// the ticks come round to it. k's unread index
// (unreadIndex) changes with it: a record replaced goes out of it before
// its successor goes in.
func (b *Bot) owe(k convKey, op owedOp, ids []uint, w owedWrite) {
	if len(ids) == 0 {
		return
	}
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	if b.owed == nil {
		b.owed = make(map[convKey]map[owedKey]*owedWrite)
	}
	debt := b.owed[k]
	if debt == nil {
		debt = make(map[owedKey]*owedWrite)
		b.owed[k] = debt
	}
	for _, id := range ids {
		key := owedKey{id: id, op: op}
		if op == owedUnread {
			b.unreadSeq++
			key.id = b.unreadSeq // a key of its own: never merged (HC2-49)
		}
		next := w // a record of its own for each row
		next.gone = maps.Clone(w.gone)
		if old := debt[key]; old != nil {
			b.unindexLocked(k, key, old) // the record it replaces goes out first
		}
		if old := debt[key]; old != nil && op == owedTrim {
			if next.gone == nil {
				next.gone = make(map[int]bool, len(old.gone))
			}
			maps.Copy(next.gone, old.gone)
		}
		if old := debt[key]; old != nil && op == owedDelete {
			next.hard = next.hard || old.hard // a delete owed for good stays so
		}
		debt[key] = &next
		b.indexLocked(k, key, &next)
		if op == owedDelete || op == owedPurge {
			// A settle of the row owed meanwhile, its retry perhaps writing it
			// live now, is owed aside instead, a record of its own: that
			// retry cannot take it off (settleLocked), and the same tick
			// writes it aside (resettled, P2), or the next when the tick's
			// cap leaves no room.
			if settle := debt[owedKey{id: id, op: owedSettle}]; settle != nil && !settle.aside {
				debt[owedKey{id: id, op: owedSettle}] = asideOf(settle)
			}
		}
	}
}

// asideOf is a copy of the settle owed, settle, written aside.
func asideOf(settle *owedWrite) *owedWrite {
	aside := *settle
	aside.aside, aside.fix = true, true
	return &aside
}

// asideCoveredSettles puts each settle conversation k owes live, of a reply
// its debt now hides (an unread deletion's, owedViewer), aside, as owe does
// for a delete: a record of its own, which a retry writing it live
// meanwhile cannot take off (settleLocked), and the same tick writes aside
// (resettled, P2), or the next when the tick's cap leaves no room.
func (b *Bot) asideCoveredSettles(k convKey) {
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	debt := b.owed[k]
	view := b.owedViewer(k)
	for key, settle := range debt {
		if key.op != owedSettle || settle.aside {
			continue
		}
		reply := settle.reply
		reply.ID = key.id
		if _, ok := view(reply); !ok {
			debt[key] = asideOf(settle)
		}
	}
}

// paidTrim takes the trim owed onto album row id off conversation k's
// debt, once a trim of every message it owed (gone) went through.
func (b *Bot) paidTrim(k convKey, id uint, gone map[int]bool) {
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	key := owedKey{id: id, op: owedTrim}
	if w := b.owed[k][key]; w != nil && containsAll(gone, w.gone) {
		b.settleLocked(k, key, w)
	}
}

// containsAll reports whether every key of sub is in set.
func containsAll(set, sub map[int]bool) bool {
	for id := range sub {
		if !set[id] {
			return false
		}
	}
	return true
}

// settleLocked takes write w, owed onto its row, off conversation k's debt,
// and an unread deletion's out of k's unread index (unreadIndex), unless
// it was owed again since, and reports whether it did. The caller holds
// chatMemoriesMu for writing.
func (b *Bot) settleLocked(k convKey, key owedKey, w *owedWrite) bool {
	debt := b.owed[k]
	if debt[key] != w {
		return false
	}
	delete(debt, key)
	b.unindexLocked(k, key, w)
	if len(debt) == 0 {
		delete(b.owed, k)
	}
	return true
}

// unreadIndex is what conversation k's unread deletions owed (owedUnread)
// hide, kept as they are owed and paid, so that a view of its debt
// (owedViewer) gathers nothing and a placement (placeOwed) touches only
// the records that name what it places: each Telegram message the records
// name (their gone sets), with the keys of the records that name it
// (names: each one's unreadSeq, the id of its key) and as a set (gone,
// what standsFor and cutRow read), an entry going once no record names it;
// and each record's hide (hides: its maybeBefore, when it has one, and its
// filedBefore), by its key. It changes only as a record is filed or
// replaced (owe) and as one is taken off (settleLocked), under
// chatMemoriesMu for writing: a record replaced goes out before its
// successor goes in. Every reader holds chatMemoriesMu, for reading at
// least. Filing a record costs its own messages, once; taking it off, for
// each of them, a look through the keys of the records that name it (one,
// unless that message's deletion was owed again).
//
// It has no cap, as the debt has none: the owner ruled "no cap on pinned
// memories for now" (L350), and a cap on unread records is that kind of
// cap. One that dropped records would break P1 (an unread deletion is
// never dropped) and D4 (a deleted message goes for good); one that merged
// them would widen their bounds (HC2-49). Its memory grows with the
// messages the records name and with their hides: 136 bytes for a record of
// one message with a hide, 84 for one without (the index alone, beside some
// 800 bytes of the record itself; measured at c9ac09e on 2026-12-12 over
// 100,000 such records). What a row's view costs does not grow with the
// messages the records name; a possibly delivered reply's view looks at
// every hide (hidesReply), so it grows with the records that have one.
type unreadIndex struct {
	names map[int][]uint
	gone  map[int]bool
	hides map[owedKey]unreadHide
}

// unreadHide is an unread deletion's hide (owedWrite.maybeBefore,
// owedWrite.filedBefore): the possibly delivered replies it may be.
type unreadHide struct {
	maybeBefore int
	filedBefore uint
}

// indexLocked puts record w, owed under key onto conversation k, in k's
// unread index, if it is an unread deletion's that hides anything. The
// caller holds chatMemoriesMu for writing.
func (b *Bot) indexLocked(k convKey, key owedKey, w *owedWrite) {
	if key.op != owedUnread || (len(w.gone) == 0 && w.maybeBefore <= 0) {
		return
	}
	if b.unread == nil {
		b.unread = make(map[convKey]*unreadIndex)
	}
	idx := b.unread[k]
	if idx == nil {
		idx = &unreadIndex{names: make(map[int][]uint), gone: make(map[int]bool), hides: make(map[owedKey]unreadHide)}
		b.unread[k] = idx
	}
	for id := range w.gone {
		idx.names[id] = append(idx.names[id], key.id)
		idx.gone[id] = true
	}
	if w.maybeBefore > 0 {
		idx.hides[key] = unreadHide{maybeBefore: w.maybeBefore, filedBefore: w.filedBefore}
	}
}

// unindexLocked takes record w, owed under key onto conversation k, out of
// k's unread index, if it is an unread deletion's; an index left empty
// goes. The caller holds chatMemoriesMu for writing.
func (b *Bot) unindexLocked(k convKey, key owedKey, w *owedWrite) {
	idx := b.unread[k]
	if key.op != owedUnread || idx == nil {
		return
	}
	for id := range w.gone {
		keys := slices.DeleteFunc(idx.names[id], func(seq uint) bool { return seq == key.id })
		if len(keys) == 0 {
			delete(idx.names, id)
			delete(idx.gone, id)
			continue
		}
		idx.names[id] = keys
	}
	delete(idx.hides, key)
	if len(idx.names) == 0 && len(idx.hides) == 0 {
		delete(b.unread, k)
	}
}

// hidesReply reports whether one of the hides of idx takes message, a
// possibly delivered reply (possiblyReplying).
func (idx *unreadIndex) hidesReply(message Message) bool {
	for _, h := range idx.hides {
		if possiblyReplying(message, h.maybeBefore, h.filedBefore) {
			return true
		}
	}
	return false
}

// owedView is message, a row being loaded into conversation k's memory, as
// its debt leaves it: none (false) for a row owed a delete, an album owed a
// trim without the messages it loses, and as a deletion whose rows could
// not be read leaves it (owedUnread). The caller holds chatMemoriesMu. It
// costs what one row's view costs (owedViewer).
func (b *Bot) owedView(k convKey, message Message) (Message, bool) {
	return b.owedViewer(k)(message)
}

// owedViewer is owedView for conversation k's messages (for a load's many
// rows). It gathers nothing: the view reads k's debt and its unread index
// (unreadIndex) as they stand while the caller holds chatMemoriesMu, as it
// must for as long as it uses the view. A row's view costs a map lookup
// for each owed op that names a row (a delete, a purge, a trim), one for
// the index, one for each Telegram message the row stands for (the unread
// deletions' messages), and, for a possibly delivered reply alone
// (PossiblyDelivered, not the user's), a look at each unread deletion's
// hide: whatever the number of messages the unread deletions name.
func (b *Bot) owedViewer(k convKey) func(Message) (Message, bool) {
	debt := b.owed[k]
	if len(debt) == 0 {
		return func(message Message) (Message, bool) { return message, true }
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
		idx := b.unread[k]
		if idx == nil {
			return message, true
		}
		if message.PossiblyDelivered && !message.IsUser && idx.hidesReply(message) {
			return Message{}, false
		}
		if standsFor(message, idx.gone) {
			cut, _, all := cutRow(message, idx.gone)
			if all {
				return Message{}, false
			}
			message = cut
		}
		return message, true
	}
}

// standsFor reports whether message stands for any of the Telegram
// messages gone: its own or one of its items'.
func standsFor(message Message, gone map[int]bool) bool {
	return gone[message.TelegramMessageID] || slices.ContainsFunc(message.TelegramMessageIDs, func(id int) bool { return gone[id] })
}

// possiblyReplying reports whether message is a reply of the bot's that may
// have gone out as a deleted message no row stands for, newer than what it
// answers, its row below row id filedBefore unless that is 0
// (possiblyDeliveredRows, by its row).
func possiblyReplying(message Message, newest int, filedBefore uint) bool {
	return message.PossiblyDelivered && !message.IsUser && message.AnswersTelegramID < newest &&
		(filedBefore == 0 || message.ID < filedBefore)
}

// placeOwed counts items, Telegram messages of conversation k that a row
// stands for and that a write is about to take off it, as placed in every
// unread deletion of k owed that names one (owedWrite.placed): a message a
// row stood for is no reply the bot is unsure it sent, so that deletion's
// payment takes no possibly delivered reply for it, though no row stands
// for it by then (HC2-48). Those writes are a media message's record write
// leaving an item off its row (writeRecord: an item refused, by
// mediaItemLive or by its video's save, or one an album does not keep), a
// deletion's application (applyDeletionOnce: its handler's, a payment's,
// and those by tombstones, discardIfDeleted; every message of a row it
// takes whole, placedBy), and the blanking of an album's first item
// (blankDeletedArrival). Of the writes that take a message off a row, or a
// row away, only these place; the others do not: retention's sweep
// (sweepRows), the blanking of a row kept for its uploads' cleanup
// (keepForFileCleanup, keptRowBlank), a strip of uploads the API no longer
// has (stripRow), a sibling's or a refused join's delete for good
// (deleteSibling, deleteCleared: deleteAsCleared, hard), /clear_hard's
// delete for good (hardDeleteScope), the purges (an owed
// purge's payment, deleteForGood), and the drop of a reply's row as it is
// filed (settleFiledRow: its filing found stale, or wanted nowhere by a
// clear that landed as it was filed). A trim that loses its
// compare-and-set places less than it takes off: it reads the row again
// and takes off what of gone the row stands for then (trimAlbumRowAsRead),
// having placed what the rows showed as first read (placedBy), so a
// message of gone recorded onto the row between the two reads goes
// unplaced. A message one of them takes off between
// a deletion's owe and its payment reads as no row's then: the payment may
// take a possibly delivered reply for it that its handler, reading the rows
// as the deletion came, would have kept; never more than a payment took
// before F1a (51d5a5e), whose bound was every message the deletion named
// that was not the bot's own, bar a message noted the bot's own or refused
// only after its deletion was owed (owedWrite.own). /clear_hard is moot
// here when it clears a Business chat whole (clearWholeChat): its reach
// takes the possibly delivered replies too, every one the payment could
// take, filed before the deletion was owed and so before the clear. It is
// not when a customer clears only their own messages (clearOwnMessages):
// the bot's replies stay, and the payment may take one (the blind review's
// P10). Under the default roles that is the only /clear_hard a Business
// chat sees: every sender there has the user role's scopes (hasScopeIn),
// which hold history:clear_hard:own and not :any (createDefaultScopes), so
// the whole-chat case needs that role given more. Each counts them before
// it writes: a payment that then reads no row
// for one reads placed after the rows (payUnread), and finds it there. It
// takes chatMemoriesMu for writing, and under it returns at once unless k's
// unread index names one of items (unreadIndex); otherwise it counts each
// in the records that name it (unreadIndex.names) and touches no other:
// what it costs grows with items and the records that name them, not with
// k's debt.
func (b *Bot) placeOwed(k convKey, items ...int) {
	if len(items) == 0 {
		return
	}
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	idx := b.unread[k]
	if idx == nil || !slices.ContainsFunc(items, func(id int) bool { return idx.gone[id] }) {
		return // no unread deletion of k names any of them
	}
	debt := b.owed[k]
	for _, id := range items {
		for _, seq := range idx.names[id] {
			w := debt[owedKey{id: seq, op: owedUnread}]
			if w.placed == nil {
				w.placed = make(map[int]bool)
			}
			w.placed[id] = true
		}
	}
}

// unplacedOf is ids, messages of the unread deletion w, without those
// placed since it was owed (owedWrite.placed) and those that were the
// bot's own when it was owed (owedWrite.own). It takes chatMemoriesMu for
// reading.
func (b *Bot) unplacedOf(w *owedWrite, ids []int) []int {
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	return slices.DeleteFunc(slices.Clone(ids), func(id int) bool { return w.placed[id] || w.own[id] })
}

// leftOff is the Telegram messages row stood for (its own and its items')
// that written, what a write makes of it, no longer stands for.
func leftOff(row, written Message) []int {
	var left []int
	for _, id := range append([]int{row.TelegramMessageID}, row.TelegramMessageIDs...) {
		if id != 0 && id != written.TelegramMessageID && !slices.Contains(written.TelegramMessageIDs, id) && !slices.Contains(left, id) {
			left = append(left, id)
		}
	}
	return left
}

// placedBy is the messages the deletion of gone takes off rows (each one's
// own and its items'), in order: every message of a row it takes whole
// (cutRow), and those of gone on a row it trims, which still stands for
// the rest.
func placedBy(rows []Message, gone map[int]bool) []int {
	placed := make(map[int]bool)
	for _, row := range rows {
		_, _, whole := cutRow(row, gone)
		for _, id := range append([]int{row.TelegramMessageID}, row.TelegramMessageIDs...) {
			if id != 0 && (whole || gone[id]) {
				placed[id] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(placed))
}

// standingIn is the messages of gone that one of rows stands for (its own
// or an item), in order.
func standingIn(rows []Message, gone map[int]bool) []int {
	var ids []int
	for _, row := range rows {
		for _, id := range append([]int{row.TelegramMessageID}, row.TelegramMessageIDs...) {
			if id != 0 && gone[id] && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	slices.Sort(ids)
	return ids
}

// oweUnread owes a Business deletion whose rows could not be read (P1): the
// Telegram messages gone, a record per deletionChunk of them, each keeping
// which of its messages were the bot's own or refused as the deletion is
// owed (owedWrite.own: those of gone that notOwn, its caller's notOwn of
// gone, leaves out), and the replies that may have gone out as one of them
// (maybeBefore), on each, or on a record of their own for none gone, each
// record under a key of its own (owe: never merged with another). Those
// replies are bounded by the
// rows stored so far (filedBefore, the next row id, so no clock: an owe
// made later has the wider bound): one filed later went out later, and
// cannot be a message the deletion named; one in
// flight finds the note its caller left on the running turn first
// (noteUnplacedDeletion). It takes them out of memory now, as the deletion
// would have (deleteFromMemory): a message the deletion leaves nothing of
// goes, an album loses the photos deleted, a reply that may have gone out
// as one goes whole; a turn that read what goes restarts, as there, but for
// such a reply, which the bot only guesses was deleted (HC2-72 F1). A settle owed
// live of a reply it covers is put aside (asideCoveredSettles).
func (b *Bot) oweUnread(k convKey, gone map[int]bool, notOwn []int, maybeBefore int) {
	b.fileUnread(k, gone, notOwn, maybeBefore, false)
}

// fileUnread is oweUnread, each of its records filed with every message of
// its gone placed (owedWrite.placed) when stood is set: a row stood for
// them as the deletion was owed (oweBuried).
func (b *Bot) fileUnread(k convKey, gone map[int]bool, notOwn []int, maybeBefore int, stood bool) {
	filedBefore := uint(b.storedThrough.Load()) + 1
	ids := slices.Sorted(maps.Keys(gone))
	others := make(map[int]bool, len(notOwn))
	for _, id := range notOwn {
		others[id] = true
	}
	for chunk := range slices.Chunk(ids, deletionChunk) {
		set := make(map[int]bool, len(chunk))
		var own map[int]bool
		for _, id := range chunk {
			set[id] = true
			if !others[id] {
				if own == nil {
					own = make(map[int]bool)
				}
				own[id] = true
			}
		}
		w := owedWrite{gone: set, own: own, maybeBefore: maybeBefore, filedBefore: filedBefore}
		if stood {
			w.placed = maps.Clone(set) // a map of its own: placeOwed writes into it under chatMemoriesMu, gone is read without
		}
		b.owe(k, owedUnread, []uint{0}, w) // one record, under a key of its own (owe)
	}
	if maybeBefore > 0 && len(ids) == 0 {
		b.owe(k, owedUnread, []uint{0}, owedWrite{maybeBefore: maybeBefore, filedBefore: filedBefore}) // one record, under a key of its own (owe)
	}
	b.asideCoveredSettles(k)
	var replies []uint
	if maybeBefore > 0 {
		b.chatMemoriesMu.RLock()
		if mem := b.chatMemories[k]; mem != nil {
			for _, m := range mem.Messages {
				if m.ID != 0 && possiblyReplying(m, maybeBefore, filedBefore) {
					replies = append(replies, m.ID)
				}
			}
		}
		b.chatMemoriesMu.RUnlock()
	}
	b.deleteFromMemory(k, gone, replies)
}

// oweBuried owes, as oweUnread does, the deletions of gone, conversation
// k's messages, that were handled by then (their tombstones) and whose
// application to a row a failed read leaves undone: hiding no reply
// (maybeBefore 0: each deletion's handler took its own possibly delivered
// step), the bot's own of them as notOwn finds them now. Each record is
// filed with every message of gone placed (fileUnread, owedWrite.placed):
// the row as read or stored, whose read again failed, stood for each of
// them (buriedOf), so its payment takes no possibly delivered reply, none
// its handler kept and none filed after the deletion (the blind F1a round
// 2 review's N1), and makes no possibly delivered read. It still reads the
// rows of gone, and applies the deletions to those that stand for them.
func (b *Bot) oweBuried(k convKey, gone map[int]bool) {
	b.fileUnread(k, gone, b.notOwn(k, slices.Sorted(maps.Keys(gone))), 0, true)
}

// payUnread reads again the rows of the deletion w owed (owedUnread), and
// applies the deletion to them as its handler would have: with the
// possibly delivered replies a message no row stands for may be
// (newestUnplaced, by the rows it reads now and those a write took off a
// row since it was owed: owedWrite.placed), stored before it was
// (filedBefore); the deletion
// (applyDeletionOnce, its uploads to the cleanup job: queuedFiles); and the
// restoration of what the owner's hand replies among them answered
// (handRepliesDeletedLater), which runs off the tick and never fails the
// payment: its writes back are only logged; its reads of the hand replies
// kept and of what the deleted ones answered, when one fails, keep them for
// the tick to try again (handRepliesDeleted, HC2-57); its connection's
// lookup (servesNow), when it fails, is not tried again: what it restores
// waits, as for a connection not served; and a cover's check that its
// reply is gone (handReplyGone), when it fails, counts the reply as there.
// It reports whether its own reads and the deletion's writes went through.
// A read that fails leaves it owed whole. A write of the deletion that
// fails is owed in its turn, a row holding uploads whose cleanup records
// could not be stored a delete for
// good (payHardPart records them): the deletion itself is then paid (its
// key, as owed), and the payment fails, which ends the tick
// (debtTickFailures).
//
// Its maybeBefore, the newest message the deletion named that was not the
// bot's own, placed or not, hides the replies until the payment, as its
// handler could not tell which messages had rows (HC2-48); the payment
// goes by the rows it reads, as the handler does when it reads them
// (README: a deletion takes a possibly delivered reply only for a message
// no row stands for), and keeps every other reply in the database. A reply
// the hide took out of memory when it was owed (oweUnread) comes back at
// the conversation's next load, unless a settle of it was owed (its row's
// settling write had failed) and is written aside: a settle owed before
// the hide is put aside as the deletion is owed (asideCoveredSettles), and
// one owed after it as it is paid while the deletion is still owed
// (settleNow), as when the tick reaches the conversation's settles before
// its unread deletions (owedSettle before owedUnread: a build from the
// conversation's start). Its row written aside, nothing writes it live
// again: the reply stays out of every load, a restart's too, though its
// row is kept, and what it answered stays marked answered; what the model
// sees is then what it saw before F1a (51d5a5e), whose payment deleted the
// reply (the blind review's F2). A tick that resumes after one of the
// conversation's unread deletions (debtResume) pays those owed after it
// before the conversation's settles: a settle owed after the hide and paid
// once the deletion is writes the reply live, and the reply comes back at
// the next load too (the scoped F1a round 2 review's N1). A record of no
// message (its rows were read, its possibly delivered replies could not
// be: oweUnread) has its maybeBefore from the rows its handler read, and
// is paid by it.
func (b *Bot) payUnread(ctx context.Context, k convKey, key owedKey, w *owedWrite) bool {
	ids := slices.Sorted(maps.Keys(w.gone))
	var rows []Message
	var stored map[uint]storedJSON
	newest := w.maybeBefore // a record of no message: its handler's newestUnplaced
	if len(ids) > 0 {
		var err error
		if rows, stored, err = b.rowsOfMessages(k, ids); err != nil {
			return false
		}
		newest = newestUnplaced(b.unplacedOf(w, ids), rows) // the bot's own as the deletion was owed (owedWrite.own)
	}
	if newest != 0 {
		maybe, err := b.possiblyDeliveredRows(k, newest, w.filedBefore)
		if err != nil {
			return false
		}
		rows = withRows(rows, maybe)
	}
	if len(rows) == 0 {
		return true
	}
	_, broken := b.applyDeletionOnce(queuedFiles(ctx), k, w.gone, rows, stored) // a trim that failed is owed in its turn
	// What the hand replies among them answered is restored whether or not
	// the deletion's writes went through, as the handler restores it
	// (handleDeletedBusinessMessages): a write that failed is owed, and
	// does not hold the restoration back.
	b.handRepliesDeletedLater(ctx, k, handRepliesOf(rows))
	return b.paidUnlessBroken(k, key, w, broken)
}

// paidUnlessBroken ends the payment of w, owed onto conversation k under
// key, by a deletion's application (payUnread, payOwed's trim), and reports
// whether all of it went through: none of its writes failed (broken). When
// one did, that write is owed in its turn (applyDeletionOnce), and a row
// kept for uploads whose cleanup records could not be stored is owed a
// delete for good (broken.unrecorded, HC2-55), which a later tick records
// (payHardPart); w itself is then taken off k's debt unless it was owed
// again meanwhile (settleLocked: a trim that failed owes itself again,
// another record), so it is not paid twice, and it reports false, which
// ends the tick (debtTickFailures).
func (b *Bot) paidUnlessBroken(k convKey, key owedKey, w *owedWrite, broken brokenWrites) bool {
	if !broken.any {
		return true
	}
	b.owe(k, owedDelete, broken.unrecorded, owedWrite{hard: true})
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	b.settleLocked(k, key, w)
	return false
}

// handRepliesDeletedLater runs handRepliesDeleted for the owner's hand
// replies handReplies of conversation k, which an owed deletion took (D5),
// off the tidy tick: on a goroutine of the bot's background jobs
// (maintaining), which the tick's own job holds a count of as it starts
// it, and stop waits for (awaitJobs). Its reads, the connection's lookup
// (servesNow; a failure counts as not served: what it restores waits for
// the next turn) and the turn it may start then never hold up the tick's
// payments, bounded as they are. Once ctx has ended (the bot stopping) it
// starts no turn, as for a connection not served: ctx is read after the
// lookup returns, which a cached entry answers whatever ctx says (HC2-51),
// and again where the turn would start (answerRestored). That second read
// holds back every stop the first does (ctx, once ended, stays so), and
// also one that lands during its reads and writes, or before the covers it
// restores again (restoreIfHandReplyGone); the first, kept, only has such
// a stop logged as a connection not served. A rejoin's own restoration
// (join) runs on the bot's run (runContext), which the stop ends with the
// tick's ctx, so it starts no turn then either. What it restores is
// written all the same, and waits for the next turn. A stop that lands
// after answerRestored's read lets the turn start, which the stop then
// cuts short as any turn (answerRestored).
// Its own read failing keeps them for the tidy tick to try again
// (handRepliesDeleted, retryHandReplies; HC2-57), which runs this again.
func (b *Bot) handRepliesDeletedLater(ctx context.Context, k convKey, handReplies []int) {
	if len(handReplies) == 0 {
		return
	}
	b.maintaining.Go(func() {
		defer b.recoverPanic("restoring what deleted hand replies answered")
		defer b.hold(k)() // in flight while it is applied (L1)
		served, err := b.servesNow(ctx, k)
		if err != nil {
			ErrorLogger.Printf("[%s] the owner's hand replies deleted in chat %v: the connection could not be looked up, so what they answered waits: %s", b.config.ID, k, loggedError(err))
		}
		b.handRepliesDeleted(ctx, k, handReplies, served && ctx.Err() == nil) // read after the lookup: a stop during it counts
	})
}

// owedJoins reports whether message, joining, survives its conversation's
// debt: not owed a delete, and not an album its owed trim leaves nothing
// of (N1). The caller holds chatMemoriesMu.
func (b *Bot) owedJoins(message Message) bool {
	_, ok := b.owedView(message.conv(), message)
	return ok
}

// owesLocked reports whether conversation k owes any write that keeps its
// memory loaded: all but a delete for good, of a row soft-deleted or aside,
// which no load reads (and the debt is kept unloaded too). The caller holds
// chatMemoriesMu.
func (b *Bot) owesLocked(k convKey) bool {
	for key := range b.owed[k] {
		if key.op != owedPurge {
			return true
		}
	}
	return false
}

// The bounds of a tidy tick's debt payments (N3; HC2-53). They run after
// the tick's in-memory sweeps (sweepStateIn), and stop at the first payment
// that fails (debtTickFailures), so a failing database costs a tick one
// payment whatever is owed. A payment fails on any write of it that fails,
// a trim's included since HC2-55 (paidUnlessBroken), but for those it
// leaves to others, each only logged: its videos' deletes (dropVideosOf,
// dropVideosOfItems, and tombstoneVideos under them, left to the sweep:
// A4), the close of its uploads' journal entries (closeJournalEntries),
// and the records of the uploads a trim took out of an album (below). At
// its worst its reads work and its last write fails. Its statements then,
// for a chunk of deletionChunk (500) rows or messages, with V for a bot
// that may hold videos (mayHoldVideos: each read of a deletion's videos is
// 1 statement, and 2 more when it finds some, their records made
// tombstones and their conversation's older tombstones deleted) and U for
// one more per 100 uploads past the first 100 on each try of a cleanup
// record (queueFileCleanups' batches):
//   - a delete or a purge: 1 (a purge that goes through then reads its
//     rows' videos: 1 to 3 more with V);
//   - a settle: one transaction of 2;
//   - a batch owed for good (a hard part: a /clear_hard's sibling, a row a
//     /clear_hard deleted before it could join (deleteCleared, HC2-59), or
//     rows kept for uploads whose cleanup records were lost, HC2-55): 7, its
//     soft delete and read, three tries of its cleanup records 50 ms apart
//     (+U), its blanking, and the purge of its rows that hold no upload;
//     1 to 3 more with V;
//   - a trim: 2, its row's read and its trim, 1 to 3 more with V; one that
//     leaves its row nothing takes the row whole: 6, its read, its soft
//     delete, three tries of its cleanup records (+U), its blanking or its
//     purge; 2 to 6 more with V;
//   - an unread deletion: 8 when it trims no album, its rows' read and its
//     possibly delivered read, its soft delete, and its delete for good's
//     three tries (+U), blanking and purge (7 for a buried deletion's
//     record, oweBuried, which makes no possibly delivered read); once it
//     trims A album rows, A more, and three tries of the records of the
//     uploads those trims took out (compensatingDelete): 11 + A (10 + A
//     for a buried one); 2 to 6 more with V.
//
// Each payment's cleanup records that cannot be stored pause it twice, 50
// ms each: two pauses, four for an unread deletion whose trims took
// uploads out too. The records of the uploads a trim took out of an album
// do not fail its payment: those uploads are held by no row, so no row's
// delete can be owed for them (brokenWrites). A trim that keeps its row's
// other items, or an unread deletion that only trims, goes through with
// its trims written and those records lost, after up to 5 statements (+U,
// 1 to 3 more with V) and two pauses for a trim; a database that refuses
// only those records costs a tick up to 32 such payments (the cap, by
// their weight). A trim whose compare-and-set loses to another writer
// reads and tries again (trimAttempts): contention, not failure. The
// next tick starts after the payment that failed (or the last one made),
// so one that always fails keeps no other from being paid. The
// restorations off the tick, the one an unread deletion's payment starts
// (handRepliesDeletedLater) and the retries of those whose reads failed
// (retryHandReplies, handReplyRetriesPerTick conversations a tick), run on
// background jobs, and the tick counts none of their reads, writes or
// turns.
// The cap, debtTickStatements, weighs payments (debtUnit.cost), not their
// statements: a tick makes payments weighing at most 64 in all, each 1, but
// a trim or an unread deletion 2. What each makes when it goes through (P7,
// scoped RP5): a batch of deletionChunk rows' deletes or purges, one
// statement (so 32,000 rows a tick, and a debt of 10,000 rows owed a delete
// and a purge each, 40 batches, in one tick); a batch owed for good up to
// five, its soft delete and read, the store of its cleanup records (+U),
// its blanking and its purge (500 rows of 10 uploads each, about 55), 1 to
// 3 more with V; a settle one transaction of two; a trim two to four, its
// read and its trim, the record of the uploads it took out (+U), and the
// close of their upload journal entries the bot still holds, 1 to 3 more
// with V; an unread deletion its reads (its rows, and its possibly
// delivered replies), one trim per album row it cuts and their uploads'
// record, its soft delete, and its delete for good (as a batch owed for
// good), 2 to 6 more with V.
const (
	debtTickFailures   = 1
	debtTickStatements = 64
)

// debtPos is a place in the order a tick pays a debt in: by conversation,
// operation and key: a payment's first row, or an unread deletion's place
// in the order they were owed (owe).
type debtPos struct {
	k  convKey
	op owedOp
	id uint
}

// before reports whether p comes before q in that order.
func (p debtPos) before(q debtPos) bool {
	switch {
	case p.k != q.k:
		return compareConvs(p.k, q.k) < 0
	case p.op != q.op:
		return p.op < q.op
	}
	return p.id < q.id
}

// compareConvs orders conversations as debtPos does: by connection, chat
// and topic.
func compareConvs(a, c convKey) int {
	return cmp.Or(cmp.Compare(a.businessConnectionID, c.businessConnectionID), cmp.Compare(a.chatID, c.chatID),
		cmp.Compare(a.threadID, c.threadID))
}

// debtUnit is one payment: a batch of up to deletionChunk rows of one
// conversation owed a delete or a purge (ids, their records ws), or one
// row's trim or settle (w).
type debtUnit struct {
	pos debtPos
	ids []uint
	ws  []*owedWrite
	w   *owedWrite
}

// cost is u's weight against the tick's cap (debtTickStatements): 2 for a
// trim or an unread deletion, which read before they write, 1 for the
// rest. It is a weight, not the statements u makes: a payment may make
// several times its weight (the bounds above: an unread deletion's 7 to 17
// as it fails, A and U aside).
func (u debtUnit) cost() int {
	switch u.pos.op {
	case owedTrim:
		return 2 // the row's read and its trim
	case owedUnread:
		return 2 // the rows' read and the deletion's write
	}
	return 1
}

// debtUnitsLocked is the payments a tick may make, in the order it makes
// them: b's debts in debtPos order from just after resume (from the first
// when the ticks have not resumed: resumed false), around to resume
// itself, as many as the tick's cap takes (debtTickStatements, by their
// costs; the first whatever its cost), as payDebtsIn stops at the first
// that does not fit. It builds them one conversation at a time, in order,
// and stops there: a tick no longer builds and sorts every record of every
// conversation, which at 200,000 records took 10.5 to 73.9 ms under the
// read lock (HC2-54, measured at 51d5a5e on 2026-12-12). It still sorts the
// keys of every conversation that owes, each tick: a debt of one record in
// each of 200,000 conversations took 46 ms a build (the blind review's
// measure at 6d56dae, on Linux; 133 ms at 51d5a5e). A conversation it
// reaches it builds whole and sorts, its delete and purge batches made
// over all its rows (convUnitsLocked), as the whole build did. The caller
// holds chatMemoriesMu.
//
// A batch of deletes or purges (one statement, WHERE id IN) fails whole
// only for a database fault, never for one row of it: no foreign key
// points at messages. The schema's only ones point from a bot's configs,
// users and messages at their bot (models.go:34-36) and from a user at
// its role (:400); Video.MessageID (:254) is a plain indexed column. A
// batch's hard part (payHardPart) can fail for one row's uploads or
// blanking; that ends the tick, and the next resumes after it
// (debtResume), so the rest are paid. A batch is not split.
func (b *Bot) debtUnitsLocked(resume debtPos, resumed bool) []debtUnit {
	convs := slices.SortedFunc(maps.Keys(b.owed), compareConvs)
	first := 0
	if resumed {
		first, _ = slices.BinarySearchFunc(convs, resume.k, compareConvs)
	}
	var units, last []debtUnit
	spent := 0
	add := func(u debtUnit) bool {
		if spent > 0 && spent+u.cost() > debtTickStatements {
			return false
		}
		spent += u.cost()
		units = append(units, u)
		return true
	}
	for i := range convs {
		k := convs[(first+i)%len(convs)]
		conv := b.convUnitsLocked(k)
		if resumed && k == resume.k {
			// Its payments after resume come first, those at or before it last.
			at := slices.IndexFunc(conv, func(u debtUnit) bool { return resume.before(u.pos) })
			if at < 0 {
				at = len(conv)
			}
			conv, last = conv[at:], conv[:at]
		}
		for _, u := range conv {
			if !add(u) {
				return units
			}
		}
	}
	for _, u := range last {
		if !add(u) {
			break
		}
	}
	return units
}

// convUnitsLocked is every payment conversation k's debt makes, in debtPos
// order. The caller holds chatMemoriesMu.
func (b *Bot) convUnitsLocked(k convKey) []debtUnit {
	debt := b.owed[k]
	var units []debtUnit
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
	slices.SortFunc(units, func(a, c debtUnit) int {
		return cmp.Or(cmp.Compare(a.pos.op, c.pos.op), cmp.Compare(a.pos.id, c.pos.id))
	})
	return units
}

// debtUnits is debtUnitsLocked from where the tick resumes, under
// chatMemoriesMu, released by defer.
func (b *Bot) debtUnits() []debtUnit {
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	return b.debtUnitsLocked(b.debtResume, b.debtResumed)
}

// payDebts is payDebtsIn with no context of its own to end with.
func (b *Bot) payDebts() int { return b.payDebtsIn(context.Background()) }

// payDebtsIn writes the owed writes again, a tidy tick's worth (the bounds
// above), until ctx ends, and takes those that went through off their
// conversations' debts, each only if it was not owed again meanwhile
// (settleLocked). A trim hands the uploads it drops to the cleanup job
// untried (queuedFiles): a Files API that hangs never holds the tick up. It
// returns how many owed writes were paid.
func (b *Bot) payDebtsIn(ctx context.Context) int {
	units := b.debtUnits() // in the order it pays them, from where it resumes
	paid, failed, spent := 0, 0, 0
	var last debtPos
	attempted := false
	for _, u := range units {
		if ctx.Err() != nil || (spent > 0 && spent+u.cost() > debtTickStatements) {
			break
		}
		spent += u.cost()
		before, wasAttempted := last, attempted
		last, attempted = u.pos, true
		ok := b.payUnit(ctx, u)
		if ok {
			paid += b.settleUnit(u)
			if again := b.resettled(u); again != nil {
				// A deletion of the reply owed as its settle wrote: written
				// aside in the same tick (P2), within its bounds; past the
				// cap, the next tick starts with it.
				if spent+again.cost() > debtTickStatements {
					last, attempted = before, wasAttempted
					break
				}
				spent += again.cost()
				if ok = b.payUnit(ctx, *again); ok {
					paid += b.settleUnit(*again)
				}
			}
		}
		if !ok {
			if failed++; failed >= debtTickFailures {
				break
			}
		}
	}
	if attempted {
		b.chatMemoriesMu.Lock()
		b.debtResume, b.debtResumed = last, true
		b.chatMemoriesMu.Unlock()
	}
	if paid > 0 {
		InfoLogger.Printf("[%s] %d owed database write(s) went through", b.config.ID, paid)
	}
	return paid
}

// payUnit makes payment u, and reports whether it went through.
func (b *Bot) payUnit(ctx context.Context, u debtUnit) bool {
	db := b.db.WithContext(ctx)
	switch u.pos.op {
	case owedDelete:
		if err := db.Where("id IN ?", u.ids).Delete(&Message{}).Error; err != nil {
			return false
		}
		return b.payHardPart(ctx, u)
	case owedPurge:
		if err := db.Unscoped().Where("id IN ?", u.ids).Delete(&Message{}).Error; err != nil {
			return false
		}
		b.markErased()
		b.dropVideosOf(u.ids, "their purge was paid") // gone with their delete for good already, unless that failed (A3)
		return true
	}
	return b.payOwed(ctx, u.pos.k, owedKey{id: u.pos.id, op: u.pos.op}, u.w)
}

// payHardPart deletes for good, with their uploads, the rows of the delete
// batch u owed for good (N5), once soft-deleted, as hardDeleteRows does, on
// a queuedFiles context: the tidy tick makes no Files API call, the cleanup
// job deletes the uploads and then the rows it keeps for them. It reports
// whether every step went through (P5): a read that fails, an upload whose
// cleanup record could not be stored, a blanking or a purge that failed
// fail the batch, which stays owed whole, for good, and ends the tick. Its
// retry is idempotent: a cleanup record is written once per upload and row
// (queueFileCleanups' upsert), and a row still holding an upload is never
// deleted for good (deleteForGood keeps it for its record).
func (b *Bot) payHardPart(ctx context.Context, u debtUnit) bool {
	var hard []uint
	for i, id := range u.ids {
		if u.ws[i] != nil && u.ws[i].hard {
			hard = append(hard, id)
		}
	}
	if len(hard) == 0 {
		return true
	}
	var rows []Message
	if err := b.db.WithContext(ctx).Unscoped().Where("id IN ?", hard).Find(&rows).Error; err != nil {
		return false
	}
	undone, err := b.hardDeleteRows(queuedFiles(ctx), rows)
	return err == nil && len(undone.lost) == 0 && !undone.unblanked
}

// resettled is the settle owed aside in place of the one payment u just
// made (owe, P2), or nil.
func (b *Bot) resettled(u debtUnit) *debtUnit {
	if u.pos.op != owedSettle {
		return nil
	}
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	if w := b.owed[u.pos.k][owedKey{id: u.pos.id, op: owedSettle}]; w != nil && w != u.w && w.aside {
		return &debtUnit{pos: u.pos, w: w}
	}
	return nil
}

// settleUnit takes payment u's records off their conversation's debt, and
// returns how many it took: one owed again meanwhile (another pointer, a
// retry's replaced by the settle owed aside, P2) stays, and is not paid. A
// trim's payment takes its record off itself (paidTrim, as the deletion's
// trim does): a trim no longer owed once paid counts as the one it paid.
func (b *Bot) settleUnit(u debtUnit) int {
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	if u.w != nil {
		key := owedKey{id: u.pos.id, op: u.pos.op}
		if b.settleLocked(u.pos.k, key, u.w) || (u.pos.op == owedTrim && b.owed[u.pos.k][key] == nil) {
			return 1
		}
		return 0
	}
	n := 0
	for i, id := range u.ids {
		if b.settleLocked(u.pos.k, owedKey{id: id, op: u.pos.op}, u.ws[i]) {
			n++
		}
	}
	return n
}

// payOwed writes the write w owed onto a row of conversation k again, and
// reports whether it went through: a delete or a purge as a batch of one
// (payUnit); a trim, as an unread deletion is, only when every write of
// its application did, but for those the debt's bounds name as left to
// others (paidUnlessBroken; debtTickStatements): a trim that takes its
// row whole whose soft delete, delete for good or blanking fails, or whose
// uploads' cleanup records cannot be stored, fails, and ends the tick
// (HC2-55).
func (b *Bot) payOwed(ctx context.Context, k convKey, key owedKey, w *owedWrite) bool {
	switch key.op {
	case owedDelete, owedPurge:
		return b.payUnit(ctx, debtUnit{pos: debtPos{k: k, op: key.op, id: key.id}, ids: []uint{key.id}, ws: []*owedWrite{w}})
	case owedTrim:
		rows, stored, err := readStored(b.db.WithContext(ctx).Unscoped().Where("id = ?", key.id).Limit(1))
		if err != nil {
			return false
		}
		// The trim owes itself again if it fails (applyDeletionOnce).
		if len(rows) == 0 {
			return true
		}
		// None of the messages it owes is on the row any more (a strip of
		// the row's uploads took their items out): the trim is paid with no
		// write, as cutRow with nothing gone would take the row whole. The
		// row's own message counts (goneOf), so a deletion of the captioned
		// item still cuts the caption.
		gone := goneOf(rows[0], w.gone)
		if len(gone) == 0 {
			return true
		}
		_, broken := b.applyDeletionOnce(queuedFiles(ctx), k, gone, rows, stored)
		return b.paidUnlessBroken(k, key, w, broken) // fails as payUnread's does (HC2-55)
	case owedSettle:
		return b.settleRow(ctx, k, key.id, b.settleNow(k, key.id, *w)) == nil
	case owedUnread:
		return b.payUnread(ctx, k, key, w)
	}
	return true
}

// settleNow is the owed settle w of reply row id as the conversation k
// stands now (N2): a reply its debt hides as a load would (owedView: owed a
// delete or a purge since, its customer having deleted it, or taken by an
// unread deletion, by the messages it went out as or as one that may have
// gone out as a message no row stands for), or hidden by k's clear state
// now (a clear since whose delete failed), stays aside, out of every load,
// after a restart too; what it answered is marked answered all the same, as
// the reply was delivered.
func (b *Bot) settleNow(k convKey, id uint, w owedWrite) owedWrite {
	b.chatMemoriesMu.Lock() // for writing: keptClearsLocked drops an expired kept state
	defer b.chatMemoriesMu.Unlock()
	reply := w.reply
	reply.ID = id
	if _, ok := b.owedView(k, reply); !ok || b.clearedNowLocked(k, reply) {
		w.aside = true
	}
	return w
}

// filedKey is what an owed settle keeps of reply (P8): what settleNow's
// decision reads (its row, its conversation, its sender, the messages it
// went out as, whether it may have gone out with no id, and the one it
// answers), not its text or anything else.
func filedKey(reply Message) Message {
	return Message{Model: gorm.Model{ID: reply.ID}, BotID: reply.BotID, ChatID: reply.ChatID,
		BusinessConnectionID: reply.BusinessConnectionID, ThreadID: reply.ThreadID, UserID: reply.UserID, IsUser: reply.IsUser,
		TelegramMessageID: reply.TelegramMessageID, TelegramMessageIDs: slices.Clone(reply.TelegramMessageIDs),
		PossiblyDelivered: reply.PossiblyDelivered, AnswersTelegramID: reply.AnswersTelegramID}
}

// clearedNowLocked reports whether k's clear state now hides message: its
// memory's, or what is kept of it while it is unloaded (keptClears), and the
// bot-wide cutoffs, as a load and a join go by them (deletedByClear). The
// caller holds chatMemoriesMu for writing.
func (b *Bot) clearedNowLocked(k convKey, message Message) bool {
	mem := b.chatMemories[k]
	if mem == nil {
		mem = &ChatMemory{}
		if kept := b.keptClearsLocked(k, b.monotonic()); kept != nil { // as a load reads it, expired or not (SR3-6)
			kept.restore(mem)
		}
	}
	return b.deletedByClear(mem, message)
}
