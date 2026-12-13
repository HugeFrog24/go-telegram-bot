package main

import (
	"errors"
	"fmt"
)

// errPhotoCleared is a media message (a photo, an album, a voice note)
// whose row a clear deleted, a deletion took whole, or whose connection was
// disabled, by the time it was checked (mediaItemLive): nothing more of it
// is fetched, sent on, stored or answered. What was sent on before that
// check is not recalled: an upload in flight finishes, and is deleted
// (uploadPhotoItems); a voice note's audio already with the speech service
// stays sent.
var errPhotoCleared = errors.New("the media message was cleared or deleted")

// errItemDeleted is one item of a media row (an album's photo; a single
// photo's, or a voice note's, own message) whose message a deletion took,
// or whose deletion is owed: that item is neither fetched nor uploaded, and
// the rest of its row goes on. It is an errPhotoCleared for that item.
var errItemDeleted = fmt.Errorf("%w (that item's own message)", errPhotoCleared)

// mediaCheck is when mediaItemLive is asked.
type mediaCheck bool

const (
	// beforeFetch: before the item's download. It reads no database and
	// loads no memory: the conversation's clears (its memory, or the clears
	// kept while it is unloaded), its debt, the tombstones and the
	// connection's stop. On a row a clear covers as its sibling
	// (siblingCleared) it deletes the row, as photoRowLive always did
	// (deleteSibling: a write, and a purge for a /clear_hard), once for each
	// item that sees it.
	beforeFetch mediaCheck = false
	// beforeUpload: once it is fetched, before any of it is sent on (its
	// upload to the Files API, or its audio to the speech service), and
	// before its transcript is stored: beforeFetch's checks, and the row
	// read from the database (photoRowLive).
	beforeUpload mediaCheck = true
)

// mediaItemLive reports whether item itemID (a Telegram message id) of
// media row row, stored aside at its arrival, is still wanted: nil when it
// is. Not wanted are
//   - the whole row (errPhotoCleared): its connection was stopped, a clear
//     covers it, its conversation's debt hides it whole (owedView), or,
//     asked beforeUpload, its row is gone from the database;
//   - that item alone (errItemDeleted): a deletion left its tombstone, or
//     its deletion is owed (owedView on the row as if it stood for that
//     item alone).
//
// Each item of a media message asks it before its download (beforeFetch)
// and again once it is fetched, before any of it is sent on (beforeUpload):
// a photo, an album's photo (uploadPhotoFromItem), a voice note
// (handleVoiceMessage); a video or a sticker's sheet asks the same, with
// its message's row and its item's id. A step that fetches and sends on in
// one call (transcribeVoice; a video's or a sticker's sheet, rendered
// between) takes the second check as its live func() error, asked once the
// item is fetched and processed, just before any of it leaves the bot. An
// upload asks it once more as its journal entry is written (uploadItemImage,
// HC2-60), and a voice note's speech request as each attempt of it, three
// at most (speechAttempts), starts to send the audio (transcribeVoice's
// liveBody, HC2-61).
//
// The caller holds none of the bot's locks (the speech request's body holds
// only its own check's: liveBody): it takes chatMemoriesMu (read), then
// tombstonesMu, and asked beforeUpload it first reads the row from the
// database and may load the conversation's memory. errItemDeleted wraps
// errPhotoCleared, so a caller that drops an item alone tests
// errors.Is(err, errItemDeleted) before errPhotoCleared (uploadPhotoItems).
func (b *Bot) mediaItemLive(row Message, itemID int, at mediaCheck) error {
	if b.connectionStopped(row.BusinessConnectionID) {
		return errPhotoCleared
	}
	rowKept, itemKept := b.mediaRowKept(row, itemID, at == beforeUpload)
	switch {
	case !rowKept:
		return errPhotoCleared
	case !itemKept || b.buried(row.conv(), itemID):
		return errItemDeleted
	}
	return nil
}

// mediaRowKept is photoRowLive's checks of row, reading the row from the
// database only when stored is set, and whether its conversation's debt
// leaves its item itemID (0: no item asked for). Without stored it reads no
// database and loads no memory: it goes by the clears kept for an unloaded
// one (clearStateLocked). Either way, a row a clear covers as its sibling
// is deleted (deleteSibling).
func (b *Bot) mediaRowKept(row Message, itemID int, stored bool) (rowKept, itemKept bool) {
	k := row.conv()
	var mem *ChatMemory
	if stored {
		var n int64
		if err := b.db.Model(&Message{}).Where("id = ?", row.ID).Count(&n).Error; err == nil && n == 0 {
			return false, false
		}
		mem = b.getOrCreateChatMemory(k)
	}
	rowKept, itemKept, sibling, siblingOf := b.rowWanted(row, itemID, mem)
	if siblingOf {
		b.deleteSibling(row, sibling)
	}
	return rowKept, itemKept
}

// rowWanted is mediaRowKept's checks of row and its item itemID (0: none
// asked for) with no side effect, by its conversation's memory mem, or,
// with mem nil, by its memory if it is loaded and else by the clears kept
// while it is unloaded (clearStateLocked): whether no clear deleted it
// (deletedByClear) or covers it as its sibling (siblingCleared, which it
// returns, for mediaRowKept to delete the row by), and its conversation's
// debt leaves it and its item. It reads no database and writes nothing
// (a lookup's live check: lookupLive). The caller holds no lock: it takes
// chatMemoriesMu (read).
func (b *Bot) rowWanted(row Message, itemID int, mem *ChatMemory) (rowKept, itemKept bool, sibling clearMark, siblingOf bool) {
	k := row.conv()
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	if mem == nil {
		mem = b.clearStateLocked(k)
	}
	view := b.owedViewer(k)
	_, kept := view(row)
	itemKept = itemID == 0 || !owedItem(view, row, itemID)
	cleared := b.deletedByClear(mem, row)
	sibling, siblingOf = siblingCleared(mem, row)
	return kept && !cleared && !siblingOf, itemKept, sibling, siblingOf
}

// owedItem reports whether view, the debt of row's conversation
// (owedViewer), hides item itemID of media row row: its deletion is owed.
// With the item's tombstone (buried), it is how mediaItemLive and a clear
// (albumsLeft) tell that a deletion took one item. The caller holds
// chatMemoriesMu.
func owedItem(view func(Message) (Message, bool), row Message, itemID int) bool {
	_, kept := view(asItem(row, itemID))
	return !kept
}

// itemDeleted reports whether Telegram message id of conversation k, an
// item of a media message, is deleted, as mediaItemLive tells of an item
// (errItemDeleted), with no row to go by (saveVideo): a deletion left its
// tombstone (buried), or its deletion is owed, by a deletion whose rows
// could not be read (owedItem, on a row that stands for that item alone) or
// by a trim owed of any row of k's. id 0 is no message. The caller holds no
// lock: it takes chatMemoriesMu (read), then tombstonesMu, as mediaItemLive
// does.
func (b *Bot) itemDeleted(k convKey, id int) bool {
	if id == 0 {
		return false
	}
	alone := asItem(Message{BusinessConnectionID: k.businessConnectionID, ChatID: k.chatID, ThreadID: k.threadID, IsUser: true}, id)
	b.chatMemoriesMu.RLock()
	owed := owedItem(b.owedViewer(k), alone, id)
	for key, w := range b.owed[k] {
		owed = owed || (key.op == owedTrim && w.gone[id])
	}
	b.chatMemoriesMu.RUnlock()
	return owed || b.buried(k, id)
}

// asItem is row as if it stood for its item itemID alone, that message its
// own and its only one, for a look at the debt by that item (owedItem). It
// is for a row of no images (an arrival row, or none at all: itemDeleted):
// its copy holds no images and no labels, which against its one-item list
// would be misaligned, so a cut of it would go whole and owedItem would
// read every item as deleted (scoped Task 4 r2 #8); and of the row's media
// notes only that item's, so a cut of the copy finds no other item's note
// astray.
func asItem(row Message, itemID int) Message {
	one := row
	one.TelegramMessageID, one.TelegramMessageIDs = itemID, []int{itemID}
	one.ImageFileIDs, one.ImageLabels, one.MediaNotes = nil, nil, nil
	for _, n := range row.MediaNotes {
		if n.TelegramMessageID == itemID {
			one.MediaNotes = append(one.MediaNotes, n)
		}
	}
	return one
}

// clearStateLocked is conversation k's memory as its clears decide
// (deletedByClear, siblingCleared): the memory if it is loaded, else one
// holding only the clears kept while it is unloaded (keptClears, L1), none
// if there are none. The caller holds chatMemoriesMu.
func (b *Bot) clearStateLocked(k convKey) *ChatMemory {
	if mem := b.chatMemories[k]; mem != nil {
		return mem
	}
	mem := &ChatMemory{}
	if kept := b.keptClears[k]; kept != nil {
		kept.restore(mem)
	}
	return mem
}
