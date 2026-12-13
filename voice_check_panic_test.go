package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// R2-1 (scoped H-C2 F2 S1): since HC2-61, a voice note's check (its live)
// runs on the speech request body's first Read, on net/http's own
// goroutine, which no recoverPanic covers. A panic there killed the
// process, and every other bot in it. The body's Read now recovers it
// there (its check's ask: liveBody, speechCheck), logs it once, and refuses
// the note with errVoiceCheckPanicked, so none of its audio is sent from
// then on, and the voice handler says nothing of it, as when the handler's
// own check panics on its own goroutine.

// panicOnNoteRead makes the next read of row id's count (mediaItemLive's
// read of a note's row) panic, once arm is called: the note's check panics
// there, wherever it runs. The panic's value names a secret, which its log
// line must not show.
func panicOnNoteRead(t *testing.T, b *Bot, id uint) (arm func()) {
	t.Helper()
	var armed atomic.Bool
	name := "test:panic_on_note_read"
	require.NoError(t, b.db.Callback().Query().After("gorm:query").Register(name, func(db *gorm.DB) {
		if _, ok := db.Statement.Dest.(*int64); !ok || db.Statement.Table != "messages" || len(db.Statement.Vars) == 0 || fmt.Sprint(db.Statement.Vars[0]) != fmt.Sprint(id) {
			return
		}
		if armed.CompareAndSwap(true, false) {
			panic("test: VOICE-CHECK-SECRET in the note's check")
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove(name) })
	return func() { armed.Store(true) }
}

// R2-1's red, the scoped reviewer's P1 ported: the note's check panics once
// its speech request connected (sttWire holds it as it is accepted), as
// the request starts to send its body. The test binary lives; the panic is
// logged once, redacted; none of the audio reaches the speech service; no
// notice is sent, no transcript stored and no turn started; and the
// handler's Info line says the note was not transcribed because its check
// failed, not that it was cleared or deleted. The bot goes on: its next
// note is transcribed and answered. At 70e77df the panic killed the test
// binary.
func TestVoice_APanicInTheNotesCheckAsItsRequestSendsIsRecovered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	logged := captureInfoLocked(t)
	errs := captureErrorsLocked(t)
	wire := installSTTWire(t, b)
	message, to := voiceMessage(123, 40), replyTarget{chatID: 123}
	b.getOrCreateChatMemory(to.conv())
	userMsg, err := b.storeIncoming(message, to, b.incomingMessage(message, to))
	require.NoError(t, err)
	arm := panicOnNoteRead(t, b, userMsg.ID)
	before := turnsStarted(b)

	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleVoiceMessage(context.Background(), message, userMsg, to, 123, "owner", "", "", false, "", 0)
	}()
	awaitAccepted(t, wire)
	arm() // the next ask of its check is its request body's, on net/http's goroutine
	wire.letGo()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the voice handler never returned")
	}
	waitAllIdle(t, b)

	assert.Equal(t, 1, strings.Count(errs.String(), "PANIC recovered"), "the panic is logged once")
	assert.Contains(t, errs.String(), "PANIC recovered in voice note check: string", "by the recovery in the note's check")
	assert.NotContains(t, errs.String(), "VOICE-CHECK-SECRET", "its value is not logged")
	assert.NotContains(t, errs.String(), "Error transcribing", "nor a transcription error")
	assert.Zero(t, wire.bodyBytes.Load(), "none of its request's body reaches the speech service")
	assert.Zero(t, wire.fileBytes.Load(), "none of its audio")
	assert.Empty(t, tg.sent(), "nothing is said of the note")
	assert.False(t, storedAnywhere(t, b, transcript), "no transcript is stored")
	assert.Equal(t, before, turnsStarted(b), "no turn starts for it")
	assert.Empty(t, stub.requestBetas())
	line := fmt.Sprintf("voice note %d in chat %v not transcribed: its check failed", userMsg.ID, to.conv())
	require.Contains(t, logged.String(), line, "an Info line tells it")
	for _, l := range strings.Split(logged.String(), "\n") {
		if strings.Contains(l, line) {
			assert.NotContains(t, l, "cleared", "the note is not called cleared")
			assert.NotContains(t, l, "deleted", "nor deleted")
		}
	}

	// The bot goes on: its next voice note is transcribed and answered.
	next := voiceMessage(123, 41)
	nextMsg, err := b.storeIncoming(next, to, b.incomingMessage(next, to))
	require.NoError(t, err)
	b.handleVoiceMessage(context.Background(), next, nextMsg, to, 123, "owner", "", "", false, "", 0)
	waitAllIdle(t, b)
	assert.True(t, storedAnywhere(t, b, transcript), "the next note's transcript is stored")
	assert.Len(t, stub.requestBetas(), 1, "and answered")
	assert.Equal(t, 1, strings.Count(errs.String(), "PANIC recovered"), "with no panic more")
}

// R2-1's own error: transcribeVoice returns the recovered panic as
// errVoiceCheckPanicked itself, kept on the request's check as a refusal
// is (speechCheck), not net/http's wrapping of it; none of the body is
// sent, and the panic is logged once, redacted. At 70e77df the panic
// killed the test binary.
func TestVoice_ACheckThatPanicsAsItsRequestSendsIsReturnedAsItsOwnError(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfoLocked(t)
	errs := captureErrorsLocked(t)
	(&voiceStubs{text: transcript}).install(t, b, b.tgBot.(*MockTelegramClient))
	var bodyBytes, requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		body, _ := io.ReadAll(r.Body)
		bodyBytes.Add(int64(len(body)))
		_, _ = io.WriteString(w, `{"text":`+jsonString(transcript)+`}`)
	}))
	t.Cleanup(srv.Close)
	b.sttURL = srv.URL
	var asks atomic.Int32
	live := func() error {
		if asks.Add(1) == 2 { // its body's first Read: on net/http's goroutine
			panic("test: VOICE-CHECK-SECRET in the note's check")
		}
		return nil
	}

	got, err := b.transcribeVoice(context.Background(), "voice-file", time.Second, live)
	require.Error(t, err)
	assert.Empty(t, got)
	assert.Same(t, errVoiceCheckPanicked, err, "the panic's own error, as it is")
	assert.EqualValues(t, 2, asks.Load(), "asked before the request, then on its body's first Read")
	assert.Zero(t, bodyBytes.Load(), "none of the body reaches the speech service")
	assert.LessOrEqual(t, requests.Load(), int64(1), "nor is it sent again")
	assert.Equal(t, 1, strings.Count(errs.String(), "PANIC recovered in voice note check: string"), "logged once")
	assert.NotContains(t, errs.String(), "VOICE-CHECK-SECRET")
}
