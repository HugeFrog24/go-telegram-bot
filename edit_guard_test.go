package main

// Video Task 6, G (decision 3): an edit's write, in memory and to the row
// (editInMemory, editHeldRow, editRow), goes only to a row that stands for
// the edited message by J1 (standsForItem; rowListsItem in SQL): one that
// lists items must list it. A deletion's trim takes the message out of an
// album's list while it keeps the album's own message, so an edit no
// tombstone stops (a connection not served at the deletion, R1's bounds,
// a re-read that failed) no longer puts the deleted caption back. Its cost
// is pinned: an album whose captioned item's picture a strip took (m-1)
// refuses that caption's edit. A single message's row lists its own message
// or none: its edits, the owner's and a peer business's included, are
// applied as ever.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// disableShop stops the shop's Business connection, as its owner's pause
// or disconnect does.
func disableShop(b *Bot) {
	b.handleUpdate(context.Background(), nil, &models.Update{ID: 99, BusinessConnection: &models.BusinessConnection{ID: "bc1",
		User: models.User{ID: testShopID}, IsEnabled: false, Rights: &models.BusinessBotRights{CanReply: true}}})
}

// requireCaptionGone checks that the deleted caption is on neither the
// album's row nor memory's copy of it, as edited or not.
func requireCaptionGone(t *testing.T, b *Bot, row Message, edited string) {
	t.Helper()
	left := albumRow(t, b, row.ID)
	assert.Empty(t, left.Text, "the row keeps no caption")
	assert.Equal(t, []int{21, 22}, left.TelegramMessageIDs, "its other photos stay")
	if held, ok := heldCopy(b, row.ID); ok {
		assert.Empty(t, held.Text, "nor does memory's copy")
	}
	assert.False(t, storedAnywhere(t, b, edited), "the edit's text is nowhere")
}

// Blind Task 3 r5 #1 (its probes P4 and P4b): the connection is disabled
// and the customer's deletion of the album's captioned item lands as the
// caption's edit, admitted before the disable, is written, or as it looks
// the row up: a deletion of a connection not served lays no tombstone, so
// nothing stops the edit; the trim took item 20 out of the album's list,
// and the edit's write finds no row that stands for it. The deleted
// caption does not come back.
func TestEditGuard_AnUnservedDeletionThenAnEditInFlight(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, at := range []string{"at its write", "at its lookup"} {
		t.Run(at, func(t *testing.T) {
			b, _ := businessVideoBot(t)
			_ = captureInfo(t)
			_ = captureErrors(t)
			row := editedAlbum(t, b)
			_, err := b.businessConnection(context.Background(), "bc1", 0)
			require.NoError(t, err)
			land := func() {
				disableShop(b)
				b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20))
			}
			var fired atomic.Bool
			if at == "at its write" {
				b.getOrCreateChatMemory(shopChat)
				atEditWrite(t, b, "EDITED caption", func() { fired.Store(true); land() })
			} else {
				atEditLookup(t, b, func() { fired.Store(true); land() })
			}

			b.handleUpdate(context.Background(), nil, captionEdited(customer, 20, "EDITED caption"))
			waitAllIdle(t, b)

			require.True(t, fired.Load(), "the deletion landed %s", at)
			require.False(t, b.buried(shopChat, 20), "no tombstone was laid")
			requireCaptionGone(t, b, row, "EDITED caption")
		})
	}
}

// SPA8 (scoped Task 3 r4, past R1's bounds): the album's captioned item's
// tombstone is gone, dropped by a mass deletion of more than a chat's
// quota (500), item 20 the oldest message of it, or expired (30 minutes);
// an edit of its caption arrives then. The trimmed row no longer lists
// item 20, so the edit writes nothing: the deleted caption stays gone.
func TestEditGuard_PastTheTombstonesBounds(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, past := range []string{"a mass deletion", "their lifetime"} {
		t.Run(past, func(t *testing.T) {
			b, _ := businessVideoBot(t)
			_ = captureInfo(t)
			_ = captureErrors(t)
			row := editedAlbum(t, b)
			b.getOrCreateChatMemory(shopChat)
			ids := []int{20}
			if past == "a mass deletion" {
				for i := range tombstoneChatQuota + 5 {
					ids = append(ids, 5000+i)
				}
			}
			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, ids...))
			if past == "their lifetime" {
				b.clock.(*MockClock).Advance(tombstoneTTL + time.Minute)
			}
			require.False(t, b.buried(shopChat, 20), "item 20's tombstone is gone")
			require.Equal(t, 20, albumRow(t, b, row.ID).TelegramMessageID, "the trim kept the album's own message")
			writes := atEditWrite(t, b, "EDITED caption", nil)

			b.handleUpdate(context.Background(), nil, captionEdited(customer, 20, "EDITED caption"))
			waitAllIdle(t, b)

			requireCaptionGone(t, b, row, "EDITED caption")
			assert.LessOrEqual(t, writes.Load(), int32(1), "a write is tried at most, and finds nothing")
		})
	}
}

// forgetCopy takes the copy of row id out of conversation k's memory, its
// memory kept loaded.
func forgetCopy(b *Bot, k convKey, id uint) {
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	mem := b.chatMemories[k]
	mem.Messages = slices.DeleteFunc(mem.Messages, func(m Message) bool { return m.ID == id })
}

// failNextRead fails, once armed, the next read of messages: an edit's
// re-read, armed just as the deletion that races it is applied.
func failNextRead(t *testing.T, b *Bot) *atomic.Bool {
	t.Helper()
	var fail atomic.Bool
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:fail_edit_reread", func(db *gorm.DB) {
		if db.Statement.Table == "messages" && fail.CompareAndSwap(true, false) {
			_ = db.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:fail_edit_reread") })
	return &fail
}

// Scoped Task 3 r5 #1, the album's half (its probe SR5i; the user carried
// it to H-C2, and the J1 guard makes that carry moot for albums): the
// deletion of 20 lands at the edit's write, and the edit's re-read then
// fails. The trim took item 20 out of the list before the write, which
// finds no row standing for it: nothing is written, so nothing needs the
// re-read to apply the deletion again. Whether memory holds the album or
// not.
func TestEditGuard_AnEditsReReadThatFailsAfterTheRace(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, held := range []bool{true, false} {
		t.Run(fmt.Sprintf("memory holds it %v", held), func(t *testing.T) {
			b, _ := businessVideoBot(t)
			_ = captureInfo(t)
			_ = captureErrors(t)
			row := editedAlbum(t, b)
			b.getOrCreateChatMemory(shopChat)
			if !held {
				forgetCopy(b, shopChat, row.ID)
			}
			failRead := failNextRead(t, b)
			atEditWrite(t, b, "EDITED caption", func() {
				b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20))
				failRead.Store(true) // the next read of messages: the edit's re-read
			})

			b.handleUpdate(context.Background(), nil, captionEdited(customer, 20, "EDITED caption"))
			failRead.Store(false)
			waitAllIdle(t, b)
			b.payDebts()
			b.clock.(*MockClock).Advance(tombstoneTTL + time.Minute)

			requireCaptionGone(t, b, row, "EDITED caption")
		})
	}
}

// Task 3 r5 deviation 1: R1's write-then-reapply left a window in which a
// trimmed album row showed the edited caption: the deletion of the
// captioned item landed just before the edit's write, which, matching the
// row's own message, wrote the caption back until the reapply took it
// again. The row no longer lists the item, so the write finds nothing: at
// no instant does the row hold the deleted caption.
func TestEditGuard_TheTrimmedRowNeverShowsTheCaption(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	row := editedAlbum(t, b)
	b.getOrCreateChatMemory(shopChat)
	writes := atEditWrite(t, b, "EDITED caption", func() {
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20))
	})
	var seen []string
	require.NoError(t, b.db.Callback().Update().After("gorm:commit_or_rollback_transaction").Register("test:after_edit_write", func(db *gorm.DB) {
		if set, ok := db.Statement.Dest.(map[string]any); ok && db.Statement.Table == "messages" && set["text"] == "EDITED caption" {
			var text string
			require.NoError(t, b.db.Session(&gorm.Session{NewDB: true}).Raw("SELECT text FROM messages WHERE id = ?", row.ID).Scan(&text).Error)
			seen = append(seen, text)
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:after_edit_write") })

	b.handleUpdate(context.Background(), nil, captionEdited(customer, 20, "EDITED caption"))
	waitAllIdle(t, b)

	require.EqualValues(t, 1, writes.Load(), "the deletion landed as the edit was written")
	assert.Equal(t, []string{""}, seen, "just after the edit's write, the row holds no caption")
	requireCaptionGone(t, b, row, "EDITED caption")
}

// The guard's cost, by design (decision 3): an album whose captioned
// item's picture a strip took (its upload found gone; m-1) no longer lists
// that item, though nothing deleted it, and an edit of its caption is
// refused: the row and memory keep the caption they had, and the refusal
// is logged by the row's id and the message's alone.
func TestEditGuard_AStrippedCaptionedItemsEditIsRefused(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, loaded := range []bool{true, false} {
		t.Run(fmt.Sprintf("memory loaded %v", loaded), func(t *testing.T) {
			b, _ := businessVideoBot(t)
			logged := captureInfo(t)
			_ = captureErrors(t)
			row := editedAlbum(t, b)
			_, err := b.stripUploads(row.ID, map[string]bool{"f20": true})
			require.NoError(t, err)
			stripped := albumRow(t, b, row.ID)
			require.Equal(t, []int{21, 22}, stripped.TelegramMessageIDs, "the strip took item 20 out of the list")
			require.Equal(t, 20, stripped.TelegramMessageID)
			if loaded {
				b.getOrCreateChatMemory(shopChat)
			}

			b.handleUpdate(context.Background(), nil, captionEdited(customer, 20, "SECRET edit"))
			waitAllIdle(t, b)

			assert.Equal(t, "ALBUM", albumRow(t, b, row.ID).Text, "the row keeps its caption")
			if held, ok := heldCopy(b, row.ID); ok {
				assert.Equal(t, "ALBUM", held.Text, "and so does memory")
			}
			assert.False(t, storedAnywhere(t, b, "SECRET edit"))
			assert.Contains(t, logged.String(), fmt.Sprintf("edit to the caption of message 20 in chat %v not applied: album row %d no longer lists it", shopChat, row.ID))
			assert.NotContains(t, logged.String(), "SECRET")
		})
	}
}

// G (§5.13): a single message's row lists its own message or nothing, so
// the guard leaves its edits as they were: a photo's or a video's row
// ([own], its upload recorded), one a strip emptied (NULL), a text, the
// business owner's message and another business's, each edited with
// memory holding it (editInMemory, editHeldRow), not loaded (loaded for
// the edit), or loaded without it (editRow).
func TestEditGuard_ASingleMessagesEditIsAppliedAsEver(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	peer := &models.User{ID: 9009, Username: "peer"}
	for _, c := range []struct {
		name   string
		from   *models.User
		role   string
		items  []int
		images []string
	}{
		{"a photo, its upload recorded", customer, "user", []int{30}, []string{"f30"}},
		{"a photo a strip emptied", customer, "user", nil, nil},
		{"a text", customer, "user", nil, nil},
		{"the owner's message", shop, roleBusinessOwner, nil, nil},
		{"another business's message", peer, rolePeerBusiness, nil, nil},
	} {
		for _, memory := range []string{"holding it", "not loaded", "loaded without it"} {
			t.Run(c.name+", memory "+memory, func(t *testing.T) {
				b, _ := businessVideoBot(t)
				_ = captureInfo(t)
				_ = captureErrors(t)
				row := b.createMessage(shopChat, c.from.ID, c.from.Username, c.role, "OLD text", c.role != roleBusinessOwner)
				row.UserID, row.Username = c.from.ID, c.from.Username // the business side's row is its sender's (storeBusinessSide)
				row.TelegramMessageID, row.TelegramMessageIDs, row.ImageFileIDs = 30, c.items, c.images
				require.NoError(t, b.storeMessage(&row))
				switch memory {
				case "holding it":
					b.getOrCreateChatMemory(shopChat)
					_, held := heldCopy(b, row.ID)
					require.True(t, held)
				case "loaded without it":
					b.getOrCreateChatMemory(shopChat)
					b.chatMemoriesMu.Lock()
					mem := b.chatMemories[shopChat]
					mem.Messages = slices.DeleteFunc(mem.Messages, func(m Message) bool { return m.ID == row.ID })
					b.chatMemoriesMu.Unlock()
				}
				edit := textEdited(c.from, 30, "NEW text")
				if c.images != nil {
					edit = captionEdited(c.from, 30, "NEW text")
				}

				b.handleUpdate(context.Background(), nil, edit)
				waitAllIdle(t, b)

				assert.Equal(t, "NEW text", albumRow(t, b, row.ID).Text, "the edit is written")
				if held, ok := heldCopy(b, row.ID); ok {
					assert.Equal(t, "NEW text", held.Text, "and memory's copy takes it")
				}
			})
		}
	}
}

// Scoped Task 3 r5 #1, the single message's half (HC2-33: the carry is
// closed as moot): the deletion of message 30 lands at the edit's write,
// just before it (atEditWrite, as the album's half lands it), or just after
// it, and the next read of messages, the edit's re-read if it wrote, then
// fails. The deletion takes the row whole, by its id, whatever its text,
// and memory's copy with it: the write finds no row, or its text goes with
// the row, so no re-read is needed to take the edit out again. Neither the
// database nor memory nor a reload holds the edited text or the text it
// replaced, whether memory held the message or not, and nothing owed brings
// it back. A deletion that only blanked the text would leave the row for
// the write at it, and the failed re-read would keep the edit (scoped E1
// M1).
func TestEditGuard_ASingleMessagesReReadThatFailsAfterItsDeletion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, after := range []bool{false, true} {
		for _, held := range []bool{true, false} {
			t.Run(fmt.Sprintf("deleted after the write %v, memory holds it %v", after, held), func(t *testing.T) {
				b, _ := historyTestBot(t, nil)
				_ = captureInfo(t)
				logged := captureErrors(t)
				m := storeTgIn(t, b, shopChat, 30, "SINGLE")
				if !held {
					forgetCopy(b, shopChat, m.ID)
				}
				failRead := failNextRead(t, b)
				deleteIt := func() {
					b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 30))
					failRead.Store(true) // the next read of messages: the edit's re-read, if it wrote
				}
				var landed func() bool
				if after {
					var fired atomic.Bool
					require.NoError(t, b.db.Callback().Update().After("gorm:commit_or_rollback_transaction").Register("test:after_edit_write", func(db *gorm.DB) {
						if set, ok := db.Statement.Dest.(map[string]any); ok && db.Statement.Table == "messages" && set["text"] == "EDITED single" &&
							fired.CompareAndSwap(false, true) {
							deleteIt()
						}
					}))
					t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:after_edit_write") })
					landed = fired.Load
				} else {
					writes := atEditWrite(t, b, "EDITED single", deleteIt)
					landed = func() bool { return writes.Load() == 1 }
				}

				b.handleUpdate(context.Background(), nil, textEdited(customer, 30, "EDITED single"))
				failRead.Store(false)
				waitAllIdle(t, b)
				b.payDebts()

				require.True(t, landed(), "the deletion landed at the edit's write, or just after it")
				if after {
					require.Contains(t, logged.String(), "reading the row of edited message 30", "the edit's re-read failed")
				}
				for _, text := range []string{"EDITED single", "SINGLE"} {
					assert.False(t, storedAnywhere(t, b, text), "the database holds no %q", text)
					assert.NotContains(t, strings.Join(memoryOf(b, shopChat), "\n"), text, "nor does memory")
				}
				b.chatMemoriesMu.Lock()
				delete(b.chatMemories, shopChat) // as an unload would
				b.chatMemoriesMu.Unlock()
				b.getOrCreateChatMemory(shopChat)
				for _, text := range []string{"EDITED single", "SINGLE"} {
					assert.NotContains(t, strings.Join(memoryOf(b, shopChat), "\n"), text, "nor a reload")
				}
			})
		}
	}
}

// Blind Task 3 r5 Minor 3 (HC2-33): Telegram never sends a message id of 0
// or below. An edit that names one is dropped before anything reads or
// writes: it never reaches the rows of its sender whose own message is 0
// (editRow's update has no limit), nor memory.
func TestEditGuard_AnEditOfMessageZeroOrBelowIsDropped(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, id := range []int{0, -1} {
		t.Run(fmt.Sprint("message ", id), func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			info := captureInfo(t)
			_ = captureErrors(t)
			m := storeTgIn(t, b, shopChat, id, "NUMBERLESS")

			b.handleUpdate(context.Background(), nil, textEdited(customer, id, "EDITED numberless"))
			waitAllIdle(t, b)

			assert.Equal(t, "NUMBERLESS", albumRow(t, b, m.ID).Text, "the row's text is unchanged")
			assert.NotContains(t, strings.Join(memoryOf(b, shopChat), "\n"), "EDITED", "and memory's")
			assert.Contains(t, info.String(), fmt.Sprintf("[test_bot] edit to message %d in chat %v dropped", id, shopChat))
		})
	}
}
