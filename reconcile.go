package main

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// The reconcile (B1-4) finds the Files API uploads of the bot's that no row
// records: those an upload stored at Anthropic after the bot gave up on it
// (it timed out, or the process stopped while it was in flight), whose id
// the bot never learned. Each run first drops the journal entries past
// their life (dropStaleJournal), then lists the Files API, newest first, a
// bounded number of pages, going on where the last run stopped, and deletes
// each file that is
//
//   - named, exactly, by an open entry of the bot's upload journal
//     (UploadJournal, user decision D10): an upload its own database
//     started and never learned the outcome of, its name its own by its
//     nonce (formatUploadFilename), so a copy of the database, or a
//     restored backup, never takes another's newer uploads, and a held
//     twin never takes an orphan's entry; an upload made before the
//     journal existed is never taken;
//   - named with this install's and this bot's upload prefix,
//     tg-<install>-<bot id>- (formatUploadFilename): several bots, other
//     installs of the bot with databases of their own (whose bots are
//     numbered alike), or other software may share the API key, and see
//     each other's files (the workspace is the Files API's boundary); a
//     file named before installs had a marker is never taken (ruling R-g);
//   - older than reconcileGrace, so an upload still in flight, whose id is
//     on its way to its row, is never taken: measured by the earliest of
//     the host's clock, the Files API's own time (its answer's Date) and
//     Telegram's time (earlierNow), as any decision that deletes is (the
//     clock rule), so a host clock running fast cuts the grace short never
//     (blind H-B1 #7), with a Date or without one (scoped H-B1 r4 F2,
//     blind r4 #2); a run while Telegram's time is not known lists no page
//     and deletes nothing (logged once; scoped H-B1 r5b F-E), as the host's
//     clock and a Date wrong the same way would take an upload in flight
//     (blind r5's check), and the next goes on from the same page: the
//     Date only ever lowers the time;
//   - held by no row of the chat its name carries, the only rows that can
//     hold it (any bot's, any connection's, deleted or not: a kept row's,
//     an aside row's, a row a /clear deleted softly), and named by no
//     pending cleanup (FileCleanup), matched by the file id stored
//     (unrecordedUploads); a name that carries no chat is never taken. As
//     an upload recorded on its row closes its entry, a journaled one is
//     held by no row in all but a failure's case: this look-up is the
//     second check, not the one deletion rests on (blind H-B1 r2 #8).
//
// A delete that fails is recorded for the cleanup job, as any other. A
// journaled file found held, deleted, or so recorded is handled: the one
// entry it was given closes (journaledUploads, closeJournalEntries), and
// any others with its name (only names without a nonce are shared by
// several entries) stay open, as do those of the files of a page the
// delete bound or a 429 cut short. A failure to list or to read the rows
// ends the run, deleting nothing more, and so does the Files API's rate
// limit (a 429): the next run goes on from the same page.
const (
	reconcileInterval = time.Hour
	reconcileGrace    = time.Hour
	reconcilePageSize = 100
	reconcilePages    = 10
	reconcileDeletes  = 50
)

// reconcileUploads is one run of the reconcile: at most reconcilePages
// pages of reconcilePageSize files listed, and reconcileDeletes deletes
// tried, whether they go through or fail (scoped H-B1 M2), each call paced
// (paceFilesCall) and bounded by filesCallTimeout. It returns how many
// files it deleted.
func (b *Bot) reconcileUploads(ctx context.Context) (deleted int) {
	b.dropStaleJournal()
	if _, known := b.reconcileNow(); !known {
		return 0 // and lists nothing (scoped H-B1 r5b F-E): the next run starts at the page this one would have
	}
	tried := 0
	prefix := uploadPrefix(b.install, b.botID)
	for range reconcilePages {
		page := b.reconcilePage
		files, next, served, err := b.listFiles(ctx, page)
		if err != nil {
			if ctx.Err() == nil {
				ErrorLogger.Printf("[%s] reconcile: listing the Files API: %s", b.config.ID, loggedError(err))
			}
			if !limited(err) {
				b.reconcilePage = "" // a cursor that failed is not tried again
			}
			return deleted
		}
		// Its !known is a guard the run's first check leaves unreachable
		// (scoped hc2h S4): Telegram's time, once known, stays known
		// (serverTime.at).
		now, known := b.reconcileNow()
		if !known {
			return deleted // this page again next run
		}
		if !served.IsZero() && served.Before(now) {
			now = served // the host's clock, or Telegram's time, is fast
		}
		before := now.Add(-reconcileGrace)
		var named []listedUpload
		for _, f := range files {
			chat, ok := uploadChat(f.Filename, prefix)
			if ok && !f.CreatedAt.IsZero() && f.CreatedAt.Before(before) {
				named = append(named, listedUpload{id: f.ID, name: f.Filename, chat: chat, created: f.CreatedAt})
			}
		}
		candidates, err := b.journaledUploads(named)
		if err != nil {
			ErrorLogger.Printf("[%s] reconcile: reading the upload journal: %v", b.config.ID, err)
			return deleted
		}
		orphans, err := b.unrecordedUploads(candidates)
		if err != nil {
			ErrorLogger.Printf("[%s] reconcile: reading which uploads rows hold: %v", b.config.ID, err)
			return deleted
		}
		b.closeJournalEntries(heldEntries(candidates, orphans)) // found held: their entries are done with
		for _, orphan := range orphans {
			if tried == reconcileDeletes {
				return deleted // this page again next run: what is left of it
			}
			if b.paceFilesCall(ctx) != nil {
				return deleted
			}
			tried++
			call, cancel := context.WithTimeout(ctx, filesCallTimeout)
			err := b.deleteFileFromAnthropic(call, orphan.id)
			cancel()
			if err != nil {
				ErrorLogger.Printf("[%s] reconcile: deleting unrecorded upload %s failed, to be retried: %s", b.config.ID, orphan.id, loggedError(err))
				if b.recordCleanups([]FileCleanup{b.retryLater(orphan.id, 0, false)}) == nil { // logged; a later run lists it again
					b.closeJournalEntries([]uint{orphan.entry})
				}
				if limited(err) {
					return deleted // the Files API's rate limit: the rest of this page waits for the next run
				}
				continue
			}
			InfoLogger.Printf("[%s] reconcile: deleted upload %s, which no message holds", b.config.ID, orphan.id)
			b.closeJournalEntries([]uint{orphan.entry})
			deleted++
		}
		b.reconcilePage = next
		if next == "" {
			return deleted // the whole list is done: the next run starts over
		}
	}
	return deleted
}

// reconcileNow is the time a run of the reconcile ages the uploads it lists
// by (earlierNow), and whether Telegram has told one: until it has, the run
// deletes nothing, and logs that once.
func (b *Bot) reconcileNow() (now time.Time, known bool) {
	now, known = b.earlierNow()
	if !known && b.reconcileWaitLogged.CompareAndSwap(false, true) {
		InfoLogger.Printf("[%s] reconcile: no time to check its uploads' age by (Telegram has sent no time yet): it deletes nothing until it does", b.config.ID)
	}
	return now, known
}

// errNoFileList is a Files API list answered with no list: a JSON null.
var errNoFileList = errors.New("the Files API answered no list")

// listFiles lists one page of the Files API, from page ("" for the
// newest), and returns its files, the next page's cursor ("" for none), and
// the time the answer was served at (its Date; zero when it has none).
func (b *Bot) listFiles(ctx context.Context, page string) (files []anthropic.FileMetadata, next string, served time.Time, err error) {
	if err := b.paceFilesCall(ctx); err != nil {
		return nil, "", time.Time{}, err
	}
	call, cancel := context.WithTimeout(ctx, filesCallTimeout)
	defer cancel()
	params := anthropic.FileListParams{Limit: anthropic.Int(reconcilePageSize)}
	if page != "" {
		params.Page = anthropic.String(page)
	}
	var answer *http.Response
	res, err := b.anthropicClient.Files.List(call, params, option.WithResponseInto(&answer))
	if err != nil {
		return nil, "", time.Time{}, err
	}
	if res == nil { // a JSON null (blind H-B1 #9)
		return nil, "", time.Time{}, errNoFileList
	}
	if answer != nil {
		served, _ = http.ParseTime(answer.Header.Get("Date"))
	}
	return res.Data, res.NextPage, served, nil
}

// listedUpload is a listed Files API file of this bot's: its id, its name,
// the chat its name carries (uploadChat), when the Files API created it,
// and the journal entry it was given (journaledUploads; 0 for none).
type listedUpload struct {
	id, name string
	chat     int64
	created  time.Time
	entry    uint
}

// heldEntries is the journal entries of those of uploads not among
// orphans: found held.
func heldEntries(uploads, orphans []listedUpload) []uint {
	var entries []uint
	for _, u := range uploads {
		if !slices.ContainsFunc(orphans, func(o listedUpload) bool { return o.id == u.id }) {
			entries = append(entries, u.entry)
		}
	}
	return entries
}

// uploadChat is the chat a file named name carries, when name is one of an
// upload of the bot's whose names start with prefix (uploadPrefix), in
// either form formatUploadFilename has made: <prefix><chat>-<message>-
// <nonce>.<ext> (isUploadNonce), or, from round 2 to round 4 of H-B1,
// <prefix><chat>-<message>.<ext>; the chat an integer (a group's is
// negative), the message one of 0 or more. A name of the older form never
// reads as the newer (its chat would have to be <chat>-<message>), nor one
// of the newer as the older (its chat would hold a dash past its first
// character). ok is false for any other name.
func uploadChat(name, prefix string) (chat int64, ok bool) {
	rest, found := strings.CutPrefix(name, prefix)
	if !found {
		return 0, false
	}
	dot := strings.LastIndexByte(rest, '.')
	if dot < 0 {
		return 0, false
	}
	rest = rest[:dot]
	if dash := strings.LastIndexByte(rest, '-'); dash > 0 && isUploadNonce(rest[dash+1:]) {
		if chat, ok := labelChat(rest[:dash]); ok {
			return chat, true
		}
	}
	return labelChat(rest)
}

// labelChat is the chat of label, an upload name's <chat>-<message>
// (uploadChat).
func labelChat(label string) (chat int64, ok bool) {
	dash := strings.LastIndexByte(label, '-')
	if dash <= 0 {
		return 0, false
	}
	message, err := strconv.Atoi(label[dash+1:])
	if err != nil || message < 0 {
		return 0, false
	}
	chat, err = strconv.ParseInt(label[:dash], 10, 64)
	return chat, err == nil
}

// heldUploadsQuery reads which of the uploads named (its second argument) a
// row of the chats named (its first) holds: any bot's row, any connection's,
// deleted or not, aside or kept. It reads the partial index of the uploads
// of the rows that hold any, by chat (idx_messages_uploads), alone: a
// page's lookup reads those chats' uploads, never every row (scoped H-B1
// M3, blind #6). A row's uploads that are not a JSON array are read as none
// (rowUploadsJSON), so such a row fails no page.
const heldUploadsQuery = `SELECT DISTINCT held.value FROM messages, json_each(` + rowUploadsJSON + `) AS held
	WHERE messages.chat_id IN ? AND messages.image_file_ids IS NOT NULL AND held.value IN ?`

// unrecordedUploads is those of uploads that no row holds and no pending
// cleanup names, read deletionChunk at a time. An upload is held only by a
// row of the chat its name carries: the bot names it for the row's chat as
// it uploads it (uploadPhotoFromItem), records it on that row only, and no
// row ever moves to another chat. So reading the rows of those chats, every
// one (any bot's, any Business connection's or none, deleted or not), reads
// every row that can hold one, by the file id it stores: the chat in a name
// is no key on its own, as a private chat and the Business chats with the
// same customer share a chat ID. Every column that stores a Files API id is
// read: today the rows' uploads (image_file_ids).
func (b *Bot) unrecordedUploads(uploads []listedUpload) ([]listedUpload, error) {
	return filterUploads(uploads, false, func(u listedUpload) string { return u.id }, func(chunk []listedUpload, ids []string) ([]string, error) {
		var chats []int64
		for _, u := range chunk {
			if !slices.Contains(chats, u.chat) {
				chats = append(chats, u.chat)
			}
		}
		var held, queued []string
		if err := b.db.Raw(heldUploadsQuery, chats, ids).Scan(&held).Error; err != nil {
			return nil, err
		}
		if err := b.db.Model(&FileCleanup{}).Where("file_id IN ?", ids).Distinct().Pluck("file_id", &queued).Error; err != nil {
			return nil, err
		}
		return append(held, queued...), nil
	})
}

// filterUploads is those of uploads whose key (keyOf) the database names,
// when named is set, or names not, otherwise: find reads, deletionChunk
// uploads at a time, which of a chunk's keys it names.
func filterUploads(uploads []listedUpload, named bool, keyOf func(listedUpload) string,
	find func(chunk []listedUpload, keys []string) ([]string, error)) ([]listedUpload, error) {
	found := make(map[string]bool)
	for chunk := range slices.Chunk(uploads, deletionChunk) {
		keys := make([]string, 0, len(chunk))
		for _, u := range chunk {
			keys = append(keys, keyOf(u))
		}
		names, err := find(chunk, keys)
		if err != nil {
			return nil, err
		}
		for _, key := range names {
			found[key] = true
		}
	}
	return slices.DeleteFunc(slices.Clone(uploads), func(u listedUpload) bool { return found[keyOf(u)] != named }), nil
}
