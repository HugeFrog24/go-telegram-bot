package main

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// T10 (scoped r3 F7) and blind r4 #6: a disable stops the work through its
// connection that existed when it was applied, and only that: work hooked
// after an enable that came before the disable's stop ran goes on, and work
// from before the disable stops, however soon the enable comes.
func TestBusiness_AQuickReEnableKeepsWorkHookedAfterIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	served := businessConn{userID: testShopID, enabled: true, rights: *fullBusinessRights()}
	disabled := served
	disabled.enabled = false
	b.applyConnectionUpdate("bc1", served, 1)
	before, doneBefore := b.connectionWork(context.Background(), "bc1")
	defer doneBefore()

	b.applyConnectionUpdate("bc1", disabled, 2)
	stopWork := b.takeConnectionWork("bc1")   // the disable is applied; its stop has not run yet
	b.applyConnectionUpdate("bc1", served, 3) // the enable
	after, doneAfter := b.connectionWork(context.Background(), "bc1")
	defer doneAfter()
	stopWork() // the disable's stop of the connection's work

	require.Eventually(t, func() bool { return before.Err() != nil }, 5*time.Second, time.Millisecond,
		"the work from before the disable stops, though the connection is enabled again")
	time.Sleep(50 * time.Millisecond) // a cancellation would reach the later work by now
	assert.NoError(t, after.Err(), "the work hooked after the enable goes on")

	b.applyConnectionUpdate("bc1", disabled, 4)
	b.takeConnectionWork("bc1")()
	require.Eventually(t, func() bool { return after.Err() != nil }, 5*time.Second, time.Millisecond, "a disable still stops it")
}

// infoHook calls also, once, when InfoLogger writes a line containing s.
type infoHook struct {
	s    string
	once sync.Once
	also func()
}

func (h *infoHook) Write(p []byte) (int, error) {
	if strings.Contains(string(p), h.s) {
		h.once.Do(h.also)
	}
	return len(p), nil
}

// Blind r4 #6: a voice note is being transcribed when its connection is
// disabled, and the connection is enabled again while the disable's stop
// runs: the transcription that started before the disable is cancelled
// all the same, so no audio goes to ElevenLabs.
func TestBusiness_AQuickReEnableStillStopsWorkFromBeforeTheDisable(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	mock := b.tgBot.(*MockTelegramClient)
	grantUserScope(t, b, ScopeTTSUse) // customers may use voice here (T8: in a Business chat everyone is an ordinary user)
	release := make(chan struct{})
	(&voiceStubs{text: transcript, release: release}).install(t, b, mock)
	var heard atomic.Int32
	stt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heard.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"text":`+jsonString(transcript)+`}`)
	}))
	t.Cleanup(stt.Close)
	b.sttURL = stt.URL
	var asked atomic.Bool
	inner := mock.GetFileFunc
	mock.GetFileFunc = func(ctx context.Context, p *bot.GetFileParams) (*models.File, error) {
		asked.Store(true)
		return inner(ctx, p)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 5,
			Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
			Voice: &models.Voice{FileID: "voice-file"}}})
	}()
	require.Eventually(t, asked.Load, 5*time.Second, time.Millisecond, "the note is being downloaded")
	// An album buffered through the connection: the disable's stop drops it,
	// and the enable lands then.
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 20, customer, "alb", ""))
	prev := InfoLogger
	InfoLogger = log.New(&infoHook{s: "album in chat", also: func() {
		// The enable, applied as handleBusinessConnection applies it (which
		// would log through this logger, already writing).
		b.applyConnectionUpdate("bc1", businessConn{userID: testShopID, enabled: true, rights: *fullBusinessRights()}, 3)
	}}, "", 0)
	t.Cleanup(func() { InfoLogger = prev })

	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(2, "bc1", testShopID, false))
	require.False(t, b.connectionStopped("bc1"), "the connection was enabled again during the disable's stop")
	close(release)
	<-done
	waitAllIdle(t, b)

	assert.Zero(t, heard.Load(), "no audio went to ElevenLabs after the disable")
	assert.Empty(t, stub.requestBetas())
}

// Scoped r5 S16 (V7): the disable takes the connection's stop as it is
// applied, before its stop runs: work hooked after an enable that lands
// while that stop runs (here, as it drops an album buffered through the
// connection) goes on, while the work from before the disable stops.
func TestBusiness_AnEnableDuringTheDisablesStopKeepsWorkHookedAfterIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	before, doneBefore := b.connectionWork(context.Background(), "bc1")
	defer doneBefore()
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 20, customer, "alb", ""))
	var after context.Context
	doneAfter := context.CancelFunc(func() {})
	prev := InfoLogger
	InfoLogger = log.New(&infoHook{s: "album in chat", also: func() {
		// The enable, applied as handleBusinessConnection applies it (which
		// would log through this logger, already writing), and work hooked
		// after it.
		b.applyConnectionUpdate("bc1", businessConn{userID: testShopID, enabled: true, rights: *fullBusinessRights()}, 3)
		after, doneAfter = b.connectionWork(context.Background(), "bc1")
	}}, "", 0)
	t.Cleanup(func() { InfoLogger = prev })

	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(2, "bc1", testShopID, false))
	defer doneAfter()
	require.NotNil(t, after, "the enable landed while the disable's stop ran")
	require.False(t, b.connectionStopped("bc1"))

	require.Eventually(t, func() bool { return before.Err() != nil }, 5*time.Second, time.Millisecond,
		"the work from before the disable stops")
	time.Sleep(50 * time.Millisecond) // a cancellation would reach the later work by now
	assert.NoError(t, after.Err(), "the work hooked after the enable goes on")
}

// HC2-65 (the batch G digest's probe, its enable sent as Telegram sends it,
// an update of its own): an enable that comes while a disable is being
// applied, here as the disable logs "served=false", before its stop took
// the connection's work, waits until that stop is done
// (handleBusinessConnection holds connUpdatesMu through it): work hooked
// once the enable is applied goes on. At fdd197a the enable was applied at
// once, and the disable's stop then cancelled that work.
func TestBusiness_AnEnableBeforeTheDisablesStopKeepsWorkHookedAfterIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	_ = captureInfo(t)
	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(1, "bc1", testShopID, true))
	var after context.Context
	doneAfter := context.CancelFunc(func() {})
	enabled, hooked := make(chan struct{}), make(chan struct{})
	prev := InfoLogger
	InfoLogger = log.New(&infoHook{s: "served=false", also: func() {
		go func() { // the enable, on an update of its own
			defer close(enabled)
			b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(3, "bc1", testShopID, true))
		}()
		go func() { // work hooked once the enable is applied
			defer close(hooked)
			for deadline := time.Now().Add(5 * time.Second); b.connectionStopped("bc1"); time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					return
				}
			}
			after, doneAfter = b.connectionWork(context.Background(), "bc1")
		}()
		time.Sleep(200 * time.Millisecond) // the disable's apply done, its stop not begun: the window held open
	}}, "", 0)
	t.Cleanup(func() { InfoLogger = prev })

	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(2, "bc1", testShopID, false))
	<-enabled
	<-hooked
	defer doneAfter()
	require.NotNil(t, after, "the enable was applied")
	require.False(t, b.connectionStopped("bc1"), "the connection is enabled")
	time.Sleep(50 * time.Millisecond) // a cancellation would reach the work by now
	assert.NoError(t, after.Err(), "the work hooked after the enable goes on")
}

// HC2-65: an enable that comes while a disable's stop runs (here, as the
// stop drops an album buffered through the connection) is applied only
// once that stop is done, from its apply through its stop
// (handleBusinessConnection holds connUpdatesMu throughout), so nothing the
// enable lets in is stopped by the stop before it; then it is applied, and
// work hooked after it goes on.
func TestBusiness_AnEnableDuringTheDisablesStopIsAppliedOnceItIsDone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t))
	_ = captureInfo(t)
	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(1, "bc1", testShopID, true))
	b.handleUpdate(context.Background(), nil, businessAlbumItem("bc1", 20, customer, "alb", ""))
	enabled := make(chan struct{})
	var appliedDuringStop atomic.Bool
	prev := InfoLogger
	InfoLogger = log.New(&infoHook{s: "album in chat", also: func() {
		go func() { // the enable, on an update of its own
			defer close(enabled)
			b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(3, "bc1", testShopID, true))
		}()
		time.Sleep(200 * time.Millisecond) // the stop held open
		appliedDuringStop.Store(!b.connectionStopped("bc1"))
	}}, "", 0)
	t.Cleanup(func() { InfoLogger = prev })

	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(2, "bc1", testShopID, false))
	<-enabled
	assert.False(t, appliedDuringStop.Load(), "the enable waited for the stop")
	require.False(t, b.connectionStopped("bc1"), "then it was applied")
	after, doneAfter := b.connectionWork(context.Background(), "bc1")
	defer doneAfter()
	time.Sleep(50 * time.Millisecond) // a cancellation would reach the work by now
	assert.NoError(t, after.Err(), "the work hooked after the enable goes on")
}
