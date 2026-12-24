package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// What is stored of a user's own voice note is its transcript: no edit of
// its caption changes it, or does anything. What is stored of a business
// owner's, or another business's, is its caption, which an edit replaces.

// voiceEdited is from's edit, in shopChat, that leaves caption on their
// voice note 30.
func voiceEdited(from *models.User, caption string) *models.Update {
	u := captionEdited(from, 30, caption)
	asVoice(u.EditedBusinessMessage)
	return u
}

// voiceCaptionEdits are the edits a voice note's caption goes through.
var voiceCaptionEdits = map[string][]string{
	"added":              {"SECRET one"},
	"changed":            {"SECRET one", "SECRET two"},
	"added then removed": {"SECRET one", ""},
}

// The transcript stays on the row, in memory and in the next request, and
// nothing is marked erased.
func TestVoiceCaption_OnAUsersNoteKeepsItsTranscript(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, captions := range voiceCaptionEdits {
		for _, memory := range []string{"holding it", "not loaded", "loaded without it"} {
			t.Run(name+", memory "+memory, func(t *testing.T) {
				stub := newAnthropicStub(t, answer("At 9."))
				b, _ := historyTestBot(t, stub)
				logged := captureInfo(t)
				row := storedCaption(t, b, customer, "user", memory) // its text stands for the transcript
				b.walErased().Store(false)

				for _, caption := range captions {
					b.handleUpdate(context.Background(), nil, voiceEdited(customer, caption))
				}

				assert.Equal(t, "CAPTION", albumRow(t, b, row.ID).Text, "the row")
				if held, ok := heldCopy(b, row.ID); ok {
					assert.Equal(t, "CAPTION", held.Text, "memory's copy")
				}
				assert.False(t, b.walErased().Load(), "nothing was erased")
				assert.NotContains(t, logged.String(), "edit to")

				b.handleUpdate(context.Background(), nil, businessText("bc1", 31, customer, "when do you open?"))
				waitAllIdle(t, b)
				require.Len(t, stub.requestBetas(), 1)
				assert.Equal(t, memory != "loaded without it", requestHas(t, stub, 0, "CAPTION"), "the request holds the transcript")
				assert.False(t, requestHas(t, stub, 0, "SECRET"))
			})
		}
	}
}

// The turn that reads the note is not restarted, the quiet window is not
// re-armed, and no rate token is spent.
func TestVoiceCaption_OnAUsersNoteActsOnNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, captions := range voiceCaptionEdits {
		t.Run(name+", a turn reading it", func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureInfo(t)
			row := storedCaption(t, b, customer, "user", "holding it")
			held, ok := heldCopy(b, row.ID)
			require.True(t, ok)
			b.chatMemoriesMu.Lock()
			b.chatMemories[shopChat].answeredThrough.Store(held.Seq - 1) // not answered yet
			b.chatMemoriesMu.Unlock()
			turn, turnCtx, ok := b.beginTextTurn(turnRequest{ctx: context.Background(), userID: customer.ID}.to(shopTarget), held.Seq)
			require.True(t, ok)
			before := tokensLeft(b, customer.ID)
			for _, caption := range captions {
				b.handleUpdate(context.Background(), nil, voiceEdited(customer, caption))
			}
			assert.NoError(t, turnCtx.Err())
			assert.InDelta(t, before, tokensLeft(b, customer.ID), 0.5)
			assert.Nil(t, b.finishTurn(turn), "no rerun")
		})
		t.Run(name+", in a quiet window", func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			b.config.DebounceMs = int(bufferOnly / time.Millisecond)
			_ = captureInfo(t)
			row := storedCaption(t, b, customer, "user", "holding it")
			held, _ := heldCopy(b, row.ID)
			b.chatMemoriesMu.Lock()
			b.chatMemories[shopChat].answeredThrough.Store(held.Seq - 1)
			b.chatMemoriesMu.Unlock()
			b.handleUpdate(context.Background(), nil, businessText("bc1", 31, customer, "a question"))
			window := func() *time.Timer {
				b.intakeBuffersMu.Lock()
				defer b.intakeBuffersMu.Unlock()
				return b.intakeBuffers[shopChat].timer
			}
			timer, before := window(), tokensLeft(b, customer.ID)
			for _, caption := range captions {
				b.handleUpdate(context.Background(), nil, voiceEdited(customer, caption))
			}
			assert.Same(t, timer, window())
			assert.InDelta(t, before, tokensLeft(b, customer.ID), 0.5)
		})
	}
}

// An edit that comes while the note is transcribed leaves its row alone, and
// the note joins and is answered as its transcript.
func TestVoiceCaption_WhileTheNoteIsTranscribed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, answer("Table booked."))
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	b.config.Business.VoiceNotes = true
	mock := b.tgBot.(*MockTelegramClient)
	release := make(chan struct{})
	(&voiceStubs{text: transcript, release: release}).install(t, b, mock)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, customerVoiceNote(30, 3, 0))
	}()
	var row Message
	require.Eventually(t, func() bool {
		return b.db.Where("telegram_message_id = ?", 30).Limit(1).Find(&row).RowsAffected == 1
	}, 5*time.Second, 5*time.Millisecond)

	b.handleUpdate(context.Background(), nil, voiceEdited(customer, "SECRET one"))
	assert.Equal(t, row.Text, albumRow(t, b, row.ID).Text, "the row is as it was")
	b.handleUpdate(context.Background(), nil, voiceEdited(customer, ""))
	close(release)
	await(t, done, "the voice note's turn")
	waitAllIdle(t, b)

	assert.Equal(t, transcript, albumRow(t, b, row.ID).Text)
	require.Len(t, stub.requestBetas(), 1)
	assert.True(t, requestHas(t, stub, 0, transcript))
	assert.False(t, requestHas(t, stub, 0, "SECRET"))
}

// A business owner's voice note, and another business's, has its caption
// stored: an edit replaces it, and one that takes it away empties it.
func TestVoiceCaption_OnTheBusinessSideIsEdited(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	senders := map[string]*models.User{roleBusinessOwner: shop, rolePeerBusiness: {ID: 9009, Username: "peer"}}
	for role, from := range senders {
		for _, memory := range []string{"holding it", "not loaded", "loaded without it"} {
			t.Run(role+", memory "+memory, func(t *testing.T) {
				b, _ := historyTestBot(t, nil)
				_ = captureInfo(t)
				row := storedCaption(t, b, from, role, memory)
				for _, caption := range []string{"NEW caption", ""} {
					b.handleUpdate(context.Background(), nil, voiceEdited(from, caption))
					waitAllIdle(t, b)
					assert.Equal(t, caption, albumRow(t, b, row.ID).Text, "the row")
					if held, ok := heldCopy(b, row.ID); ok {
						assert.Equal(t, caption, held.Text, "memory's copy")
					}
				}
			})
		}
	}
}

// When the note's row cannot be read, whose note it is is not known: the
// edit is dropped, and the error logged.
func TestVoiceCaption_WhoseRowCannotBeReadIsLeft(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	errs := captureErrorsLocked(t)
	row := storedCaption(t, b, customer, "user", "holding it")
	var failing atomic.Bool
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:fail_reads", func(db *gorm.DB) {
		if failing.Load() && db.Statement.Table == "messages" {
			_ = db.AddError(errors.New("no reads now"))
		}
	}))

	failing.Store(true)
	b.handleUpdate(context.Background(), nil, voiceEdited(customer, "SECRET one"))
	b.handleUpdate(context.Background(), nil, voiceEdited(customer, ""))
	failing.Store(false)

	assert.Equal(t, "CAPTION", albumRow(t, b, row.ID).Text)
	held, ok := heldCopy(b, row.ID)
	require.True(t, ok)
	assert.Equal(t, "CAPTION", held.Text)
	assert.Contains(t, errs.String(), "looking up edited message 30")
}
