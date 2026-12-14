package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// C4 (scoped H-B2 r5 Q5 note): a voice note is checked as a media item is
// (mediaItemLive): before its audio goes to the speech service, and again
// once its transcript is back. A clear that covers it, or a deletion that
// took it, by then means no speech-service call, or no transcript stored
// on its row and no turn for it.

// heldSTT stands in for ElevenLabs' speech to text: it counts its calls and
// answers transcript, or fails once failing is set; with hold set, each
// call tells entered, then waits until release is closed. Text to speech
// fails, as with voiceStubs.
type heldSTT struct {
	calls   atomic.Int32
	failing atomic.Bool
	hold    bool
	entered chan struct{}
	release chan struct{}
}

func installHeldSTT(t *testing.T, b *Bot, hold bool) *heldSTT {
	t.Helper()
	(&voiceStubs{text: transcript}).install(t, b, b.tgBot.(*MockTelegramClient)) // downloads, and text to speech failing
	s := &heldSTT{hold: hold, entered: make(chan struct{}), release: make(chan struct{})}
	stt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if s.calls.Add(1) == 1 && s.hold {
			close(s.entered)
			select {
			case <-s.release:
			case <-r.Context().Done():
				return
			}
		}
		if s.failing.Load() {
			http.Error(w, "no speech", http.StatusUnprocessableEntity)
			return
		}
		_, _ = io.WriteString(w, `{"text":`+jsonString(transcript)+`}`)
	}))
	t.Cleanup(stt.Close)
	b.sttURL = stt.URL
	return s
}

// turnsStarted is how many turns b has registered so far.
func turnsStarted(b *Bot) uint64 {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	return b.turnSeq
}

// voiceGone takes the voice note away as how says: the owner's /clear of
// the chat, sent after it (its delete done), or a clear whose delete is
// still to run (memory only), or, in the Business chat, the customer's
// deletion of it (its tombstone), or that deletion's update handled (its
// tombstone, and its row deleted for good). "nothing" takes nothing.
func voiceGone(t *testing.T, b *Bot, how string, k convKey, noteID int) {
	t.Helper()
	switch how {
	case "a clear":
		b.handleUpdate(context.Background(), nil, privateCommand(&models.User{ID: 123, Username: "owner"}, noteID+1, "/clear"))
	case "a clear whose delete is still to run":
		_, err := b.beginClear(k)
		require.NoError(t, err)
	case "a deletion":
		b.buryMessages(k, []int{noteID})
	case "a deletion update":
		b.handleUpdate(context.Background(), nil, deletion(k.businessConnectionID, k.chatID, noteID))
	}
}

// voiceCase is where a voice note of C4's tests comes from: the owner's
// private chat with the bot, or (for a deletion) the Business chat, its
// customer's voice notes answered there (business.voice_notes, HC2-66).
func voiceCase(t *testing.T, b *Bot, how string) (*models.Message, replyTarget) {
	t.Helper()
	if !strings.HasPrefix(how, "a deletion") {
		return voiceMessage(123, 40), replyTarget{chatID: 123}
	}
	b.config.Business.VoiceNotes = true
	return &models.Message{ID: 40, Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer,
		BusinessConnectionID: "bc1", Voice: &models.Voice{FileID: "voice-file"}}, shopTarget
}

// C4: the note is cleared, or deleted, after it was stored but before its
// transcription: its audio never goes to the speech service, and no turn
// starts.
func TestVoice_ANoteGoneBeforeItsTranscriptionIsNeverSent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, how := range []string{"a clear", "a clear whose delete is still to run", "a deletion"} {
		t.Run(how, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			b, _ := historyTestBot(t, stub)
			_ = captureInfo(t)
			stt := installHeldSTT(t, b, false)
			message, to := voiceCase(t, b, how)
			from := senderOf(message)
			b.getOrCreateChatMemory(to.conv())
			userMsg, err := b.storeIncoming(message, to, b.incomingMessage(message, to))
			require.NoError(t, err)
			voiceGone(t, b, how, to.conv(), message.ID)
			before := turnsStarted(b)

			b.handleVoiceMessage(context.Background(), message, userMsg, to, from.id, from.username, "", "", false, "", 0)
			waitAllIdle(t, b)

			assert.Zero(t, stt.calls.Load(), "no speech-service call")
			assert.Equal(t, before, turnsStarted(b), "no turn")
			assert.Empty(t, stub.requestBetas())
		})
	}
}

// C4: the note is cleared, or deleted, while it is transcribed: its
// transcript is not stored on its row, and no turn starts for it.
func TestVoice_ANoteGoneDuringItsTranscriptionStartsNoTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, how := range []string{"a clear", "a clear whose delete is still to run", "a deletion"} {
		t.Run(how, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			b, _ := historyTestBot(t, stub)
			_ = captureInfo(t)
			stt := installHeldSTT(t, b, true)
			message, to := voiceCase(t, b, how)
			b.getOrCreateChatMemory(to.conv())
			before := turnsStarted(b)
			update := &models.Update{Message: message}
			if to.businessConnectionID != "" {
				update = &models.Update{BusinessMessage: message}
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(context.Background(), nil, update)
			}()
			<-stt.entered // its audio is with the speech service
			voiceGone(t, b, how, to.conv(), message.ID)
			close(stt.release)
			<-done
			waitAllIdle(t, b)

			assert.Equal(t, int32(1), stt.calls.Load())
			assert.False(t, storedAnywhere(t, b, transcript), "its transcript is not stored")
			assert.Equal(t, before, turnsStarted(b), "no turn starts for it")
			assert.Empty(t, stub.requestBetas())
		})
	}
}

// C4: the owner's clear lands as the note's transcript is written, after
// the note's last check: the write finds its row gone, and no turn starts.
func TestVoice_ANoteClearedAsItsTranscriptIsWrittenStartsNoTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	installHeldSTT(t, b, false)
	var once sync.Once
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("c4:clear_at_write", func(db *gorm.DB) {
		if set, ok := db.Statement.Dest.(map[string]any); ok && set["text"] == transcript {
			once.Do(func() { voiceGone(t, b, "a clear", chatKey(123), 40) })
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("c4:clear_at_write") })
	b.getOrCreateChatMemory(chatKey(123))
	before := turnsStarted(b)

	b.handleUpdate(context.Background(), nil, &models.Update{Message: voiceMessage(123, 40)})
	waitAllIdle(t, b)

	assert.False(t, storedAnywhere(t, b, transcript), "its transcript is not stored")
	assert.Equal(t, before, turnsStarted(b), "no turn starts for it")
	assert.Empty(t, stub.requestBetas())
}

// D1 (scoped H-C1 r1 F1, blind H-C1 #1): the note is cleared, or deleted,
// while its audio downloads from Telegram, past its first check: its
// audio is not sent to the speech service, no transcript is stored, no
// turn starts, and nothing is said of it. A note nothing took is
// transcribed and answered.
func TestVoice_ANoteGoneDuringItsDownloadIsNeverSent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, how := range []string{"nothing", "a clear", "a clear whose delete is still to run", "a deletion", "a deletion update"} {
		t.Run(how, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			b, tg := historyTestBot(t, stub)
			_ = captureInfo(t)
			stt := installHeldSTT(t, b, false)
			held := heldFetch{entered: make(chan struct{}), release: make(chan struct{})}
			countFetches(t, b.tgBot.(*MockTelegramClient), map[string]heldFetch{"voice-file": held})
			message, to := voiceCase(t, b, how)
			b.getOrCreateChatMemory(to.conv())
			before := turnsStarted(b)
			update := &models.Update{Message: message}
			if to.businessConnectionID != "" {
				update = &models.Update{BusinessMessage: message}
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(context.Background(), nil, update)
			}()
			<-held.entered // past its first check: its audio downloads
			voiceGone(t, b, how, to.conv(), message.ID)
			close(held.release)
			<-done
			waitAllIdle(t, b)

			if how == "nothing" {
				assert.Equal(t, int32(1), stt.calls.Load(), "its audio goes to the speech service")
				assert.True(t, storedAnywhere(t, b, transcript), "its transcript is stored")
				assert.Len(t, stub.requestBetas(), 1, "it is answered")
				return
			}
			assert.Zero(t, stt.calls.Load(), "its audio is not sent to the speech service")
			assert.False(t, storedAnywhere(t, b, transcript), "no transcript is stored")
			assert.Equal(t, before, turnsStarted(b), "no turn starts for it")
			assert.Empty(t, stub.requestBetas())
			for _, m := range tg.sent() {
				assert.Equal(t, "Your chat history has been cleared.", m.Text, "nothing is said of the note")
			}
		})
	}
}

// Scoped H-C1 r1 S-M5: the note is cleared, or deleted, while it is
// transcribed, and its transcription fails: nothing is said of it, no
// "couldn't understand" notice either (the check once its transcript is
// back comes first).
func TestVoice_ANoteGoneDuringAFailedTranscriptionGetsNoNotice(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, how := range []string{"a clear", "a clear whose delete is still to run", "a deletion"} {
		t.Run(how, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			b, tg := historyTestBot(t, stub)
			_ = captureInfo(t)
			_ = captureErrors(t)
			stt := installHeldSTT(t, b, true)
			stt.failing.Store(true)
			message, to := voiceCase(t, b, how)
			b.getOrCreateChatMemory(to.conv())
			update := &models.Update{Message: message}
			if to.businessConnectionID != "" {
				update = &models.Update{BusinessMessage: message}
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(context.Background(), nil, update)
			}()
			<-stt.entered // its audio is with the speech service
			voiceGone(t, b, how, to.conv(), message.ID)
			close(stt.release)
			<-done
			waitAllIdle(t, b)

			assert.Equal(t, int32(1), stt.calls.Load())
			for _, m := range tg.sent() {
				assert.Equal(t, "Your chat history has been cleared.", m.Text, "nothing is said of the note")
			}
			assert.Empty(t, stub.requestBetas())
		})
	}
}

// Scoped H-C1 r1 SP7 (C4-M4): the note's row is deleted from the database
// while its audio downloads, with no trace in memory (no clear, no
// tombstone, no debt), and its transcription would fail: its audio is not
// sent to the speech service, and no "couldn't understand" notice goes out
// for it, as the row is read again once its audio is fetched, and once its
// transcript would be back.
func TestVoice_ANoteWhoseRowIsGoneGetsNoTranscriptionNotice(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	tgMock := b.tgBot.(*MockTelegramClient)
	stt := installHeldSTT(t, b, false)
	stt.failing.Store(true)
	message, to := voiceMessage(123, 40), replyTarget{chatID: 123}
	b.getOrCreateChatMemory(to.conv())
	userMsg, err := b.storeIncoming(message, to, b.incomingMessage(message, to))
	require.NoError(t, err)
	download := tgMock.GetFileFunc
	var once sync.Once
	tgMock.GetFileFunc = func(ctx context.Context, p *bot.GetFileParams) (*models.File, error) {
		once.Do(func() { require.NoError(t, b.db.Unscoped().Delete(&Message{}, userMsg.ID).Error) })
		return download(ctx, p)
	}

	b.handleVoiceMessage(context.Background(), message, userMsg, to, 123, "owner", "", "", false, "", 0)
	waitAllIdle(t, b)

	assert.Zero(t, stt.calls.Load(), "its audio is not sent to the speech service")
	for _, m := range tg.sent() {
		assert.NotContains(t, m.Text, "couldn't understand", "no notice for a note whose row is gone")
	}
	assert.Empty(t, stub.requestBetas())
}

// Scoped H-C1 r1 F2: a soft /clear whose step in memory lands after the
// note's last check, as its transcript is written, and whose delete runs
// once that write is done, leaves the transcript on the note's row, which
// it soft-deletes (a soft clear keeps its rows' content in the database).
// The note is not answered: it never joins (keepJoined).
func TestVoice_ASoftClearDeletingAfterTheTranscriptsWriteLeavesItOnTheSoftDeletedRow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	_ = captureInfo(t)
	installHeldSTT(t, b, false)
	var once sync.Once
	var cutoff uint
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("f2:clear_at_write", func(db *gorm.DB) {
		if set, ok := db.Statement.Dest.(map[string]any); ok && set["text"] == transcript {
			once.Do(func() {
				var err error
				cutoff, err = b.beginClear(chatKey(123)) // its delete still to run
				require.NoError(t, err)
			})
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("f2:clear_at_write") })
	b.getOrCreateChatMemory(chatKey(123))

	b.handleUpdate(context.Background(), nil, &models.Update{Message: voiceMessage(123, 40)})
	waitAllIdle(t, b)
	scope, args := b.convScope(chatKey(123))
	_, err := b.deleteClearedRows(context.Background(), false, clearReach{through: cutoff}, scope, args...)
	require.NoError(t, err)

	assert.True(t, storedAnywhere(t, b, transcript), "the transcript is on the note's row")
	assert.False(t, liveRow(t, b, transcript), "which the clear soft-deleted")
	assert.Empty(t, stub.requestBetas(), "the note is not answered")
	assert.Empty(t, tg.sent(), "nothing is said of it")
}
