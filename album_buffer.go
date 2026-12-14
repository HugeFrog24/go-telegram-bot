package main

import (
	"context"
	"errors"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/go-telegram/bot/models"
)

const albumFlushWindow = 1 * time.Second

// albumItemCap is how many items an album holds at most (L1): Telegram's
// most for one media group. An album at it, refused items counted, flushes
// at once, and a later item of the same media group starts an album of its
// own, which the rate limit admits as any: a media group that never ends
// buffers no more than this, and no album window is pushed on past about
// this many windows.
const albumItemCap = 10

type pendingAlbum struct {
	items []*models.Message
	// row is the album's message, stored aside when its first item arrived
	// (storeAlbumArrival); stored is false when that store failed, or the
	// album was refused.
	row    Message
	stored bool
	// storing is closed once the store of the album's row, made outside
	// albumBuffersMu (H8), is done: nil for an album that stores none (a
	// refused one). Until then the ids of the items arriving are kept in
	// pendingIDs, written onto the row once it is stored; dropped is set
	// when the album is dropped meanwhile (dropAlbumsOf), and the store then
	// applies what the drop would have to the row. Guarded by
	// albumBuffersMu, as the rest; once storing is closed the store writes
	// none of them again.
	storing    chan struct{}
	pendingIDs []int
	dropped    bool
	// refused: the rate limit refused the album at its first item (B1-1):
	// nothing of it is stored, and each later item is dropped as it arrives,
	// until the album's window closes.
	refused bool
	// unpaid: a /clear handled first covered its first item as it arrived
	// (clearedSibling), so it took no token then; its flush puts it to the
	// rate limit if it keeps it (admitAtFlush). limit is the key its first
	// item takes from.
	unpaid bool
	limit  limitKey
	// release releases the hold that keeps the album's conversation in
	// flight while it is buffered and flushed (L1): by its flush once done,
	// or by the disable that drops it (dropAlbumsOf).
	release                                     func()
	to                                          replyTarget
	userID                                      int64
	username, firstName, lastName, languageCode string
	isPremium                                   bool
	messageTime                                 int
	timer                                       *time.Timer
	// seq tells the album from a later one of the same media group, which
	// its flush timer must not take (flushAlbumIf); received is how many
	// items it took, refused ones too (albumItemCap).
	seq      uint64
	received int
	// sent is the Telegram message of each of its items, as they arrive,
	// those a deletion took before they arrived included: a clear goes by
	// the newest of them no deletion took (albumsSentAfter).
	sent []int
	// edits are its items' caption edits handled before its record write
	// (HC2-19): nil for an album that stores none (a refused one), shared
	// by every copy of it (settled).
	edits *albumEdits
}

// albumEdits is what an album in flight keeps of its items' caption edits
// until its record write (HC2-19). Telegram sends an album's items as
// updates of their own, which the bot handles at once, so an item's caption
// can be edited before the album's row names the item the album's caption
// is on: that is its record write's to say (keptUploads: the last item, by
// id, that came with a caption, else its first kept), and the row names an
// item as its own message before it only when the first item handled came
// with a caption (storeAlbumArrival). So an edit of an item of an album
// whose record is not written yet is kept here (keepAlbumEdit), each
// item's newest by Telegram's date of the edit (an older one handled after
// it is not kept), and the record write (recordAlbum) takes the edit of the
// item it makes the row's own message as the album's caption, and logs
// every other of an item the row as written lists as not applied: the row
// then holds what it would hold had each edit come just after the record
// write. Once the record write ended,
// written or not (recorded), an edit goes to the row, as every edit does.
// mu is held by the record write throughout, so no edit falls between its
// look at them and its write; it is taken under no other lock.
type albumEdits struct {
	mu       sync.Mutex
	recorded bool
	captions map[int]albumEdit
}

// keptCaptions is the text of each edit kept, by item, a copy for the
// record write (mediaRecord.captions); nil for none. Its caller holds mu.
func (e *albumEdits) keptCaptions() map[int]string {
	if len(e.captions) == 0 {
		return nil
	}
	texts := make(map[int]string, len(e.captions))
	for id, c := range e.captions {
		texts[id] = c.text
	}
	return texts
}

// albumEdit is an edit of an album item's caption: its text, and the date
// Telegram gave the edit (edit_date, Unix seconds; 0 when none was given).
type albumEdit struct {
	text string
	date int
}

// albumEditsOf is the edits of the album in flight in conversation k
// (albumsInFlight: buffered, or being answered) that senderID sent, one of
// whose items is Telegram message telegramID, under albumBuffersMu; nil
// when there is none.
func (b *Bot) albumEditsOf(k convKey, telegramID int, senderID int64) *albumEdits {
	b.albumBuffersMu.Lock()
	defer b.albumBuffersMu.Unlock()
	var edits *albumEdits
	b.albumsInFlight.Range(func(key, _ any) bool {
		album := key.(*pendingAlbum)
		if album.edits != nil && album.userID == senderID && album.to.conv() == k && slices.Contains(album.sent, telegramID) {
			edits = album.edits
			return false
		}
		return true
	})
	return edits
}

func (b *Bot) bufferAlbumItem(
	ctx context.Context,
	msg *models.Message,
	to replyTarget,
	userID int64,
	username, firstName, lastName string,
	isPremium bool,
	languageCode string,
	messageTime int,
) {
	key := albumKey{conv: to.conv(), mediaGroupID: msg.MediaGroupID}
	// An album whose first item was sent before a /clear handled first takes
	// no token as that item arrives (siblingCleared, S12). Its flush clears
	// it, at no token, when each of its items was sent before the clear
	// (discardIfGone), as before; one it keeps, an item of it sent after the
	// clear, is put to the rate limit then (admitAtFlush).
	_, cleared := b.clearedSibling(b.mediaArrival(msg, to, msg.ID, []int{msg.ID}))
	limit := senderOf(msg).limitIn(to)
	var notify, refused bool
	var first, full *pendingAlbum
	// A later item goes into the album's copy under the lock, and onto its
	// row once the lock is released (recordAlbumItem); the first item's row
	// is stored once the lock is released too (storeFirstItem): no write to
	// the database holds the bot-wide album lock (blind r4 #5, H8).
	later := func() uint {
		b.albumBuffersMu.Lock()
		defer b.albumBuffersMu.Unlock()
		album, exists := b.albumBuffers[key]
		var later uint
		if !exists {
			// The album is one message to the rate limit, as before: put
			// to it as its first item arrives, once, under the album lock
			// (userLimitersMu is taken under no other lock), before anything
			// of it is stored. Refused, none of its items is (B1-1). It pays
			// for the album's photos, or, with none, for its first video
			// item; each other video item is a message of its own, taken as
			// it is prepared (prepareAlbumVideo; decision 1, round 2). One
			// whose first item a clear covered is put to it at its flush
			// instead, if the flush keeps it (unpaid).
			allowed := true
			if !cleared {
				allowed, notify = b.admitMessage(limit)
			}
			b.albumSeq++
			held := b.hold(key.conv)
			album = &pendingAlbum{
				seq:          b.albumSeq,
				release:      held,
				refused:      !allowed,
				unpaid:       cleared,
				limit:        limit,
				to:           to,
				userID:       userID,
				username:     username,
				firstName:    firstName,
				lastName:     lastName,
				isPremium:    isPremium,
				languageCode: languageCode,
				messageTime:  messageTime,
			}
			if allowed {
				album.storing, album.edits = make(chan struct{}), &albumEdits{}
				first = album
				b.albumsInFlight.Store(album, struct{}{}) // until it is answered or dropped
				album.release = func() {
					b.albumsInFlight.Delete(album)
					held()
				}
			}
			b.albumBuffers[key] = album
		} else if album.stored {
			album.row.TelegramMessageIDs = append(album.row.TelegramMessageIDs, msg.ID)
			later = album.row.ID
		} else if !album.refused && album.storing != nil && !closed(album.storing) {
			album.pendingIDs = append(album.pendingIDs, msg.ID) // onto the row once it is stored
		}
		if !album.refused {
			album.items = append(album.items, msg)
		}
		album.sent = append(album.sent, msg.ID)
		refused = album.refused
		album.received++

		if album.timer != nil {
			album.timer.Stop()
		}
		if album.received >= albumItemCap {
			delete(b.albumBuffers, key) // full: it flushes now, and the next item starts another
			full = album
			return later
		}
		seq := album.seq
		album.timer = time.AfterFunc(albumFlushWindow, func() {
			defer b.recoverPanic("album flush")
			b.flushAlbumIf(ctx, key, seq)
		})
		return later
	}()
	if refused {
		b.noteRefused(to, msg.ID) // its row never exists (B1-1, scoped H-B1 M6)
	}
	if notify {
		b.sendRateLimitExceededMessage(ctx, to) // once per ban, outside the album lock
	}
	if first != nil {
		b.storeFirstItem(first, msg, to)
	}
	if later != 0 {
		b.recordAlbumItem(later, key.conv, msg.ID)
	}
	if full != nil {
		InfoLogger.Printf("[%s] album in chat %v reached %d items: flushed now", b.config.ID, key.conv, albumItemCap)
		go func() {
			defer b.recoverPanic("album flush")
			b.flushTaken(ctx, b.settled(full))
		}()
	}
}

// closed reports whether ch is closed.
func closed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// storeFirstItem stores album's row as its first item, msg, arrives
// (storeAlbumArrival), outside albumBuffersMu, then has the album take it
// under the lock: with the ids of the items that arrived meanwhile, which
// it writes onto the row once the lock is released, as recordAlbumItem
// writes a later item's. The album's flush waits for it (flushAlbum). An
// album dropped meanwhile (dropAlbumsOf) has the deletions that left
// tombstones applied to its row, as the drop applies them to a stored one.
func (b *Bot) storeFirstItem(album *pendingAlbum, msg *models.Message, to replyTarget) {
	var row Message
	err := errAlbumRowUnstored
	var meanwhile []int
	var dropped bool
	func() {
		// Settled however the store ends, a panic too (M10): the album's
		// flush waits for storing, and its hold with it.
		defer func() {
			b.albumBuffersMu.Lock()
			defer b.albumBuffersMu.Unlock()
			album.row, album.stored = row, err == nil
			if album.stored {
				meanwhile = album.pendingIDs
				album.row.TelegramMessageIDs = append(album.row.TelegramMessageIDs, meanwhile...)
				row = album.row
			}
			album.pendingIDs, dropped = nil, album.dropped
			close(album.storing)
		}()
		row, err = b.storeAlbumArrival(msg, to)
	}()
	if err != nil {
		ErrorLogger.Printf("[%s] store album message failed: %v", b.config.ID, err)
		return
	}
	for _, id := range meanwhile {
		b.recordAlbumItem(row.ID, to.conv(), id)
	}
	if dropped {
		b.discardIfDeleted(row)
	}
}

// errAlbumRowUnstored is an album's first row whose store never returned
// (storeFirstItem).
var errAlbumRowUnstored = errors.New("the album's first row was not stored")

// albumsSentAfter is the rows of conversation k's albums in flight
// (albumsInFlight: buffered, or being answered) that a clear sent there as
// Telegram message msgID leaves, as it leaves every message sent after it
// (V1, clearReach): those whose newest item, as the album knows its items,
// was sent after the clear (albumsLeft). Their rows may name none of those
// messages yet: an album whose first item was deleted before it arrived
// names its later ones only as they are recorded (storeAlbumArrival,
// recordAlbumItem), and its row then went by the clear's cutoff alone, its
// album dropped unanswered (scoped Task B r5 F7). An item a deletion took,
// before it arrived or since, is on neither the row nor memory, so the
// album goes by its newest item no deletion took: one whose only items
// sent after the clear were deleted goes with it, in the database as in
// memory (blind H-C1 #3), by the clear's own delete, or, when those items
// are deleted only after the clear left the album, by its join, which the
// clear then refuses (deleteCleared, HC2-59). One that had joined by then
// stays, with its items sent before the clear, in memory and in the
// database: the deletion only trims it, and nothing asks the clear again.
// Only while a deletion took every item it has so far (its first one, its
// later ones still to come) does it go by those.
// An album whose row is still being stored is waited for, outside the
// lock: its row is in the database before its id is known here. A clear
// with no message of its own there (msgID 0) goes by its cutoff alone,
// albums included.
func (b *Bot) albumsSentAfter(k convKey, msgID int) []uint {
	if msgID == 0 {
		return nil
	}
	for {
		albums, storing := b.albumRowsSentAfter(k, msgID)
		if storing != nil {
			<-storing
			continue
		}
		return b.albumsLeft(k, msgID, albums) // outside albumBuffersMu: it takes chatMemoriesMu
	}
}

// albumsLeft is the rows of albums, conversation k's albums in flight with
// an item sent after a clear sent as msgID (albumRowsSentAfter), whose
// newest item no deletion took was sent after it: no tombstone, and no
// deletion owed (owedItem), as mediaItemLive decides about an item; or,
// for an album a deletion took every item of so far, whose newest item
// was. The debt is read once for them all. The caller holds no lock: it
// takes chatMemoriesMu (read), then tombstonesMu; with no albums, neither
// (HC2-50).
func (b *Bot) albumsLeft(k convKey, msgID int, albums []albumAfter) []uint {
	if len(albums) == 0 {
		return nil
	}
	left := make([][]int, len(albums))
	b.chatMemoriesMu.RLock()
	view := b.owedViewer(k)
	for i, album := range albums {
		left[i] = slices.DeleteFunc(slices.Clone(album.sent), func(id int) bool { return owedItem(view, album.row, id) })
	}
	b.chatMemoriesMu.RUnlock()
	var rows []uint
	for i, album := range albums {
		by := slices.DeleteFunc(left[i], func(id int) bool { return b.buried(k, id) })
		if len(by) == 0 {
			by = album.sent // every item it has so far deleted: by them, until its later ones arrive
		}
		if slices.ContainsFunc(by, func(id int) bool { return id > msgID }) {
			rows = append(rows, album.row.ID)
		}
	}
	return rows
}

// albumAfter is an album in flight with an item sent after a clear: its
// row, and its items' Telegram messages.
type albumAfter struct {
	row  Message
	sent []int
}

// albumRowsSentAfter is albumsSentAfter's look at the albums in flight,
// under albumBuffersMu: those of conversation k with an item sent after
// msgID, or the store of the first album row still running to wait for.
func (b *Bot) albumRowsSentAfter(k convKey, msgID int) (albums []albumAfter, storing chan struct{}) {
	b.albumBuffersMu.Lock()
	defer b.albumBuffersMu.Unlock()
	b.albumsInFlight.Range(func(key, _ any) bool {
		album := key.(*pendingAlbum)
		switch {
		case album.to.conv() != k || !slices.ContainsFunc(album.sent, func(id int) bool { return id > msgID }):
		case album.stored:
			albums = append(albums, albumAfter{row: album.row, sent: slices.Clone(album.sent)})
		case album.storing != nil && !closed(album.storing):
			storing = album.storing
			return false
		}
		return true
	})
	if storing != nil {
		return nil, storing
	}
	return albums, nil
}

// albumConvs is the conversations of the chat an admin's clear was sent in
// (clearSent) that have an album in flight: in each, the clear leaves the
// albums sent after it (leavingAlbums), as one sent there does.
func (b *Bot) albumConvs(s clearSent) []convKey {
	b.albumBuffersMu.Lock()
	defer b.albumBuffersMu.Unlock()
	var convs []convKey
	b.albumsInFlight.Range(func(key, _ any) bool {
		if k := key.(*pendingAlbum).to.conv(); s.in(k) && !slices.Contains(convs, k) {
			convs = append(convs, k)
		}
		return true
	})
	return convs
}

func (b *Bot) flushAlbum(ctx context.Context, key albumKey) {
	b.flushAlbumIf(ctx, key, 0)
}

// flushAlbumIf is flushAlbum for the album numbered seq only (0: whichever
// is buffered): its window's timer never takes a later album of its media
// group, once it went full (albumItemCap).
func (b *Bot) flushAlbumIf(ctx context.Context, key albumKey, seq uint64) {
	if captured, exists := b.takeAlbumIf(key, seq); exists {
		b.flushTaken(ctx, captured)
	}
}

// flushTaken answers album captured, taken off the buffer.
func (b *Bot) flushTaken(ctx context.Context, captured pendingAlbum) {
	defer captured.release() // once its photos are answered, or refused
	items := captured.items

	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	// The photos deleted before the album was flushed are left out (R1), and
	// leave its row, its caption with the photo it is on, before anything
	// else becomes of it; an album deleted whole is deleted for good. An
	// album sent before a /clear but handled after it is cleared with the
	// rest (S12), by its items' messages.
	conv := captured.to.conv()
	items = slices.DeleteFunc(items, func(m *models.Message) bool { return b.buried(conv, m.ID) })
	if !captured.stored {
		if len(items) > 0 {
			b.sendNotice(ctx, captured.to, "Sorry, I had trouble saving your message.")
		}
		return
	}
	row, gone := b.discardIfGone(captured.row)
	if gone || len(items) == 0 {
		return
	}
	if captured.unpaid && !b.admitAtFlush(ctx, captured, row) {
		return
	}

	b.handleAlbumMessage(ctx, items, row, captured.to, mediaRequest(ctx, captured.to, captured.userID,
		captured.username, captured.firstName, captured.lastName, captured.isPremium, captured.languageCode, captured.messageTime), captured.edits)
}

// admitAtFlush puts album to the rate limit at its flush, once, by the key
// and with the notice its first item would have taken (admitMessage): a
// /clear handled first covered that item as it arrived, so the album took
// no token then (unpaid), and its flush keeps it, an item of it sent after
// that clear (blind G1 round 2 N1). Refused, nothing of it is answered, and
// row, stored as it arrived, goes for good, as a refused album never stores
// one; it holds no Files API upload yet, as those are made only as it is
// answered (handleMediaItems). Its items count as refused in a Business
// chat, as a refused album's do (noteRefused), from before its row goes: a
// deletion of one, handled as the row is deleted, never finds a message no
// row stands for and the bot does not know it refused (R2-4).
func (b *Bot) admitAtFlush(ctx context.Context, album pendingAlbum, row Message) bool {
	allowed, notify := b.admitMessage(album.limit)
	if allowed {
		return true
	}
	InfoLogger.Printf("[%s] album row %d in chat %v, whose first item a /clear covered as it arrived, refused by the rate limit at its flush: it goes for good",
		b.config.ID, row.ID, row.conv())
	b.noteRefused(album.to, album.sent...)
	b.deleteAsCleared(row, true, false)
	if notify {
		b.sendRateLimitExceededMessage(ctx, album.to)
	}
	return false
}

// takeAlbum removes the album's buffer and returns it, under albumBuffersMu,
// once the store of its row is done (storeFirstItem): a slow store holds up
// only its own album's flush, which it never fails.
func (b *Bot) takeAlbum(key albumKey) (pendingAlbum, bool) {
	return b.takeAlbumIf(key, 0)
}

// takeAlbumIf is takeAlbum for the album numbered seq only (0: whichever
// is buffered).
func (b *Bot) takeAlbumIf(key albumKey, seq uint64) (pendingAlbum, bool) {
	album := func() *pendingAlbum {
		b.albumBuffersMu.Lock()
		defer b.albumBuffersMu.Unlock()
		album := b.albumBuffers[key]
		if album == nil || (seq != 0 && album.seq != seq) {
			return nil
		}
		delete(b.albumBuffers, key)
		return album
	}()
	if album == nil {
		return pendingAlbum{}, false
	}
	return b.settled(album), true
}

// settled is album, off the buffer, as it is once the store of its row is
// done (storeFirstItem).
func (b *Bot) settled(album *pendingAlbum) pendingAlbum {
	if album.storing != nil {
		<-album.storing
	}
	b.albumBuffersMu.Lock()
	defer b.albumBuffersMu.Unlock()
	return *album
}
