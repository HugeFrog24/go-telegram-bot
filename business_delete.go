package main

import (
	"container/heap"
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"
	"gorm.io/gorm"
)

// handleDeletedBusinessMessages applies deleted_business_messages: messages
// deleted in a Business chat, by either side, leave its conversation (B10,
// R2), whoever sent them: the customer's, the business owner's, the bot's
// replies (a reply sent as several messages goes whole when any of them is
// deleted) and its notices. An album loses only the photos deleted, and its
// caption with the photo it is on; it goes whole with its last photo.
//
// Only the connection's own conversation is reached, whatever the bot now
// knows of the connection (S1): its rows exist only if the bot served it
// once, so a customer's deletion still takes their messages after a disable
// or once the business left the allowlist. A row stored before rows carried
// their conversation (a NULL connection) is never matched: a Business chat's
// message IDs are the business account's, the bot's own chats' are the
// bot's, and the same chat ID and number in both name unrelated messages.
// Clears and the retention job reach those rows.
//
// Tombstones (R1) are kept only for a connection the bot knows it serves
// (servesDeletions): only through such a connection can a message of the
// deletion still be on its way to be stored, and no one else's deletions can
// crowd them out; and for a conversation of a connection it no longer serves
// that has a running turn, which its disable stopped and which still files
// what it sent (ruling R-a, turnRunning): bounded, as no new turn starts
// there. They go down before the connection's lookup, as a message
// of the deletion handled at the same time waits for the same lookup and
// must find them: for a connection the bot knows nothing of yet (after a
// restart, or once evicted) they are provisional, in a pool of their own,
// laid again as the connection's own once the lookup says the bot serves
// it, withdrawn when it does not or the lookup fails, so none of a
// stranger's outlives its lookup, or counts toward the served ones' cap.
//
// A deleted message goes for good (user decision D4), as with /clear_hard:
// its rows are soft-deleted first, so no reload brings them back, then they
// leave memory, so no later request holds them, then the Files API uploads
// of their photos are deleted, and the rows with them; a row whose uploads
// could not all be deleted stays soft-deleted with their ids, for the
// cleanup job to try again. A message of them still on its way to memory
// finds its row gone and does not join.
func (b *Bot) handleDeletedBusinessMessages(ctx context.Context, deleted *models.BusinessMessagesDeleted) {
	ids := messageIDs(deleted.MessageIDs)
	if len(ids) == 0 {
		return
	}
	k := convKey{businessConnectionID: deleted.BusinessConnectionID, chatID: deleted.Chat.ID}
	defer b.hold(k)() // in flight while it is applied (L1)
	_, known := b.cachedBusinessConn(k.businessConnectionID, 0)
	var lay uint64
	if !known {
		lay = b.buryProvisionally(k, ids) // until the lookup below says whom the connection is of
	}
	served := b.servesDeletions(ctx, k, len(ids))
	switch {
	case served:
		b.buryMessages(k, ids) // the connection's own, before the rows' lookup: a message not stored yet finds them (R1)
	case b.turnRunning(k):
		// A turn its connection's disable stopped still files what it
		// sent (ruling R-a): its messages are buried as a served
		// connection's are, whether or not it has noted them yet (noteSent
		// runs once a send returns), so its row finds them (scoped H-A r2
		// F1).
		b.buryForRunningTurn(k, ids)
	case !known:
		b.unburyMessages(k, ids, lay)
	}
	gone := make(map[int]bool, len(ids))
	for _, id := range ids {
		gone[id] = true
	}
	rows, stored, err := b.rowsOfMessages(k, ids)
	if err != nil {
		// Never dropped (P1): out of memory now, owed by Telegram id, with
		// the replies any of them may be (ruling R-f, which lets it take a
		// reply it did not name), noted on the running turn first, as
		// below.
		//
		// That holds for a connection the bot does not serve (served
		// false) too (HC2-56): with the rows unread, it cannot tell a
		// stranger's conversation, which holds no row, from one of a
		// connection it served once, disabled or taken off the allowlist
		// since, whose rows the deletion must still reach (README: a
		// deletion reaches that conversation's own rows also once the bot
		// no longer serves the connection). Such a record costs its own
		// conversation alone (the views of its rows, owedView, and its
		// memory, which is not unloaded while it owes: evictableLocked)
		// and a share of the tidy tick's bounded payments
		// (debtTickStatements: 2, as any unread deletion's): a
		// stranger's payment, its reads working, finds no row and writes
		// nothing. That share can be the whole cap, tick after tick: such
		// records are never merged (HC2-49) nor capped, so N of them, filed
		// while the rows' read fails, hold up the payments of every
		// conversation the tick reaches after them for about 2N/64 ticks
		// once reads work (the blind F1b review's P5: 320 records delayed a
		// served conversation's delete by 11 ticks). That predates F1b; the
		// order and the cap are as they were.
		ErrorLogger.Printf("[%s] reading the messages deleted in chat %v, owed: %v", b.config.ID, k, err)
		notOwn := b.notOwn(k, ids)
		newest := 0
		for _, id := range notOwn {
			newest = max(newest, id)
		}
		if newest != 0 {
			b.noteUnplacedDeletion(k, newest)
		}
		b.oweUnread(k, gone, notOwn, newest) // the bot's own as now, kept for the payment (owedWrite.own)
		return
	}
	// Not the bot's own messages that no row stands for, nor those it
	// deleted itself: their deletion is not of a reply (blind H-A r3 #4).
	if newest := newestUnplaced(b.notOwn(k, ids), rows); newest != 0 {
		b.noteUnplacedDeletion(k, newest) // before the lookup: a reply filed after it finds the note
		maybe, err := b.possiblyDeliveredRows(k, newest, 0)
		if err != nil {
			// Out of memory now, owed (P1).
			ErrorLogger.Printf("[%s] reading the replies in chat %v that may have gone out as deleted messages, owed: %v", b.config.ID, k, err)
			b.oweUnread(k, nil, nil, newest)
		}
		rows = withRows(rows, maybe)
	}
	if len(rows) == 0 {
		// No row stands for them: memory still loses them, by their
		// Telegram ids, so no later request holds a deleted message.
		b.deleteFromMemory(k, gone, nil)
		return
	}
	b.applyDeletion(ctx, k, gone, rows, stored)
	b.handRepliesDeleted(ctx, k, handRepliesOf(rows), served) // what they answered is unanswered again (D5)
}

// handRepliesOf is the Telegram ids of the business owner's hand replies
// among rows.
func handRepliesOf(rows []Message) []int {
	var handReplies []int
	for _, row := range rows {
		if row.HandReply && ownerSide(row) {
			handReplies = append(handReplies, row.TelegramMessageID)
		}
	}
	return handReplies
}

// A reply of the bot's a message of which may have reached the chat with
// no Telegram id the bot knows (PossiblyDelivered: its send failed once its
// request was out) cannot be named by the deletion of that message (ruling
// R-f). A deletion that names a message no row of the conversation stands
// for takes the conversation's possibly delivered replies that message may
// be of: those answering a message older than it (AnswersTelegramID; any,
// for a reply that answered no message with an id), as Telegram's message
// ids grow in a chat, however long ago they were filed: either side may
// delete a message at any time, and these rows are the bot's own record of
// a message it is unsure it sent, so taking one a deletion did not name
// loses nothing of the customer's. They are filed as any reply (ruling R-f,
// revised), so a later turn does not answer their question again, and the
// deletion takes them from memory as from the database (applyDeletion).
// One filed while the deletion was handled finds the note it left on its
// turn (discardIfUnplaced).

// newestUnplaced is the newest of ids that none of rows stands for, 0 when
// all of them are.
func newestUnplaced(ids []int, rows []Message) int {
	placed := make(map[int]bool)
	for _, row := range rows {
		placed[row.TelegramMessageID] = true
		for _, id := range row.TelegramMessageIDs {
			placed[id] = true
		}
	}
	newest := 0
	for _, id := range ids {
		if !placed[id] {
			newest = max(newest, id)
		}
	}
	return newest
}

// noteUnplacedDeletion notes on conversation k's running turn, if any, and
// on each of its notices whose send is out (noticeSending), that a deletion
// named message newest, which no row stands for (deletedUnplaced), under
// turnsMu.
func (b *Bot) noteUnplacedDeletion(k convKey, newest int) {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	if running := b.turns[k]; running != nil {
		running.deletedUnplaced = max(running.deletedUnplaced, newest)
	}
	for n := range b.noticesOut[k] {
		n.deletedUnplaced = max(n.deletedUnplaced, newest)
	}
}

// noticeOut is a Business notice whose send is out, until what of it went
// out is written onto its row (deliverNotice), and the newest message no
// row stands for that a deletion handled meanwhile named
// (noteUnplacedDeletion), 0 for none: should the send fail once its request
// was out, that message may be the notice (ruling R-f, HC2-73). Guarded by
// turnsMu.
type noticeOut struct{ deletedUnplaced int }

// noticeSending registers a notice of Business conversation k whose send is
// about to go out, until noticeSent (deliverNotice: once what of it went
// out is written onto its row, once its send is over when nothing went out,
// or on a panic).
func (b *Bot) noticeSending(k convKey) *noticeOut {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	if b.noticesOut == nil {
		b.noticesOut = make(map[convKey]map[*noticeOut]bool)
	}
	if b.noticesOut[k] == nil {
		b.noticesOut[k] = make(map[*noticeOut]bool)
	}
	n := &noticeOut{}
	b.noticesOut[k][n] = true
	return n
}

// noticeSent ends notice n's registration in conversation k, its send
// over and what of it went out, if anything, written onto its row (or its
// send panicked), and returns the newest message no row stands for that a
// deletion handled while it was registered named, 0 for none (and for a
// nil n).
func (b *Bot) noticeSent(k convKey, n *noticeOut) int {
	if n == nil {
		return 0
	}
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	delete(b.noticesOut[k], n)
	if len(b.noticesOut[k]) == 0 {
		delete(b.noticesOut, k)
	}
	return n.deletedUnplaced
}

// noticeIDs is what a Business notice, its row row, has gone out as so far,
// each message from the moment its send returned (noteSending), until its
// row records them (recordSentIDs), is gone, or, its send having panicked,
// leaves them noted as the bot's own (deliverNotice, R2-1); it ends as
// sendResponse returns or unwinds (noticeIDsDone): a deletion of one
// meanwhile is of the bot's own message, not of a reply no row stands for
// (notOwn), and one that takes the row whole meanwhile notes them as the
// bot's own, all of them (noteOwnTaken; I-7). A panic inside recordSentIDs'
// own write ends it with them neither recorded nor noted (noticeIDsDone).
// Guarded by turnsMu.
type noticeIDs struct {
	row uint
	ids []int
}

// noticeIDsSending registers what notice row row of to's Business chat
// goes out as, until noticeIDsDone; nil outside a Business chat, where no
// unplaced deletion is applied.
func (b *Bot) noticeIDsSending(to replyTarget, row uint) *noticeIDs {
	if to.businessConnectionID == "" {
		return nil
	}
	k := to.conv()
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	if b.noticeIDsOut == nil {
		b.noticeIDsOut = make(map[convKey]map[*noticeIDs]bool)
	}
	if b.noticeIDsOut[k] == nil {
		b.noticeIDsOut[k] = make(map[*noticeIDs]bool)
	}
	n := &noticeIDs{row: row}
	b.noticeIDsOut[k][n] = true
	return n
}

// noticeIDsDone ends notice n's registration in conversation k (nil n:
// none). By now its row records what it went out as, or is gone, or that is
// noted as the bot's own (its record failing, I-7, or its send having
// panicked, R2-1), but for a panic inside that record's own write
// (recordSentIDs), which unwinds sendResponse past the record and the note
// alike: then none of those holds, and a deletion of one of those messages
// is taken as one of a message no row stands for, which takes the
// conversation's possibly delivered replies it may be
// (possiblyDeliveredRows).
func (b *Bot) noticeIDsDone(k convKey, n *noticeIDs) {
	if n == nil {
		return
	}
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	delete(b.noticeIDsOut[k], n)
	if len(b.noticeIDsOut[k]) == 0 {
		delete(b.noticeIDsOut, k)
	}
}

// noticeSentIDs is what the notices of conversation k still registered
// (noticeIDsSending) have gone out as, of every one of them for row 0, of
// that row's alone otherwise: a copy, read under turnsMu.
func (b *Bot) noticeSentIDs(k convKey, row uint) []int {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	var ids []int
	for n := range b.noticeIDsOut[k] {
		if row == 0 || n.row == row {
			ids = append(ids, n.ids...)
		}
	}
	return ids
}

// possiblyDeliveredRows is conversation k's possibly delivered replies,
// soft-deleted ones included, that answer a message older than newest, or
// none with an id: message newest may be theirs. Unless filedBefore is 0,
// only rows below row id filedBefore: those stored before an owed
// deletion was (owedWrite.filedBefore).
func (b *Bot) possiblyDeliveredRows(k convKey, newest int, filedBefore uint) ([]Message, error) {
	scope, args := b.convScope(k)
	query := b.db.Unscoped().Where(scope, args...).
		Where("possibly_delivered = ? AND is_user = ? AND answers_telegram_id < ?", true, false, newest)
	if filedBefore != 0 {
		query = query.Where("id < ?", filedBefore)
	}
	var rows []Message
	err := query.Find(&rows).Error
	return rows, err
}

// withRows is rows with those of more it does not hold yet.
func withRows(rows, more []Message) []Message {
	for _, row := range more {
		if !slices.ContainsFunc(rows, func(r Message) bool { return r.ID == row.ID }) {
			rows = append(rows, row)
		}
	}
	return rows
}

// discardIfUnplaced deletes turn's reply row, which may have gone out as a
// message with no id (PossiblyDelivered), when a deletion handled while the
// turn ran named a message no row stood for, newer than the one the reply
// answers (noteUnplacedDeletion): that message may be the reply's (ruling
// R-f). A deletion handled once the row is stored finds it itself
// (possiblyDeliveredRows).
func (b *Bot) discardIfUnplaced(turn *chatTurn, row Message) {
	if turn == nil || !row.PossiblyDelivered {
		return
	}
	b.turnsMu.Lock()
	newest := turn.deletedUnplaced
	b.turnsMu.Unlock()
	if newest <= row.AnswersTelegramID {
		return
	}
	InfoLogger.Printf("[%s] reply row %d in chat %v may have gone out as message %d, deleted before it was stored", b.config.ID, row.ID, row.conv(), newest)
	b.applyDeletion(context.Background(), row.conv(), map[int]bool{}, []Message{row}, nil)
}

// deletionChunk is how many ids one query of a deletion binds, well within
// SQLite's limit on a statement's parameters: a deletion event can name any
// number of messages (S3).
const deletionChunk = 500

// messageIDs is ids without those that name no message (0, an ephemeral
// message's, and below; S3) and without repeats.
func messageIDs(ids []int) []int {
	out := make([]int, 0, len(ids))
	seen := make(map[int]bool, len(ids))
	for _, id := range ids {
		if id > 0 && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// servesDeletions reports whether the bot knows it serves the Business
// connection of conversation k, whose deletion of n messages is being
// applied: its owner's or an allowlisted user's, enabled, able to reply. A
// connection it knows nothing of yet (after a restart, or once evicted) is
// looked up, through the cache and the one lookup concurrent callers share
// (R11). A failed lookup keeps no tombstones, logged by IDs.
func (b *Bot) servesDeletions(ctx context.Context, k convKey, n int) bool {
	served, err := b.servesNow(ctx, k)
	if err != nil {
		ErrorLogger.Printf("[%s] deletion of %d message(s) in chat %d of business connection %s: the connection could not be looked up, so no tombstones are laid: %s",
			b.config.ID, n, k.chatID, k.businessConnectionID, loggedError(err))
	}
	return served
}

// turnRunning reports whether conversation k has a running turn, under
// turnsMu. On a connection the bot no longer serves, that is one its disable
// stopped (stopConnection), or is about to (the disable is cached first),
// and it files what of its reply went out (ruling R-a).
func (b *Bot) turnRunning(k convKey) bool {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	return b.turns[k] != nil
}

// servesNow reports whether the bot knows it serves the Business
// connection of conversation k: its cached entry, or what a lookup says
// (businessConnection). A failed lookup, returned, counts as not served.
func (b *Bot) servesNow(ctx context.Context, k convKey) (bool, error) {
	conn, err := b.businessConnection(ctx, k.businessConnectionID, 0)
	if err != nil {
		return false, err
	}
	return b.serves(conn), nil
}

// rowsOfMessages is every row of conversation k, soft-deleted ones
// included, that stands for one of the Telegram messages ids (its
// TelegramMessageID, or one of its TelegramMessageIDs: a list that is not a
// JSON array names none, rowItemsJSON), each once, with its JSON columns
// as read (readStored), looked up deletionChunk ids at a time.
func (b *Bot) rowsOfMessages(k convKey, ids []int) ([]Message, map[uint]storedJSON, error) {
	scope, args := b.convScope(k)
	var rows []Message
	stored := make(map[uint]storedJSON)
	for chunk := range slices.Chunk(ids, deletionChunk) {
		found, read, err := readStored(b.db.Unscoped().Where(scope, args...).
			Where("telegram_message_id IN ? OR EXISTS (SELECT 1 FROM json_each("+rowItemsJSON+") WHERE json_each.value IN ?)", chunk, chunk))
		if err != nil {
			return nil, nil, err
		}
		for _, row := range found {
			if _, seen := stored[row.ID]; !seen {
				stored[row.ID] = read[row.ID]
				rows = append(rows, row)
			}
		}
	}
	return rows, stored, nil
}

// deleteRowsByID runs del on the rows with ids, deletionChunk at a time,
// and returns the first error.
func deleteRowsByID(ids []uint, del func(chunk []uint) error) error {
	for chunk := range slices.Chunk(ids, deletionChunk) {
		if err := del(chunk); err != nil {
			return err
		}
	}
	return nil
}

// cutRow is what the deletion of the Telegram messages gone does to row: an
// album (a user's photo row whose images each know their message) keeps the
// photos not deleted with their labels (withoutImages), its caption unless
// the photo it is on was, and the media notes that count on what is left of
// it (keepNotes): none of an item deleted, nor of one it does not stand for
// (J1 for notes); lost are the uploads of the photos it loses. It goes
// whole once it keeps no photo, no caption and no note that counts (one
// that counted before the cut too: a note never comes to count). An
// album before its uploads are recorded (a user's row of its items'
// messages alone, storeAlbumArrival) keeps the messages not deleted, the
// notes that count on them, and its caption unless the item it is on was
// (T2); it goes whole once no message is left, whatever its notes, as it
// then stands for no item. Any other row goes whole. A row with no notes
// goes as it did before rows carried them. What a writer's bug left on the
// row that the cut drops is not logged here: the trim that writes the cut
// logs it (cutRowStray, trimAlbumRow).
func cutRow(row Message, gone map[int]bool) (trimmed Message, lost []string, whole bool) {
	trimmed, lost, whole, _ = cutRowStray(row, gone)
	return trimmed, lost, whole
}

// cutRowStray is cutRow, and what of a writer's bug the cut dropped
// (strayMedia): labels that did not match the images, a note on no item the
// row stood for.
func cutRowStray(row Message, gone map[int]bool) (trimmed Message, lost []string, whole bool, stray strayMedia) {
	switch {
	case row.IsUser && len(row.ImageFileIDs) == 0 && len(row.TelegramMessageIDs) > 0:
		trimmed = row
		trimmed.TelegramMessageIDs = slices.DeleteFunc(slices.Clone(row.TelegramMessageIDs), func(id int) bool { return gone[id] })
		if gone[row.TelegramMessageID] {
			trimmed.Text, trimmed.TelegramMessageID = "", 0
		}
		if len(trimmed.TelegramMessageIDs) == 0 {
			return Message{}, nil, true, strayMedia{}
		}
		stray.notes = keepNotes(&trimmed, row, gone)
		return trimmed, nil, false, stray
	case !row.IsUser || len(row.ImageFileIDs) == 0 || len(row.TelegramMessageIDs) != len(row.ImageFileIDs):
		return Message{}, nil, true, strayMedia{}
	}
	trimmed = row
	_, stray = withoutImages(&trimmed, func(fileID string, messageID int) bool {
		if gone[messageID] {
			lost = append(lost, fileID)
			return true
		}
		return false
	})
	if gone[row.TelegramMessageID] {
		trimmed.Text = ""
	}
	if keepNotes(&trimmed, row, gone) {
		stray.notes = true
	}
	if len(trimmed.ImageFileIDs) == 0 && strings.TrimSpace(trimmed.Text) == "" && notesText(trimmed) == "" {
		return Message{}, nil, true, strayMedia{}
	}
	return trimmed, lost, false, stray
}

// notesWithout is notes without those on the Telegram messages gone, in
// their order: a deletion of an item takes its note. None left is none
// (nil).
func notesWithout(notes []MediaNote, gone map[int]bool) []MediaNote {
	var kept []MediaNote
	for _, n := range notes {
		if !gone[n.TelegramMessageID] {
			kept = append(kept, n)
		}
	}
	return kept
}

// noteCounts reports whether a media note on Telegram message item counts
// on row (J1 for notes): it names an item row stands for, by the one rule
// the video store goes by (standsForItem): one of its TelegramMessageIDs
// when it lists any, else its own TelegramMessageID. It drops that rule's
// cases in which no message tells anything, and so stands: a note naming no
// item (0) never counts, nor does any note on a row that names no message of
// its own and lists none. Only a note that counts is shown (notesText),
// keeps a row a deletion leaves nothing else of (cutRow), and stays through
// a cut (keepNotes). One that does not is a writer's bug.
func noteCounts(row Message, item int) bool {
	return item != 0 && (row.TelegramMessageID != 0 || len(row.TelegramMessageIDs) > 0) && standsForItem(row, item)
}

// keepNotes leaves m, what a cut makes of row, the media notes it holds
// that count on it (noteCounts) and counted on row before it, in their
// order, and none on the Telegram messages gone: a deletion of an item
// takes its note, and so does a cut that leaves the row no longer standing
// for the item. A note never comes to count: one on a row's own message
// that its list left out stays out once the list is emptied, though the
// row then stands for that message (blind r2 #2, scoped r2 #2). None left
// is none (nil). A note it drops that did not count on row names no item
// the row stood for, a writer's bug: it reports that (stray), for the
// caller that writes the row to log, as misaligned labels are (logStray).
func keepNotes(m *Message, row Message, gone map[int]bool) (stray bool) {
	var kept []MediaNote
	for _, n := range m.MediaNotes {
		switch {
		case !gone[n.TelegramMessageID] && noteCounts(*m, n.TelegramMessageID) && noteCounts(row, n.TelegramMessageID):
			kept = append(kept, n)
		case !noteCounts(row, n.TelegramMessageID):
			stray = true
		}
	}
	m.MediaNotes = kept
	return stray
}

// applyDeletion takes the Telegram messages gone out of conversation k, as
// rows (those rowsOfMessages read) stand for them: in the database, in
// memory, and on the Files API (handleDeletedBusinessMessages). An album
// that keeps some of its photos is trimmed as it is when written
// (trimAlbumRow). An album whose trim fails stops nothing else of the
// deletion (blind r5 #2): the deletions laid for its messages are applied to
// it once more afterwards (reapplyTombstones). A deletion that trims an
// album can wait two paced batches of Files API deletes in its handler
// (inlineFilesWait each, up to 10 s): the photos the trim took out, then
// the rows it deletes whole. stored is the rows' JSON columns as read, by
// id, for the trims' first compare (storedOrWritten): nil, or a row it
// lacks, as the bot writes them. A row kept for uploads whose cleanup
// records could not be stored (brokenWrites.unrecorded) is owed a delete
// for good, as the debt's payment owes it (payUnread): the tidy tick
// records them (payHardPart), and the cleanup job then deletes the uploads
// and the row (HC2-55). What else failed is owed in its turn.
func (b *Bot) applyDeletion(ctx context.Context, k convKey, gone map[int]bool, rows []Message, stored map[uint]storedJSON) {
	failed, broken := b.applyDeletionOnce(ctx, k, gone, rows, stored)
	b.owe(k, owedDelete, broken.unrecorded, owedWrite{hard: true})
	for _, row := range failed {
		b.reapplyTombstones(ctx, k, row)
	}
}

// reapplyTombstones applies to album row, whose trim failed, the deletions
// that left a tombstone for its messages, to the row as it is now, once, as
// discardIfDeleted applies them to a row stored late: the deleted photos do
// not stay because one trim gave up. A second failure is logged by ids. A
// row kept for uploads whose cleanup records could not be stored is owed a
// delete for good, as applyDeletion owes it (HC2-55).
//
// The failed deletion's own messages of the row are owed already (owedTrim,
// applyDeletionOnce), and the tidy tick tries their trim again until it
// goes through (while the bot runs: the debt is kept in memory only), so
// nothing is lost when this pass misses them: it reads
// tombstones alone (buriedOf), which hold them only if the deletion laid
// them and they are kept still (quotas, caps, expiry). What it adds is
// applying sooner the tombstones it finds, other deletions' among them
// (HC2-67b).
func (b *Bot) reapplyTombstones(ctx context.Context, k convKey, row Message) {
	now, stored, err := readStored(b.db.Unscoped().Where("id = ?", row.ID).Limit(1))
	if err != nil {
		ErrorLogger.Printf("[%s] reading album row %d in chat %v again: %v", b.config.ID, row.ID, k, err)
		return
	}
	if len(now) == 0 {
		return // gone meanwhile, for good
	}
	gone := b.buriedOf(now[0])
	if len(gone) == 0 {
		return
	}
	failed, broken := b.applyDeletionOnce(ctx, k, gone, now, stored)
	b.owe(k, owedDelete, broken.unrecorded, owedWrite{hard: true})
	if len(failed) > 0 {
		ErrorLogger.Printf("[%s] album row %d in chat %v still holds deleted messages %v", b.config.ID, row.ID, k, slices.Sorted(maps.Keys(gone)))
	}
}

// applyDeletionOnce is applyDeletion's one pass: it returns the album rows
// whose trim failed, having applied the rest, and what of its writes failed
// (broken). A write that fails is owed (M2): the conversation's debt keeps
// what it would have taken out of every load until the tidy tick writes it.
// Before any row goes, the messages it takes off rows count as placed in
// the unread deletions owed that name them (placeOwed, HC2-48): every
// message a row it takes whole stood for, not only those of gone, and the
// messages of gone a row it trims stands for, the rest of which that row
// stands for still (placedBy, as rows were read).
func (b *Bot) applyDeletionOnce(ctx context.Context, k convKey, gone map[int]bool, rows []Message, stored map[uint]storedJSON) (failed []Message, broken brokenWrites) {
	b.placeOwed(k, placedBy(rows, gone)...)
	var wholeIDs []uint
	var whole []Message
	var lost []string
	trimmed := 0
	for _, row := range rows {
		if _, _, all := cutRow(row, gone); !all {
			cut, dropped, kept, err := b.trimAlbumRowAsRead(row, storedOrWritten(stored, row), gone)
			if err != nil {
				// The row's own messages of the deletion, which may name
				// thousands, and how many it named (HC2-67c).
				own := goneOf(row, gone)
				ErrorLogger.Printf("[%s] taking deleted messages %v out of album row %d in chat %v (%d deleted in all): %v",
					b.config.ID, slices.Sorted(maps.Keys(own)), row.ID, k, len(gone), err)
				b.owe(k, owedTrim, []uint{row.ID}, owedWrite{gone: own})
				failed, broken.any = append(failed, row), true
				continue
			}
			b.paidTrim(k, row.ID, gone)
			if kept {
				trimmed, lost = trimmed+1, append(lost, dropped...)
				continue
			}
			if cut.ID == 0 {
				continue // gone meanwhile, for good
			}
			row = cut // what is left of it goes whole
		}
		whole, wholeIDs = append(whole, row), append(wholeIDs, row.ID)
	}
	// What the bot's rows taken whole went out as and the deletion did not
	// name stays on screen: the bot's own from before they go (R3-1).
	b.noteOwnTaken(whole, gone)
	if err := deleteRowsByID(wholeIDs, func(chunk []uint) error {
		return b.db.Where("id IN ?", chunk).Delete(&Message{}).Error
	}); err != nil {
		// Memory and the uploads still go: deleteForGood deletes the rows
		// for good after their uploads. Those it keeps for their uploads,
		// or fails to delete, stay live: they owe the delete (M2).
		ErrorLogger.Printf("[%s] deleting the messages deleted in chat %v: %v", b.config.ID, k, err)
		b.owe(k, owedDelete, wholeIDs, owedWrite{})
		broken.any = true
	}
	b.deleteFromMemory(k, gone, wholeIDs)
	InfoLogger.Printf("[%s] %d message(s) deleted in chat %v left its conversation (%d row(s) whole, %d album(s) in part)",
		b.config.ID, len(gone), k, len(wholeIDs), trimmed)

	// The deleted messages' videos go for good, by the messages they came
	// in (A3): an album's trimmed items' exactly, a trim that failed and is
	// owed too, and an item's not linked to its row yet. Those of the rows
	// that go whole go with them as well (deleteForGood).
	b.dropVideosOfItems(k, gone, "their messages were deleted")
	b.compensatingDelete(ctx, 0, lost) // their album's trim took them out of its row
	// What it leaves undone is logged, and its purge owed; a lost upload
	// record is reported (broken.unrecorded), for its caller to owe the
	// rows holding it a delete for good (HC2-55): applyDeletion,
	// reapplyTombstones, and the debt's payments (payUnread, payOwed's
	// trim).
	undone, err := b.hardDeleteRows(ctx, whole)
	if err != nil || len(undone.lost) > 0 || undone.unblanked {
		broken.any = true
		broken.unrecorded = rowsHolding(whole, undone.lost)
	}
	return failed, broken
}

// brokenWrites is what of a deletion's writes failed (applyDeletionOnce):
// whether any did (a trim, the soft delete, the delete for good, a
// blanking), each owed or retried in its turn, and the rows kept for
// uploads whose cleanup records could not be stored (unrecorded), which
// applyDeletionOnce does not owe: its caller owes them a delete for good
// (HC2-55). An album's photos its trim took out whose records fail
// are held by no row, and their upload journal entries closed as the
// album was recorded (unless that close failed), so neither the debt nor
// the reconcile, which deletes only uploads an open entry names
// (journaledUploads), deletes them.
type brokenWrites struct {
	any        bool
	unrecorded []uint
}

// rowsHolding is the ids of the rows that hold any of the uploads fileIDs.
func rowsHolding(rows []Message, fileIDs []string) []uint {
	var ids []uint
	for _, row := range rows {
		if slices.ContainsFunc(row.ImageFileIDs, func(fid string) bool { return slices.Contains(fileIDs, fid) }) {
			ids = append(ids, row.ID)
		}
	}
	return ids
}

// goneOf is the messages of gone that album row stands for (its own and
// its items'): what a trim of it owes (N4), so the trim of those alone,
// which the deletion's second pass makes (reapplyTombstones), pays it.
func goneOf(row Message, gone map[int]bool) map[int]bool {
	own := make(map[int]bool)
	for _, id := range append([]int{row.TelegramMessageID}, row.TelegramMessageIDs...) {
		if gone[id] {
			own[id] = true
		}
	}
	return own
}

// trimAttempts bounds how often trimAlbumRow reads an album's row again
// after another write changed it first. Each miss is another write that
// succeeded, and an album has at most 10 items, so as many deletions and
// recordings race a trim at most (scoped r5 F1).
const trimAttempts = 64

// trimAlbumRow writes the deletion of the Telegram messages gone onto the
// album row as read (cutRow), the labels of its images and the notes of its
// items with them: only while the row is still as read, a compare-and-set,
// so another write meanwhile, another deletion's of the same album, an item
// recorded or a strip, is never undone (scoped r4 N2); otherwise it reads
// the row again and trims that. kept reports that the row was trimmed (cut,
// losing the uploads dropped); otherwise what is left of it, as last read,
// is cut for the caller to delete whole, or zero if the row is gone. Its
// first compare holds the row's JSON columns as the bot writes them
// (writtenJSON): trimAlbumRowAsRead, for a row read with them.
func (b *Bot) trimAlbumRow(row Message, gone map[int]bool) (cut Message, dropped []string, kept bool, err error) {
	return b.trimAlbumRowAsRead(row, writtenJSON(row), gone)
}

// trimAlbumRowAsRead is trimAlbumRow onto row as read, its JSON columns
// stored: each compare holds them byte for byte (col IS ?), and a row read
// again is read with them (readStored), so a value no writer here makes
// matches as it is (HC2-31, HC2-32).
func (b *Bot) trimAlbumRowAsRead(row Message, stored storedJSON, gone map[int]bool) (cut Message, dropped []string, kept bool, err error) {
	for range trimAttempts {
		trimmed, lost, all, stray := cutRowStray(row, gone)
		if all {
			return row, nil, false, nil
		}
		result := b.db.Unscoped().Model(&Message{}).
			Where("id = ? AND text IS ? AND telegram_message_id IS ? AND telegram_message_ids IS ? AND image_file_ids IS ? "+
				"AND image_labels IS ? AND media_notes IS ?",
				row.ID, row.Text, row.TelegramMessageID, stored.telegramMessageIDs, stored.imageFileIDs, stored.imageLabels,
				stored.mediaNotes).
			Select("ImageFileIDs", "TelegramMessageIDs", "Text", "TelegramMessageID", "ImageLabels", "MediaNotes").
			Updates(&Message{ImageFileIDs: trimmed.ImageFileIDs, TelegramMessageIDs: trimmed.TelegramMessageIDs, Text: trimmed.Text,
				TelegramMessageID: trimmed.TelegramMessageID, ImageLabels: trimmed.ImageLabels, MediaNotes: trimmed.MediaNotes})
		if result.Error != nil {
			return Message{}, nil, false, result.Error
		}
		if result.RowsAffected > 0 {
			b.markErased() // the items deleted leave the row's text
			b.logStray(row.ID, stray)
			return trimmed, lost, true, nil
		}
		now, read, err := readStored(b.db.Unscoped().Where("id = ?", row.ID).Limit(1))
		if err != nil {
			return Message{}, nil, false, err
		}
		if len(now) == 0 {
			return Message{}, nil, false, nil
		}
		row, stored = now[0], read[now[0].ID]
	}
	return Message{}, nil, false, errAlbumRowContended
}

// errAlbumRowContended is an album row that kept changing under a deletion's
// trim.
var errAlbumRowContended = errors.New("the album's row kept changing")

// jsonColumn is s as a JSON column stores it (the json serializer): its
// JSON, or NULL for none.
func jsonColumn[T any](s []T) any {
	if s == nil {
		return nil
	}
	data, err := json.Marshal(s)
	if err != nil {
		return nil
	}
	return string(data)
}

// storedJSON is a message row's four JSON columns as read, each as the
// driver gave it: nil for NULL, its text (or bytes) otherwise. The
// compare-and-sets compare them byte for byte (col IS ?), never through
// json(): stripRow, trimAlbumRow and writeRecord all four,
// blankDeletedArrival three, all but image_file_ids. So a value no writer
// here makes (the JSON text null, the empty text, keys in another order, a
// field more) matches as it is on the first try that read it (HC2-31,
// HC2-32), and is written over only where that writer writes the column: a
// strip and a trim write all four, a blanking no image_labels or
// image_file_ids, an album's record no media_notes, and a column a write
// leaves out keeps its value. The write is as ever: gorm's json serializer,
// NULL for none.
type storedJSON struct {
	imageFileIDs, telegramMessageIDs, imageLabels, mediaNotes any
}

// writtenJSON is row's JSON columns as the bot writes them (jsonColumn):
// what a row it stored holds, and a row it read back without them (a
// compare against it misses on any other value, and the writer reads the
// row again, with them).
func writtenJSON(row Message) storedJSON {
	return storedJSON{jsonColumn(row.ImageFileIDs), jsonColumn(row.TelegramMessageIDs), jsonColumn(row.ImageLabels), jsonColumn(row.MediaNotes)}
}

// storedOrWritten is row's JSON columns as stored holds them, read, or else
// as the bot writes them (writtenJSON).
func storedOrWritten(stored map[uint]storedJSON, row Message) storedJSON {
	if s, ok := stored[row.ID]; ok {
		return s
	}
	return writtenJSON(row)
}

// storedValue is a column scanned as the driver gives it (readStored).
type storedValue struct{ v any }

// Scan keeps src, a copy of its bytes for a BLOB.
func (s *storedValue) Scan(src any) error {
	if raw, ok := src.([]byte); ok {
		src = slices.Clone(raw)
	}
	s.v = src
	return nil
}

// Value is the column as scanned, bound back as it was read.
func (s storedValue) Value() (driver.Value, error) { return s.v, nil }

// GormDataType gives gorm's parse of rowAsRead a column type, as it would
// otherwise take the field for a relation; rowAsRead is never migrated, and
// the value is bound back as it was read, whatever it holds.
func (storedValue) GormDataType() string { return "text" }

// rowAsRead is a message row read with its JSON columns as read
// (readStored).
type rowAsRead struct {
	Message
	StoredImageFileIDs       storedValue `gorm:"column:stored_image_file_ids"`
	StoredTelegramMessageIDs storedValue `gorm:"column:stored_telegram_message_ids"`
	StoredImageLabels        storedValue `gorm:"column:stored_image_labels"`
	StoredMediaNotes         storedValue `gorm:"column:stored_media_notes"`
}

// storedColumns is a message row with its JSON columns again, as read, under
// rowAsRead's names.
const storedColumns = "messages.*, messages.image_file_ids AS stored_image_file_ids, " +
	"messages.telegram_message_ids AS stored_telegram_message_ids, messages.image_labels AS stored_image_labels, " +
	"messages.media_notes AS stored_media_notes"

// readStored is the message rows q finds, in one read, with each one's JSON
// columns as read (storedJSON), by row id. A value gorm's json serializer
// cannot parse fails the read, as any read of its row does: there is no
// lenient serializer, and no writer here makes one (HC2-31's ruling 3).
func readStored(q *gorm.DB) ([]Message, map[uint]storedJSON, error) {
	var found []rowAsRead
	if err := q.Model(&Message{}).Select(storedColumns).Find(&found).Error; err != nil {
		return nil, nil, err
	}
	rows := make([]Message, 0, len(found))
	stored := make(map[uint]storedJSON, len(found))
	for _, r := range found {
		rows = append(rows, r.Message)
		stored[r.ID] = storedJSON{r.StoredImageFileIDs.v, r.StoredTelegramMessageIDs.v, r.StoredImageLabels.v, r.StoredMediaNotes.v}
	}
	return rows, stored, nil
}

// deleteFromMemory takes the rows wholeIDs out of conversation k's memory,
// if it is loaded, and the photos of the messages gone out of its albums. In
// the same step it applies the deletion to the turn and the batch that hold
// them, as the sender's own clear of those messages would (R9,
// stopForRemovalLocked): a turn answering only deleted messages stops
// silently, one that also answers others, or that read a deleted reply (not
// one the bot only guesses was deleted: guessed, HC2-72 F1), an answered
// message deleted or a photo or caption of an album, restarts without them,
// or, having shown its answer, finishes with its reply set aside; a batch of
// deleted messages alone is dropped.
func (b *Bot) deleteFromMemory(k convKey, gone map[int]bool, wholeIDs []uint) {
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	mem := b.chatMemories[k]
	if mem == nil {
		return
	}
	wholeSet := make(map[uint]bool, len(wholeIDs))
	for _, id := range wholeIDs {
		wholeSet[id] = true
	}
	// A copy of a message the deletion names that it would leave nothing of
	// goes as a whole row does, though its row stays (an album's row holding
	// photos its copy does not): nothing deleted stays in memory (scoped r4
	// N2).
	emptied := func(m Message) bool {
		if !gone[m.TelegramMessageID] && !slices.ContainsFunc(m.TelegramMessageIDs, func(id int) bool { return gone[id] }) {
			return false
		}
		_, _, all := cutRow(m, gone)
		return all
	}
	whole := func(m Message) bool { return m.ID != 0 && (wholeSet[m.ID] || emptied(m)) }
	// A possibly delivered reply the deletion takes though it names none of
	// its messages: the bot only guesses it was deleted (ruling R-f,
	// possiblyDeliveredRows).
	guessed := func(m Message) bool {
		return !m.IsUser && m.PossiblyDelivered && wholeSet[m.ID] && !gone[m.TelegramMessageID] &&
			!slices.ContainsFunc(m.TelegramMessageIDs, func(id int) bool { return gone[id] })
	}
	answered := mem.answeredThrough.Load()
	b.stopForRemovalLocked(k, mem, removal{
		budgeted: true, // its restarts are bounded (L5)
		theirs:   func(m Message) bool { return m.IsUser && whole(m) },
		// A message the turn read that the window trimmed since goes by its
		// row: the deletion found the rows it takes whole by their Telegram
		// messages (wholeIDs). One it only cuts (an album that loses a photo
		// or its caption) cannot be told from what the turn recorded (its
		// newest Telegram message alone): it counts as one it leaves
		// (scoped G1 F1).
		recorded: func(m readMessage) bool { return wholeSet[m.id] },
		// What a turn that read m must not keep what it wrote from (S8): a
		// message not the user's that goes (the bot's reply, the owner's), a
		// user message already answered that goes (one unanswered is theirs),
		// and an album the deletion changes: one that loses a photo, its
		// caption, or a note it showed (notesText: one that counts, N1). An
		// album it leaves as the turn read it is untouched, a cut that drops
		// a note that did not count, which no turn read, included, and so is
		// a reply the bot only guesses was deleted (guessed): it is taken,
		// but the reply being written goes on (HC2-72 F1). A deletion owed
		// since its messages could not be looked up comes here too
		// (fileUnread), and leaves that reply alike.
		touched: func(m Message) bool {
			if whole(m) {
				return !guessed(m) && (!m.IsUser || m.Seq <= answered)
			}
			cut, lost, all := cutRow(m, gone)
			return !all && (len(lost) > 0 || cut.Text != m.Text || notesText(cut) != notesText(m))
		},
		media: func(running *chatTurn) bool {
			return running.mediaRow != 0 && wholeSet[running.mediaRow]
		},
		batch: func(p *pendingIntake) bool {
			held := false
			for _, m := range mem.Messages {
				if m.IsUser && m.Seq >= p.firstSeq && m.Seq <= p.lastSeq {
					if !whole(m) {
						return false
					}
					held = true
				}
			}
			return held
		},
	})
	mem.Messages = slices.DeleteFunc(mem.Messages, whole)
	for i, m := range mem.Messages {
		if cut, _, all := cutRow(m, gone); !all {
			mem.Messages[i] = cut
		}
	}
}

// hardDeleteRows deletes rows, already soft-deleted, for good with the Files
// API uploads they hold, on a context of its own, bounded as a compensation
// is (the update's context may end first). A row whose uploads could not
// all be deleted stays soft-deleted with their ids, its text gone
// (keepForFileCleanup), for the cleanup job to finish (FileCleanup).
//
// It returns what it left undone (deleteForGood's undeleted) and its
// error: the debt's payment fails on a part left undone (payHardPart, P5);
// a deletion's application (applyDeletionOnce's callers) and deleteAsCleared
// (deleteSibling's, deleteCleared's for a join a clear refused, and
// admitAtFlush's for an album the rate limit refused at its flush) owe a
// row kept for an upload whose cleanup record was lost a delete for good
// (HC2-55).
func (b *Bot) hardDeleteRows(ctx context.Context, rows []Message) (undeleted, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), compensatingDeleteTimeout)
	defer cancel()
	u, err := b.deleteForGood(ctx, rows)
	if err != nil {
		ErrorLogger.Printf("[%s] deleting %d deleted message row(s) for good: %v", b.config.ID, len(rows), err)
		var failed *purgeError
		if errors.As(err, &failed) { // their content stays: owed (M2)
			for _, row := range rows {
				if slices.Contains(failed.ids, row.ID) {
					b.owe(row.conv(), owedPurge, []uint{row.ID}, owedWrite{})
				}
			}
		}
	}
	return u, err
}

// Tombstones (R1): go-telegram/bot runs each update on a goroutine of its
// own, so a deletion can be handled before the message it deletes is
// stored, or before the bot's reply it deletes is filed. A deletion leaves a
// tombstone per message, before it looks the messages up; each message's
// path checks them once its row is stored (discardIfDeleted) and again as
// it joins its conversation (placeJoining). A tombstone lasts tombstoneTTL,
// longer than an update takes to be stored or a turn to file its reply.
//
// They are bounded, in two pools (T7):
//
//   - a connection the bot knows it serves keeps at most tombstoneChatQuota
//     of its own in each chat, and tombstoneQuota in all its chats. A chat
//     over its quota drops its oldest message's, by Telegram's message ids,
//     whenever each was laid, so a later deletion of older messages never
//     drops a newer one's, still on its way (task-B-review-r4.md); a
//     connection over its quota drops the oldest of its chat that holds the
//     most, so one customer's mass deletion drops its own before another
//     customer's. A deletion of more than a chat's quota keeps its newest
//     messages. The bot keeps at most tombstoneCap of them in all, sized
//     from the users who may connect it (the owner and
//     business.allowed_connection_users): a quota for each, and one more as
//     a margin (a connection made again, whose old tombstones are still
//     young), so no connection the bot serves within its quota ever keeps
//     another from laying its own. The tombstones of connections the bot no
//     longer serves (stale) count within the cap, and are the first to go
//     past it; then a connection drops its own, never another served one's
//     (S2);
//   - a connection the bot knows nothing of yet has its tombstones laid
//     provisionally, before its lookup, in a pool of their own of at most
//     provisionalTombstoneCap, oldest dropped first, which counts toward no
//     connection's quota nor the bot's cap: the lookup lays them again as
//     the connection's own if the bot serves it, and withdraws them
//     otherwise, so no stranger's crowds out a served connection's.
//
// About a megabyte for every ten users who may connect the bot, and a
// tenth of one for the provisional pool.
const (
	tombstoneTTL            = 30 * time.Minute
	tombstoneQuota          = 1000
	tombstoneChatQuota      = 500
	provisionalTombstoneCap = 1000
)

// tombstoneCap is how many tombstones of the connections it serves the bot
// keeps at most: tombstoneQuota for each user who may connect it, and one
// more as a margin.
func (b *Bot) tombstoneCap() int {
	users := 1 // the owner
	if b.config.Business != nil {
		users += len(b.config.Business.AllowedConnectionUsers)
	}
	return tombstoneQuota * (users + 1)
}

// tombstone is one deleted Telegram message of one conversation's chat (the
// bot is implied: each bot keeps its own).
type tombstone struct {
	conn   string
	chatID int64
	msgID  int
}

// tombstoneChat is one chat of one Business connection, whose tombstones
// share a quota (tombstoneChatQuota).
type tombstoneChat struct {
	conn   string
	chatID int64
}

// chat is the chat of the connection t is in.
func (t tombstone) chat() tombstoneChat { return tombstoneChat{conn: t.conn, chatID: t.chatID} }

// laid is how a tombstone was laid: when, by which laying (lay, which tells
// one laying from another at the same time), and in which pool.
type laid struct {
	at          time.Time
	lay         uint64
	provisional bool
}

// laidTombstone is a tombstone as laid, in a queue or a heap. An entry whose
// tombstone was laid again since, withdrawn or dropped is stale: it is only
// taken off its queue or heap.
type laidTombstone struct {
	t tombstone
	laid
}

// tombstoneState is every tombstone the bot keeps, guarded by tombstonesMu,
// so that no step costs time in proportion to the chats it holds (blind B
// r4 #4):
//
//   - all: each tombstone with how it was laid, which buried reads;
//   - expiry: every tombstone, served and provisional, in the order laid,
//     which expire takes from the front;
//   - chats: each chat's served tombstones, in a heap by Telegram message
//     id with the lowest on top, the next its quotas drop: an older message
//     a later deletion named goes before a newer one still on its way;
//   - conns: each connection's chats, in a heap by how many tombstones each
//     holds with the fullest on top, and how many it holds in all; served,
//     the bot's in all;
//   - stale: the connections holding any that the bot no longer serves
//     (stopConnection), whose go first when the bot is at its cap;
//   - the provisional ones, queued oldest first, and how many there are.
type tombstoneState struct {
	all              map[tombstone]laid
	expiry           []laidTombstone
	chats            map[tombstoneChat]*tombstoneChatHeap
	conns            map[string]*tombstoneConn
	served           int
	stale            map[string]bool
	provisionalQueue []laidTombstone
	provisional      int
	lays             uint64
}

// tombstoneChatHeap is one chat's served tombstones: its entries by
// Telegram message id, the lowest first (container/heap), the live ones
// counted in n; at is its place in its connection's heap.
type tombstoneChatHeap struct {
	c       tombstoneChat
	entries []laidTombstone
	n       int
	at      int
}

func (h *tombstoneChatHeap) Len() int           { return len(h.entries) }
func (h *tombstoneChatHeap) Less(i, j int) bool { return h.entries[i].t.msgID < h.entries[j].t.msgID }
func (h *tombstoneChatHeap) Swap(i, j int)      { h.entries[i], h.entries[j] = h.entries[j], h.entries[i] }
func (h *tombstoneChatHeap) Push(x any)         { h.entries = append(h.entries, x.(laidTombstone)) }
func (h *tombstoneChatHeap) Pop() any {
	last := h.entries[len(h.entries)-1]
	h.entries = h.entries[:len(h.entries)-1]
	return last
}

// tombstoneConn is one connection's chats that hold served tombstones, the
// fullest first (container/heap), and how many those hold in all.
type tombstoneConn struct {
	chats []*tombstoneChatHeap
	n     int
}

func (h *tombstoneConn) Len() int           { return len(h.chats) }
func (h *tombstoneConn) Less(i, j int) bool { return h.chats[i].n > h.chats[j].n }
func (h *tombstoneConn) Swap(i, j int) {
	h.chats[i], h.chats[j] = h.chats[j], h.chats[i]
	h.chats[i].at, h.chats[j].at = i, j
}
func (h *tombstoneConn) Push(x any) {
	chat := x.(*tombstoneChatHeap)
	chat.at = len(h.chats)
	h.chats = append(h.chats, chat)
}
func (h *tombstoneConn) Pop() any {
	last := h.chats[len(h.chats)-1]
	h.chats = h.chats[:len(h.chats)-1]
	return last
}

// tombstonesLocked is the bot's tombstones, made on first use. The caller
// holds tombstonesMu.
func (b *Bot) tombstonesLocked() *tombstoneState {
	if b.tombstones == nil {
		b.tombstones = &tombstoneState{
			all:   make(map[tombstone]laid),
			chats: make(map[tombstoneChat]*tombstoneChatHeap),
			conns: make(map[string]*tombstoneConn),
			stale: make(map[string]bool),
		}
	}
	return b.tombstones
}

// buryMessages leaves a tombstone for each of the Telegram messages ids of
// conversation k's chat, of a connection the bot knows it serves, a
// provisional one laid before included; the connection is no stale one from
// then on. The expired ones go first; then the chat, the connection and the
// bot drop what is over their quotas and cap (see above).
func (b *Bot) buryMessages(k convKey, ids []int) {
	b.bury(k, ids, false)
}

// buryForRunningTurn is buryMessages for a conversation of a connection the
// bot no longer serves, whose running turn, which its disable stopped,
// still files what it sent (ruling R-a): the connection stays stale.
func (b *Bot) buryForRunningTurn(k convKey, ids []int) {
	b.bury(k, ids, true)
}

// bury is buryMessages for a connection stale or not.
func (b *Bot) bury(k convKey, ids []int, stale bool) {
	b.tombstonesMu.Lock()
	defer b.tombstonesMu.Unlock()
	s := b.tombstonesLocked()
	how := s.laying(b.clock.Now(), false)
	c := tombstoneChat{conn: k.businessConnectionID, chatID: k.chatID}
	for _, id := range sentOrder(ids) {
		t := tombstone{conn: c.conn, chatID: c.chatID, msgID: id}
		s.forget(t)
		s.add(t, how)
	}
	if stale {
		s.stale[c.conn] = true
	} else {
		delete(s.stale, c.conn)
	}
	for s.count(c) > tombstoneChatQuota && s.dropLowest(c) {
	}
	for conn := s.conns[c.conn]; conn != nil && conn.n > tombstoneQuota && s.dropLowest(s.fullestChat(c)); conn = s.conns[c.conn] {
	}
	for limit := b.tombstoneCap(); s.served > limit && s.dropForCap(c); {
	}
	s.compact(c)
}

// buryProvisionally leaves a provisional tombstone for each of the Telegram
// messages ids of conversation k's chat, of a connection the bot knows
// nothing of yet, and returns the laying, for unburyMessages to withdraw.
// One the connection already holds as its own stays so. The expired ones go
// first; then the pool drops its oldest while it holds more than
// provisionalTombstoneCap.
func (b *Bot) buryProvisionally(k convKey, ids []int) uint64 {
	b.tombstonesMu.Lock()
	defer b.tombstonesMu.Unlock()
	s := b.tombstonesLocked()
	how := s.laying(b.clock.Now(), true)
	for _, id := range sentOrder(ids) {
		t := tombstone{conn: k.businessConnectionID, chatID: k.chatID, msgID: id}
		if was, ok := s.all[t]; ok && !was.provisional {
			continue
		}
		s.forget(t)
		s.add(t, how)
	}
	for s.provisional > provisionalTombstoneCap && s.dropOldestProvisional() {
	}
	s.compactProvisional()
	return how.lay
}

// unburyMessages withdraws the provisional tombstones buryProvisionally laid
// in laying lay for the Telegram messages ids of conversation k's chat,
// those not laid again since: of a connection a lookup then found the bot
// does not serve, or could not look up.
func (b *Bot) unburyMessages(k convKey, ids []int, lay uint64) {
	b.tombstonesMu.Lock()
	defer b.tombstonesMu.Unlock()
	s := b.tombstonesLocked()
	for _, id := range ids {
		t := tombstone{conn: k.businessConnectionID, chatID: k.chatID, msgID: id}
		if was, ok := s.all[t]; ok && was.provisional && was.lay == lay {
			s.forget(t)
		}
	}
	s.compactProvisional()
}

// markTombstonesStale notes that the bot no longer serves Business
// connection id (stopConnection): its tombstones still count within the
// bot's cap, and are the first to go when it is reached
// (task-B-review-r4.md), until it lays some again as a connection the bot
// serves. One that holds none is not noted.
func (b *Bot) markTombstonesStale(id string) {
	b.tombstonesMu.Lock()
	defer b.tombstonesMu.Unlock()
	if s := b.tombstonesLocked(); s.conns[id] != nil {
		s.stale[id] = true
	}
}

// laying starts a laying of tombstones at now, provisional or not, once
// the expired ones are gone, and returns how its tombstones are laid.
func (s *tombstoneState) laying(now time.Time, provisional bool) laid {
	s.expire(now)
	s.lays++
	return laid{at: now, lay: s.lays, provisional: provisional}
}

// sentOrder is ids from the oldest message to the newest, as they were sent
// (Telegram's message ids grow in a chat).
func sentOrder(ids []int) []int {
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	return sorted
}

// add lays tombstone t as how says: in the expiry queue, and in its pool,
// or in its chat's heap and its connection's.
func (s *tombstoneState) add(t tombstone, how laid) {
	s.all[t] = how
	e := laidTombstone{t, how}
	s.expiry = append(s.expiry, e)
	if how.provisional {
		s.provisionalQueue = append(s.provisionalQueue, e)
		s.provisional++
		return
	}
	c := t.chat()
	conn := s.conns[c.conn]
	if conn == nil {
		conn = &tombstoneConn{}
		s.conns[c.conn] = conn
	}
	chat := s.chats[c]
	if chat == nil {
		chat = &tombstoneChatHeap{c: c}
		s.chats[c] = chat
		heap.Push(conn, chat)
	}
	heap.Push(chat, e)
	chat.n++
	conn.n++
	s.served++
	heap.Fix(conn, chat.at)
}

// forget takes tombstone t, if s holds it, out of s and its counts; its
// entries are stale from then on.
func (s *tombstoneState) forget(t tombstone) {
	was, ok := s.all[t]
	if !ok {
		return
	}
	delete(s.all, t)
	if was.provisional {
		s.provisional--
		return
	}
	c := t.chat()
	chat, conn := s.chats[c], s.conns[c.conn]
	chat.n--
	conn.n--
	s.served--
	if chat.n == 0 {
		heap.Remove(conn, chat.at)
		delete(s.chats, c)
	} else {
		heap.Fix(conn, chat.at)
	}
	if conn.n == 0 {
		delete(s.conns, c.conn)
		delete(s.stale, c.conn)
	}
}

// live reports whether e is the tombstone as s holds it: not laid again
// since, nor withdrawn or dropped.
func (s *tombstoneState) live(e laidTombstone) bool {
	was, ok := s.all[e.t]
	return ok && was == e.laid
}

// count is how many served tombstones chat c holds.
func (s *tombstoneState) count(c tombstoneChat) int {
	if chat := s.chats[c]; chat != nil {
		return chat.n
	}
	return 0
}

// dropLowest drops the tombstone of chat c with the lowest Telegram message
// id, and the stale entries popped before it, and reports whether there was
// one.
func (s *tombstoneState) dropLowest(c tombstoneChat) bool {
	chat := s.chats[c]
	for chat != nil && chat.Len() > 0 {
		if lowest := heap.Pop(chat).(laidTombstone); s.live(lowest) {
			s.forget(lowest.t)
			return true
		}
	}
	return false
}

// dropOldestProvisional drops the oldest provisional tombstone, and the
// stale entries queued before it, and reports whether there was one.
func (s *tombstoneState) dropOldestProvisional() bool {
	for len(s.provisionalQueue) > 0 {
		oldest := s.provisionalQueue[0]
		s.provisionalQueue = s.provisionalQueue[1:]
		if s.live(oldest) {
			s.forget(oldest.t)
			return true
		}
	}
	return false
}

// fullestChat is the chat of c's connection that holds the most
// tombstones, c itself among those that hold as many.
func (s *tombstoneState) fullestChat(c tombstoneChat) tombstoneChat {
	conn := s.conns[c.conn]
	if conn == nil || conn.Len() == 0 || s.count(c) >= conn.chats[0].n {
		return c
	}
	return conn.chats[0].c
}

// dropForCap drops one tombstone for the bot's cap, laid in chat c: the
// lowest of the fullest chat of a stale connection, if one holds any; else
// the lowest of the fullest chat of c's own connection, never another
// served connection's (S2). It reports whether it dropped one.
func (s *tombstoneState) dropForCap(c tombstoneChat) bool {
	for conn := range s.stale {
		if h := s.conns[conn]; conn != c.conn && h != nil && h.Len() > 0 && s.dropLowest(h.chats[0].c) {
			return true
		}
	}
	return s.dropLowest(s.fullestChat(c))
}

// expire drops every tombstone laid tombstoneTTL or longer before now, from
// the front of the expiry queue, with the stale entries queued before the
// first one kept.
func (s *tombstoneState) expire(now time.Time) {
	for len(s.expiry) > 0 {
		if e := s.expiry[0]; s.live(e) {
			if now.Sub(e.at) < tombstoneTTL {
				break
			}
			s.forget(e.t)
		}
		s.expiry = s.expiry[1:]
	}
	if len(s.expiry) > 2*len(s.all)+tombstoneChatQuota {
		s.expiry = slices.DeleteFunc(s.expiry, func(e laidTombstone) bool { return !s.live(e) })
	}
}

// compact rebuilds chat c's heap without its stale entries once they
// outnumber its tombstones, so laying the same messages again and again
// does not grow it without bound.
func (s *tombstoneState) compact(c tombstoneChat) {
	if chat := s.chats[c]; chat != nil && chat.Len() > 2*chat.n+tombstoneChatQuota {
		chat.entries = slices.DeleteFunc(chat.entries, func(e laidTombstone) bool { return !s.live(e) })
		heap.Init(chat)
	}
}

// compactProvisional is compact for the provisional pool, whose entries go
// stale as lookups withdraw or keep them.
func (s *tombstoneState) compactProvisional() {
	if len(s.provisionalQueue) > 2*s.provisional+provisionalTombstoneCap {
		s.provisionalQueue = slices.DeleteFunc(s.provisionalQueue, func(e laidTombstone) bool { return !s.live(e) })
	}
}

// buriedOf is the Telegram messages row stands for that a deletion left a
// tombstone for, or nil.
func (b *Bot) buriedOf(row Message) map[int]bool {
	var gone map[int]bool
	for _, id := range append([]int{row.TelegramMessageID}, row.TelegramMessageIDs...) {
		if b.buried(row.conv(), id) {
			if gone == nil {
				gone = make(map[int]bool)
			}
			gone[id] = true
		}
	}
	return gone
}

// discardIfDeleted applies the deletions handled before row was stored, or
// before it recorded a message it stands for: its row, or the photos of it
// deleted, go as if the deletion had found them (D4). It reports whether
// the whole row went, and returns what is left of it otherwise.
func (b *Bot) discardIfDeleted(row Message) (Message, bool) {
	return b.discardIfDeletedAsRead(row, nil)
}

// discardIfDeletedAsRead is discardIfDeleted onto row as read, stored its
// JSON columns as read (readStored), for its trim's first compare.
func (b *Bot) discardIfDeletedAsRead(row Message, stored map[uint]storedJSON) (Message, bool) {
	gone := b.buriedOf(row)
	if len(gone) == 0 {
		return row, false
	}
	InfoLogger.Printf("[%s] message row %d in chat %v was deleted before it was stored", b.config.ID, row.ID, row.conv())
	cut, _, whole := cutRow(row, gone)
	// A row of the bot's: every message it went out as, those its tombstones
	// name too, is the bot's own from before it goes. The deletion that laid
	// them may read its rows only once this one is gone, and find nothing
	// of what it deleted (R3-1).
	b.noteOwnTaken([]Message{row}, nil)
	b.applyDeletion(context.Background(), row.conv(), gone, []Message{row}, stored)
	return cut, whole
}

// buried reports whether a deletion left a tombstone for Telegram message id
// of conversation k's chat that has not expired, a provisional one
// included. id 0 is no message.
func (b *Bot) buried(k convKey, id int) bool {
	if id == 0 {
		return false
	}
	b.tombstonesMu.Lock()
	defer b.tombstonesMu.Unlock()
	was, ok := b.tombstonesLocked().all[tombstone{conn: k.businessConnectionID, chatID: k.chatID, msgID: id}]
	return ok && b.clock.Now().Sub(was.at) < tombstoneTTL
}
