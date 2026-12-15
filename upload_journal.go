package main

import (
	"fmt"
	"slices"
	"time"
)

// UploadJournal is an upload of a bot's to the Files API whose outcome the
// bot may never learn (user decision D10): an entry is committed before the
// upload's request is sent (openJournal), and removed once its outcome is
// known (closeJournal): its file ID recorded on its row, or deleted by a
// compensation, or that delete handed to the cleanup job; or at once, with
// no upload made, when what it was for was taken, or given up, while the
// entry was written (for example, a clear or a deletion took its item, its
// Business connection was disabled, or a photo's album failed:
// uploadItemImage's live, HC2-60), or when the Files API refused the
// upload outright and stored nothing (uploadAnswer.refused, HC2-76). An
// entry so removed at once whose removal fails (closeJournalEntries logs
// it) stays until its life ends, when dropStaleJournal drops it: no file
// bears its name for the reconcile to find. An upload that timed out,
// failed otherwise (each of uploadItemImage's attempts is an upload of its
// own, with an entry of its own), or was in flight when the process
// stopped, keeps its entry.
// The reconcile deletes a listed file only while an open entry of its bot's
// names it (reconcileUploads), so it never takes an upload its own database
// did not start: a copy of the database's, or a restored backup's, new
// uploads are not in its journal (scoped H-B1 r2 F7). Uploads made before
// the journal existed, and those of entries a restored backup lacks, are
// never reconciled (the user's accepted trade-off): the expiry backstop
// (uploadExpiry) is what deletes those, where retention allows one.
//
// An entry holds the upload's name, which carries the chat and message
// it was for and the upload's own nonce (formatUploadFilename), so none
// outlives the upload it was made for: DropAfter is when it goes, MadeAt
// plus the journalLife of its bot as it was made, as long as that upload
// can exist, whatever retention its bot runs at or is swept at later
// (blind H-B1 r5 #2); an entry made before entries held one (nil) goes at
// uploadJournalLife (dropStaleJournal). Only the open entry's bot's
// openJournal writes it. The reconcile matches an entry with a listed file
// by its name alone (journaledUploads): its MadeAt and DropAfter only age
// it, for the stale drop and the privacy bound. A Telegram time lagging,
// or forged behind, as it is made dates it early, so it is dropped early:
// its upload, if one came of it, leaks, and nothing is deleted.
type UploadJournal struct {
	ID        uint       `gorm:"primaryKey"`
	BotID     uint       `gorm:"not null;index:idx_upload_journals_name,priority:1"`
	Name      string     `gorm:"not null;index:idx_upload_journals_name,priority:2"`
	MadeAt    time.Time  `gorm:"not null;index"`
	DropAfter *time.Time `gorm:"index"`
}

// uploadJournalLife is how long a journal entry lasts at most: an upload
// that never reached the Files API, or whose file the reconcile has not
// come to in that time, is forgotten then. Thirty days is past any
// reconcile backlog a bot's listing makes (a thousand files an hour).
const uploadJournalLife = 30 * 24 * time.Hour

// journalLife is how long an entry of the bot's journal made now lasts
// (UploadJournal.DropAfter): as long as the upload it is made for can
// exist (uploadExpiry, retention_days + 1 days while retention_days is 1
// to 89), uploadJournalLife at most. An open entry holds a chat's ID (a
// customer's Telegram ID in a private or Business chat) and a message's,
// so, while retention_days is 1 to 29, it never outlives the messages it
// was for by more than a day (blind H-B1 r3 #5).
func (b *Bot) journalLife() time.Duration {
	if expiry, ok := b.uploadExpiry(); ok && expiry < uploadJournalLife {
		return expiry
	}
	return uploadJournalLife
}

// openJournal commits a journal entry for an upload of the bot's named
// name, before its request is sent, and returns its ID. An upload whose
// entry cannot be committed is not made. It is made at Telegram's time
// when known (telegramNow): a host clock running fast would date it ahead,
// and it would outlive its bound (scoped H-B1 r3 F3). It is dropped after
// its journalLife from then, as its upload expires (DropAfter).
func (b *Bot) openJournal(name string) (uint, error) {
	made := b.telegramNow()
	dropAfter := wallUTC(made.Add(b.journalLife()))
	entry := UploadJournal{BotID: b.botID, Name: name, MadeAt: wallUTC(made), DropAfter: &dropAfter}
	if err := b.db.Create(&entry).Error; err != nil {
		return 0, fmt.Errorf("journaling the upload: %w", err)
	}
	return entry.ID, nil
}

// uploadLanded records that the upload of journal entry entry came back
// as fileID: its entry closes once its outcome is known (closeJournal).
func (b *Bot) uploadLanded(fileID string, entry uint) {
	b.journalMu.Lock()
	defer b.journalMu.Unlock()
	if b.journal == nil {
		b.journal = make(map[string]uint)
	}
	b.journal[fileID] = entry
}

// closeJournal removes the journal entries of the uploads fileIDs, whose
// outcome is known; those it holds none of (recorded already, or made by
// none of its uploads) it skips. An entry the database keeps on a failure
// is the reconcile's: it closes it once it finds the file held, or deletes
// it (logged).
func (b *Bot) closeJournal(fileIDs []string) {
	b.closeJournalEntries(b.takeJournal(fileIDs))
}

// takeJournal takes the journal entries of the uploads fileIDs out of the
// bot's memory of them (uploadLanded), and returns those it held: once an
// upload's outcome is known, or all that could be done about it was
// (compensatingDelete), the bot keeps no entry of it (blind H-B1 r3 #2).
func (b *Bot) takeJournal(fileIDs []string) []uint {
	b.journalMu.Lock()
	defer b.journalMu.Unlock()
	var entries []uint
	for _, fid := range fileIDs {
		if entry, ok := b.journal[fid]; ok {
			entries = append(entries, entry)
			delete(b.journal, fid)
		}
	}
	return entries
}

// closeJournalEntries removes the bot's journal entries entries.
func (b *Bot) closeJournalEntries(entries []uint) {
	if len(entries) == 0 {
		return
	}
	if err := b.db.Where("bot_id = ? AND id IN ?", b.botID, entries).Delete(&UploadJournal{}).Error; err != nil {
		ErrorLogger.Printf("[%s] closing %d upload journal entry(ies): %v", b.config.ID, len(entries), err)
		return
	}
	b.markErased() // their names, a chat and a message each, are in the log
}

// journaledUploads is those of uploads an open journal entry of the bot's
// names exactly, each with that entry (listedUpload.entry): of the open
// entries with its name, the oldest that no other of uploads was given, the
// oldest uploads choosing first. A name carries its upload's nonce
// (formatUploadFilename), so an entry names one upload only: a held twin
// of an orphan (Telegram delivering its message again), or a copy of the
// database's upload of the same message, has a name of its own (blind H-B1
// r4 #1, #3). Only names from before the nonce, or that an earlier
// version's SDK sent again (HC2-76: copies of one upload under its one
// entry), can be shared, by several uploads (and, before the nonce,
// entries), and none of those entries outlives uploadJournalLife. The
// entries are read deletionChunk names at a time.
func (b *Bot) journaledUploads(uploads []listedUpload) ([]listedUpload, error) {
	var names []string
	for _, u := range uploads {
		if !slices.Contains(names, u.name) {
			names = append(names, u.name)
		}
	}
	var open []UploadJournal
	for chunk := range slices.Chunk(names, deletionChunk) {
		var found []UploadJournal
		if err := b.db.Where("bot_id = ? AND name IN ?", b.botID, chunk).Find(&found).Error; err != nil {
			return nil, err
		}
		open = append(open, found...)
	}
	slices.SortFunc(open, func(x, y UploadJournal) int { return x.MadeAt.Compare(y.MadeAt) })
	oldestFirst := slices.SortedStableFunc(slices.Values(uploads), func(x, y listedUpload) int { return x.created.Compare(y.created) })
	given := make(map[string]uint, len(uploads)) // by upload id
	taken := make(map[uint]bool, len(open))
	for _, u := range oldestFirst {
		at := slices.IndexFunc(open, func(e UploadJournal) bool { return !taken[e.ID] && e.Name == u.name })
		if at >= 0 {
			taken[open[at].ID], given[u.id] = true, open[at].ID
		}
	}
	var journaled []listedUpload
	for _, u := range uploads {
		if entry, ok := given[u.id]; ok {
			u.entry = entry
			journaled = append(journaled, u)
		}
	}
	return journaled, nil
}

// dropStaleJournal removes every journal entry, any bot's (one this
// process runs or not), past its DropAfter, and every one older than
// uploadJournalLife (those made before entries held a DropAfter: the plain
// rule), by the earlier of the bot's clock and Telegram's time
// (earlierNow), and only once Telegram's time is known: neither a host
// clock jumped forward nor a Telegram time forged ahead drops a fresh one.
// A host clock behind keeps them longer, by as much as it is behind. more
// reports, and journalLeft records, that a drop stopped at its run's bound:
// the maintenance loop runs it again at the catch-up pace, until the
// backlog is drained (scoped H-B1 r4 F8).
func (b *Bot) dropStaleJournal() (more bool) {
	defer func() { b.journalLeft.Store(more) }()
	now, known := b.earlierNow()
	if !known {
		return false
	}
	more = b.dropJournalWhere("past their upload's life", "drop_after < ?", wallUTC(now))
	more = b.dropJournalWhere(fmt.Sprintf("older than %d days", int(uploadJournalLife/(24*time.Hour))), "made_at < ?",
		wallUTC(now.Add(-uploadJournalLife))) || more
	return more
}

// dropJournalWhere removes the journal entries, any bot's, that stale
// (a condition on one column, through its index) holds of at, chunkRows a
// statement and chunkRowsPerRun a run (inChunks); which says what they are,
// for the log. more reports that it stopped at the run's bound.
func (b *Bot) dropJournalWhere(which, stale string, at time.Time) (more bool) {
	dropped, more, err := inChunks(func() ([]uint, error) {
		var ids []uint
		err := b.db.Model(&UploadJournal{}).Where(stale, at).Limit(chunkRows).Pluck("id", &ids).Error
		return ids, err
	}, func(ids []uint) error {
		return b.db.Where("id IN ?", ids).Delete(&UploadJournal{}).Error
	})
	if dropped > 0 {
		b.markErased()
		InfoLogger.Printf("[%s] reconcile: %d upload journal entry(ies) %s dropped: their uploads are no longer reconciled",
			b.config.ID, dropped, which)
	}
	if err != nil {
		ErrorLogger.Printf("[%s] reconcile: dropping the upload journal entries %s: %v", b.config.ID, which, err)
	}
	return more
}
