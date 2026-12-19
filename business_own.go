package main

import (
	"slices"
	"sync"
	"time"
)

const (
	// ownMessagesPerChat is how many of the bot's own messages one Business
	// chat keeps the ids of (ownMessages): the newest. As many messages it
	// refused unstored are kept, in a table of their own (noteRefused).
	ownMessagesPerChat = 64
	// ownMessageChats is how many Business chats each table keeps: past
	// it, the chat noted least recently is dropped from it.
	ownMessageChats = 1024
)

// ownMessages holds, per Business chat, the Telegram ids of the bot's own
// messages there that no row stands for, as its status line's, what a reply
// went out as that was not stored (recordTurnReply), what a notice went out
// as that its row could not record (sendResponse) or will not, its send
// having panicked (deliverNotice), or what a reply or a notice went out as
// that a deletion took whole and did not name, all of it when the deletion
// was handled before the row recorded them (noteOwnTaken, which reads a
// notice's from its registration, noticeSentIDs, until its row records
// them; sendResponse, for a notice taken on a guess as it went out), and of
// those it deleted itself, newest last (noteOwnMessages);
// and, in a table of their own, those of the messages it refused before
// storing anything of them, and the items of an album the rate limit
// refused at its flush, for a tombstone's life (noteRefused). A deletion
// that names one of them is the bot's own, or of a message that was never a
// reply: it takes no possibly delivered reply (blind H-A r3 #4, ruling R-f,
// scoped H-B1 M6).
// The tables are bounded apart, so refusals in more chats than one holds
// push out only other refusals, never a chat's own ids (blind H-B1 r2 #5).
// Guarded by mu, which nothing else is taken under: it may be taken under
// any other lock.
type ownMessages struct {
	mu      sync.Mutex
	chats   chatTable[[]int]
	refused chatTable[[]refusedMessage]
}

// chatTable is a table of up to ownMessageChats Business chats' entries:
// past it, the chat noted least recently is dropped. Its owner's lock
// guards it.
type chatTable[T any] struct {
	entries map[tombstoneChat]*chatEntry[T]
	seq     uint64
}

// chatEntry is one chat's entry of a chatTable, and when it was last noted.
type chatEntry[T any] struct {
	value T
	used  uint64
}

// noted is chat c's entry, made (dropping the chat noted least recently
// when there are too many) if there is none, and noted as used now.
func (t *chatTable[T]) noted(c tombstoneChat) *T {
	if t.entries == nil {
		t.entries = make(map[tombstoneChat]*chatEntry[T])
	}
	entry := t.entries[c]
	if entry == nil {
		if len(t.entries) >= ownMessageChats {
			t.dropLeastRecent()
		}
		entry = &chatEntry[T]{}
		t.entries[c] = entry
	}
	t.seq++
	entry.used = t.seq
	return &entry.value
}

// get is chat c's entry, nil for none.
func (t *chatTable[T]) get(c tombstoneChat) *T {
	if entry := t.entries[c]; entry != nil {
		return &entry.value
	}
	return nil
}

// dropLeastRecent drops the chat noted least recently.
func (t *chatTable[T]) dropLeastRecent() {
	var oldest tombstoneChat
	var used uint64
	found := false
	for c, entry := range t.entries {
		if !found || entry.used < used {
			oldest, used, found = c, entry.used, true
		}
	}
	delete(t.entries, oldest)
}

// refusedMessage is a message the bot refused before storing anything of
// it, and when.
type refusedMessage struct {
	id int
	at time.Time
}

// noteOwnMessages records ids as the bot's own messages in to's Business
// chat, which no row stands for or the bot deleted itself; none outside a
// Business chat, where no unplaced deletion is applied.
func (b *Bot) noteOwnMessages(to replyTarget, ids ...int) {
	if to.businessConnectionID == "" {
		return
	}
	b.ownMessages.note(tombstoneChat{conn: to.businessConnectionID, chatID: to.chatID}, ids)
}

// noteOwnTaken records as the bot's own (noteOwnMessages) the messages that
// rows of the bot's, replies and notices, went out as, which a deletion
// takes whole, before they go: on a guess, by a message they went out as,
// or by their tombstone as they are filed. All but those gone names: a
// message a row stood for that the deletion did not name stays on screen
// with no row standing for it, and a deletion of it later takes no
// possibly delivered reply (R3-1). A nil gone names none. A notice's row
// that does not record what it went out as yet stands for what its
// registration holds (noticeSentIDs: each message from the moment its send
// returned, I-7). The customer's rows and the owner's are not the bot's
// own, and nothing in a chat that is no Business chat is noted.
func (b *Bot) noteOwnTaken(rows []Message, gone map[int]bool) {
	for _, row := range rows {
		if row.IsUser || ownerSide(row) {
			continue
		}
		went := append([]int{row.TelegramMessageID}, row.TelegramMessageIDs...)
		if row.Aside { // a notice's: what it went out as, not recorded yet
			went = append(went, b.noticeSentIDs(row.conv(), row.ID)...)
		}
		var ids []int
		for _, id := range went {
			if id > 0 && !gone[id] {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			continue
		}
		k := row.conv()
		b.noteOwnMessages(replyTarget{chatID: k.chatID, businessConnectionID: k.businessConnectionID}, ids...)
	}
}

func (o *ownMessages) note(c tombstoneChat, ids []int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	own := o.chats.noted(c)
	for _, id := range ids {
		if id > 0 && !slices.Contains(*own, id) {
			*own = append(*own, id)
		}
	}
	if over := len(*own) - ownMessagesPerChat; over > 0 {
		*own = slices.Delete(*own, 0, over)
	}
}

// noteRefused records ids as messages the bot refused in to's Business chat,
// for tombstoneTTL: before storing anything of them (the rate limit, the
// command limit, a command for another bot), or, the items of an album the
// rate limit refused at its flush, before its row, stored as it arrived,
// goes for good (admitAtFlush). No row stands for them, but a customer's
// deletion of one is not of a message the bot knows nothing of (scoped
// H-B1 M6). None outside a Business chat, where no unplaced deletion is
// applied. The newest ownMessagesPerChat are kept a chat, in at most
// ownMessageChats chats.
func (b *Bot) noteRefused(to replyTarget, ids ...int) {
	if to.businessConnectionID == "" {
		return
	}
	o := &b.ownMessages
	o.mu.Lock()
	defer o.mu.Unlock()
	refused := o.refused.noted(tombstoneChat{conn: to.businessConnectionID, chatID: to.chatID})
	now := b.clock.Now()
	for _, id := range ids {
		if id > 0 {
			*refused = append(*refused, refusedMessage{id: id, at: now})
		}
	}
	*refused = slices.DeleteFunc(*refused, func(r refusedMessage) bool { return now.Sub(r.at) >= tombstoneTTL })
	if over := len(*refused) - ownMessagesPerChat; over > 0 {
		*refused = slices.Delete(*refused, 0, over)
	}
}

// notOwn is ids without those noted as the bot's own in conversation k's
// chat (noteOwnMessages), those the reply of k's running turn has gone out
// as so far, not filed yet (runningSentIDs, R2-6), those its notices have
// gone out as that their rows do not record yet (noticeSentIDs, I-7), and
// those it refused there within tombstoneTTL (noteRefused).
func (b *Bot) notOwn(k convKey, ids []int) []int {
	sent := append(b.runningSentIDs(k), b.noticeSentIDs(k, 0)...) // read apart, before o.mu: no other lock is taken under that one
	o := &b.ownMessages
	o.mu.Lock()
	defer o.mu.Unlock()
	c := tombstoneChat{conn: k.businessConnectionID, chatID: k.chatID}
	own, refused := o.chats.get(c), o.refused.get(c)
	if own == nil && refused == nil && len(sent) == 0 {
		return ids
	}
	now := b.clock.Now()
	isOwn := func(id int) bool { return slices.Contains(sent, id) || own != nil && slices.Contains(*own, id) }
	wasRefused := func(id int) bool {
		return refused != nil && slices.ContainsFunc(*refused, func(r refusedMessage) bool { return r.id == id && now.Sub(r.at) < tombstoneTTL })
	}
	return slices.DeleteFunc(slices.Clone(ids), func(id int) bool { return isOwn(id) || wasRefused(id) })
}

// runningSentIDs is the messages the reply of conversation k's running turn
// has gone out as so far (noteSent), those of the part still being sent
// with them, each from the moment its send returned (noteSending, R3-2), a
// copy read under turnsMu, nil when no turn runs there: a deletion of one
// is the bot's own, not of a reply it holds no row of. Once the reply is
// filed its row stands for them; a part deleted before then still takes the
// reply as it is filed (its tombstone, discardIfDeleted).
func (b *Bot) runningSentIDs(k convKey) []int {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	if running := b.turns[k]; running != nil {
		return append(slices.Clone(running.sentIDs), running.sendingIDs...)
	}
	return nil
}
