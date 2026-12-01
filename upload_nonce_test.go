package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// J4 (blind H-B1 r4 #1a, #1b, #3; scoped r4 F6 and concern 1): each upload
// is named with a random nonce of its own, tg-<install>-<bot>-<chat>-
// <message>-<nonce>.<ext>, its journal entry holding that whole name, and
// the reconcile matches a listed file with an open entry by exactly its
// name: no time window. Two uploads of one photo (Telegram delivering its
// message again, a copy of the database handling it too) are named apart,
// so neither ever takes the other's entry, and an entry dated off by a
// lagging Telegram time still finds its upload. Names without a nonce
// (rounds 2 to 4) still reconcile, by their exact name too.

// nonced names a file as this bot names an upload with nonce.
func nonced(b *Bot, chatID int64, msgID int, nonce string) string {
	return fmt.Sprintf("%s%d-%d-%s.jpg", uploadPrefix(b.install, b.botID), chatID, msgID, nonce)
}

// preNonce names a file as this bot named an upload from round 2 to round
// 4 of H-B1, with no nonce.
func preNonce(b *Bot, chatID int64, msgID int) string {
	return fmt.Sprintf("%s%d-%d.jpg", uploadPrefix(b.install, b.botID), chatID, msgID)
}

// uploadedNames is the names of the files files holds, oldest first.
func uploadedNames(files *filesListing) []string {
	files.mu.Lock()
	defer files.mu.Unlock()
	var names []string
	for i := len(files.files) - 1; i >= 0; i-- {
		names = append(names, files.files[i].name)
	}
	return names
}

// Each upload is named with a nonce of its own, so two uploads of one photo
// (its message delivered again) have two names, each journaled whole; the
// name keeps the install's and the bot's prefix, and still carries its
// chat.
func TestUploads_EachUploadIsNamedWithANonceOfItsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b := reconcileBot(t, files)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	row := arrivalRow(t, b, "")

	for range 2 {
		_, err := b.uploadPhotoFromItem(context.Background(), photoItem(71), row)
		require.NoError(t, err)
	}

	names := uploadedNames(files)
	require.Len(t, names, 2)
	assert.NotEqual(t, names[0], names[1], "two uploads of one photo are named apart")
	stem := fmt.Sprintf("%s%d-71-", uploadPrefix(b.install, b.botID), customer.ID)
	for _, name := range names {
		require.True(t, strings.HasPrefix(name, stem), name)
		nonce := strings.TrimSuffix(strings.TrimPrefix(name, stem), ".jpg")
		assert.True(t, isHex16(nonce), "a nonce of 16 hex digits: %q", nonce)
		chat, ok := uploadChat(name, uploadPrefix(b.install, b.botID))
		assert.True(t, ok, name)
		assert.Equal(t, customer.ID, chat)
	}
	assert.ElementsMatch(t, names, journalNames(t, b), "each entry holds its upload's whole name")
}

// isHex16 reports whether s is 16 lowercase hex digits.
func isHex16(s string) bool {
	if len(s) != 16 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// Blind r4 P1 (TestProbeR4_ShowsAHeldOlderTwinTakesTheOrphansEntry)
// inverted: the first delivery's upload, recorded on its row (its entry
// closed then), and the redelivery's, which landed two minutes later and
// was never recorded, are named apart: the held twin takes no entry, and
// the orphan, on its own entry, is deleted.
func TestJournal_AHeldOlderTwinLeavesTheOrphanItsEntry(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b := reconcileBot(t, files)
	_ = captureInfo(t)
	now := b.clock.Now()
	first, second := nonced(b, customer.ID, 5, "00000000000000a1"), nonced(b, customer.ID, 5, "00000000000000b2")
	holdUpload(t, b, chatKey(customer.ID), "the photo, recorded", "file_first_held")
	files.add("file_first_held", first, 2*time.Hour, now)
	files.add("file_second_orphan", second, 2*time.Hour-2*time.Minute, now)
	journaled(t, b, 2*time.Hour-2*time.Minute+30*time.Second, second) // the redelivery's own entry, 30s before its file

	b.reconcileUploads(context.Background())

	assert.Equal(t, []string{"file_second_orphan"}, files.deletes(), "the orphan twin is deleted, the held one kept")
	assert.Empty(t, journalNames(t, b), "its entry closed by its own file")
}

// Blind r4 P2 (TestProbeR4_ShowsACopysEntryTakesTheOriginalsRecordedTwin)
// inverted: a copy of the database (same install, same bot ID) and the
// original both upload the same Telegram message; the original records its
// upload, the copy's never comes back. Their names differ by their nonces,
// so the copy's reconcile deletes its own orphan only, never the
// original's live upload.
func TestJournal_ACopysUploadOfTheSameMessageNeverTakesTheOriginals(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	original := reconcileBot(t, files)
	cp := reconcileBot(t, files)
	cp.install = original.install // a copy of the original's database
	_ = captureInfo(t)
	for _, b := range []*Bot{original, cp} {
		serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	}
	files.uploadedAt = original.clock.Now()
	row := arrivalRow(t, original, "")
	live, err := original.uploadPhotoFromItem(context.Background(), photoItem(1), row)
	require.NoError(t, err)
	_, recorded, err := original.recordMedia(row, mediaRecord{images: []string{live}})
	require.NoError(t, err)
	require.True(t, recorded, "the original records its upload, closing its entry")
	orphan, err := cp.uploadPhotoFromItem(context.Background(), photoItem(1), arrivalRow(t, cp, "")) // the copy's, its answer lost
	require.NoError(t, err)
	names := uploadedNames(files)
	require.Len(t, names, 2)
	require.NotEqual(t, names[0], names[1], "the same message, named apart")
	advance(cp, 2*time.Hour)
	files.mu.Lock()
	files.date = cp.clock.Now()
	files.mu.Unlock()

	assert.Equal(t, 1, cp.reconcileUploads(context.Background()))

	assert.Equal(t, []string{orphan}, files.deletes(), "the copy deletes its own orphan, never the original's live upload")
	assert.Empty(t, journalNames(t, cp))
}

// Blind r4 P5 (TestProbeR4_ShowsALaggingTelegramTimeDatesTheEntryOutOf-
// ItsWindow) and scoped r4 F6 (TestRV4_ShowsAnEntryMadeOnALaggingTelegram-
// TimeLeavesItsOrphan) inverted: an entry made while Telegram's time lagged
// (a 30-minute suspend; 10 minutes) is dated well before its upload's file,
// and still finds it, by its exact name: the orphan is reconciled. So for a
// name of either form.
func TestJournal_AnEntryDatedByALaggingTelegramTimeStillFindsItsUpload(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, lag := range []time.Duration{30 * time.Minute, 10 * time.Minute} {
		for form, name := range map[string]func(b *Bot) string{
			"with a nonce":    func(b *Bot) string { return nonced(b, customer.ID, 21, "0123456789abcdef") },
			"without a nonce": func(b *Bot) string { return preNonce(b, customer.ID, 21) },
		} {
			t.Run(fmt.Sprintf("%v, %s", lag, form), func(t *testing.T) {
				files := &filesListing{}
				b := reconcileBot(t, files)
				_ = captureInfo(t)
				restore := b.serverTime.setBackForTest(lag) // resumed from a suspend
				_, err := b.openJournal(name(b))
				require.NoError(t, err)
				restore()
				files.add("file_orphan", name(b), 0, b.clock.Now()) // the Files API created it now, by its clock
				advance(b, 2*time.Hour)
				files.mu.Lock()
				files.date = b.clock.Now()
				files.mu.Unlock()

				b.reconcileUploads(context.Background())

				assert.Equal(t, []string{"file_orphan"}, files.deletes(), "the orphan is reconciled")
				assert.Empty(t, journalNames(t, b), "its entry closed")
			})
		}
	}
}

// Scoped r4 F6 (TestRV4_TwinsAcrossPagesNeverDeleteTheHeldOne) inverted:
// twins on two pages of the listing, the held one newer, on page 1, the
// orphan on page 2, minutes apart. Whatever the gap, the held twin is never
// deleted and the orphan always is: each has a name of its own.
func TestJournal_TwinsAcrossPagesEachKeepTheirOwnEntry(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, gap := range []time.Duration{time.Minute, 4 * time.Minute, 6 * time.Minute, 8 * time.Minute, 20 * time.Minute} {
		t.Run(gap.String(), func(t *testing.T) {
			files := &filesListing{}
			b := reconcileBot(t, files)
			_ = captureInfo(t)
			_ = captureErrors(t)
			now := b.clock.Now()
			held, orphan := nonced(b, customer.ID, 77, "b0b0b0b0b0b0b0b0"), nonced(b, customer.ID, 77, "a0a0a0a0a0a0a0a0")
			files.add("file_B_held", held, 2*time.Hour, now)
			for i := range reconcilePageSize {
				files.add(fmt.Sprintf("file_filler_%d", i), fmt.Sprintf("other-software-%d.jpg", i), 2*time.Hour+time.Duration(i+1)*time.Millisecond, now)
			}
			files.add("file_A_orphan", orphan, 2*time.Hour+gap, now)
			journaled(t, b, 2*time.Hour+gap, orphan) // A's entry
			journaled(t, b, 2*time.Hour, held)       // B's entry, its close failed
			holdUpload(t, b, chatKey(customer.ID), "the held twin", "file_B_held")

			b.reconcileUploads(context.Background())

			assert.Equal(t, []string{"file_A_orphan"}, files.deletes(), "the orphan is deleted, the held twin kept")
			assert.Empty(t, journalNames(t, b), "each closed its own entry")
		})
	}
}

// A name from before the nonce (rounds 2 to 4) still reconciles, by its
// exact name: an orphan with its open entry is deleted, one held keeps its
// file and closes its entry, and a name of the same message with a nonce
// is another upload's, never taken on that entry.
func TestJournal_APreNonceEntryAndFileStillReconcile(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b := reconcileBot(t, files)
	_ = captureInfo(t)
	now := b.clock.Now()
	files.add("file_old_orphan", preNonce(b, customer.ID, 31), 3*time.Hour, now)
	files.add("file_old_held", preNonce(b, customer.ID, 32), 3*time.Hour, now)
	files.add("file_new_of_31", nonced(b, customer.ID, 31, "31313131deadbeef"), 2*time.Hour, now) // no entry of its own
	holdUpload(t, b, chatKey(customer.ID), "an old photo", "file_old_held")
	journaled(t, b, 3*time.Hour+time.Minute, preNonce(b, customer.ID, 31), preNonce(b, customer.ID, 32))

	assert.Equal(t, 1, b.reconcileUploads(context.Background()))

	assert.Equal(t, []string{"file_old_orphan"}, files.deletes())
	assert.Empty(t, journalNames(t, b), "the deleted and the held each closed their entry")
}

// Both forms of an upload's name carry their chat (uploadChat): with a
// nonce, and without one (rounds 2 to 4), a group's chat negative, a
// message ID of 16 digits (which looks like a nonce) included; neither form
// reads as the other. Any other name carries none.
func TestReconcile_UploadNamesOfEitherFormCarryTheirChat(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const prefix = "tg-i-1-"
	for name, chat := range map[string]int64{
		"tg-i-1-12345-42-0123456789abcdef.jpg":         12345,
		"tg-i-1--1001234567890-4-0123456789abcdef.jpg": -1001234567890,
		"tg-i-1-12345-42-0000000000000042.jpg":         12345,
		"tg-i-1-12345-42.jpg":                          12345,
		"tg-i-1--1001234567890-4.jpg":                  -1001234567890,
		"tg-i-1-12345-1234567890123456.jpg":            12345,
		"tg-i-1--100-1234567890123456.jpg":             -100,
		"tg-i-1-0-0-ffffffffffffffff.webp":             0,
	} {
		got, ok := uploadChat(name, prefix)
		assert.True(t, ok, name)
		assert.Equal(t, chat, got, name)
	}
	for _, bad := range []string{
		"tg-i-1-x-4.jpg", "tg-i-1-123.jpg", "tg-i-1-123-4", "tg-i-1-123-x.jpg", "tg-i-2-123-4.jpg",
		"tg-i-1-123-4-0123456789ABCDEF.jpg", // a nonce is lowercase
		"tg-i-1-123-4-0123456789abcde.jpg",  // and 16 digits
		"tg-i-1-123-4-0123456789abcdeff.jpg",
		"tg-i-1-0123456789abcdef.jpg", // a nonce with no chat and message
		"tg-i-1-123-0123456789abcdef.jpg",
		"tg-i-1-12345-42-a1.jpg.x",
	} {
		_, ok := uploadChat(bad, prefix)
		assert.False(t, ok, bad)
	}
}

// J4: when several open entries share a file's name (a name without a
// nonce, the only ones that can), the file the reconcile handles closes
// the oldest of them; the others stay open.
func TestJournal_OfEntriesSharingANameTheHandledFileClosesTheOldest(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b := reconcileBot(t, files)
	_ = captureInfo(t)
	name := preNonce(b, customer.ID, 33)
	files.add("file_orphan", name, 2*time.Hour, b.clock.Now())
	journaled(t, b, 2*time.Hour+10*time.Minute, name) // the newer
	journaled(t, b, 3*time.Hour, name)                // the oldest

	assert.Equal(t, 1, b.reconcileUploads(context.Background()))

	var left []UploadJournal
	require.NoError(t, b.db.Where("bot_id = ?", b.botID).Find(&left).Error)
	require.Len(t, left, 1)
	assert.WithinDuration(t, b.clock.Now().Add(-2*time.Hour-10*time.Minute), left[0].MadeAt, time.Second, "the newer stays open")
}
