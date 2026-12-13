package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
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
	"gorm.io/gorm"
)

// HC2-61: a voice note's last check before its audio went to ElevenLabs
// was made before its speech request was built and sent, and connecting
// can take a while: a clear or a deletion that took the note while the
// request connected did not stop its audio going out. The request's body
// now asks the note's check (transcribeVoice's live) on its first Read,
// once connected and before any byte of the body is sent, and the voice
// handler says nothing of a note the transcription refused so.

// sttWire stands in for ElevenLabs' speech to text behind a listener that
// holds its first connection as it accepts it, until taken is closed, and
// a dial that waits for taken too: what the test does once accepted is
// closed lands after the request connected and before any of its body is
// read. It counts the request's body bytes and its file part's bytes that
// reach the server, whether its body came chunked, and the note's row
// reads (its live check) while the request is under way: from its dial
// until the server has read its body.
type sttWire struct {
	bodyBytes atomic.Int64
	fileBytes atomic.Int64
	chunked   atomic.Bool
	asks      atomic.Int32
	underWay  atomic.Bool
	accepted  chan struct{}
	taken     chan struct{}
	letGoOnce sync.Once
}

// letGo lets the held connection and its dial go on.
func (s *sttWire) letGo() { s.letGoOnce.Do(func() { close(s.taken) }) }

// holdOnAccept is sttWire's listener: its first accepted connection tells
// accepted, then waits for taken.
type holdOnAccept struct {
	net.Listener
	wire *sttWire
	once sync.Once
}

func (l *holdOnAccept) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.once.Do(func() {
			close(l.wire.accepted)
			<-l.wire.taken
		})
	}
	return c, err
}

// installSTTWire is sttWire, as b's speech to text, with Telegram's
// downloads and text to speech as voiceStubs has them (text to speech
// failing). The speech service answers transcript.
func installSTTWire(t *testing.T, b *Bot) *sttWire {
	t.Helper()
	(&voiceStubs{text: transcript}).install(t, b, b.tgBot.(*MockTelegramClient))
	s := &sttWire{accepted: make(chan struct{}), taken: make(chan struct{})}
	t.Cleanup(s.letGo)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.chunked.Store(len(r.TransferEncoding) > 0)
		body, _ := io.ReadAll(r.Body) // what came of it: nothing, when the request failed before its body
		s.bodyBytes.Add(int64(len(body)))
		s.fileBytes.Add(filePartBytes(r, body))
		s.underWay.Store(false)
		_, _ = io.WriteString(w, `{"text":`+jsonString(transcript)+`}`)
	}))
	srv.Listener = &holdOnAccept{Listener: srv.Listener, wire: s}
	srv.Start()
	t.Cleanup(srv.Close)
	b.sttURL = srv.URL
	addr := srv.Listener.Addr().String()
	guard, ok := http.DefaultTransport.(loopbackOnly) // the test binary's: loopback alone
	require.True(t, ok)
	tr := guard.next.(*http.Transport).Clone()
	dial := tr.DialContext
	tr.DialContext = func(ctx context.Context, network, to string) (net.Conn, error) {
		c, err := dial(ctx, network, to)
		if err != nil || to != addr {
			return c, err
		}
		s.underWay.Store(true)
		select {
		case <-s.taken:
			return c, nil
		case <-ctx.Done():
			_ = c.Close()
			return nil, ctx.Err()
		}
	}
	t.Cleanup(tr.CloseIdleConnections)
	b.mediaHTTP = &http.Client{Transport: loopbackOnly{next: tr}, CheckRedirect: refuseRedirect}
	name := "test:stt_wire_asks"
	require.NoError(t, b.db.Callback().Query().After("gorm:query").Register(name, func(db *gorm.DB) {
		if s.underWay.Load() && db.Statement.Table == "messages" && strings.Contains(db.Statement.SQL.String(), "count(") {
			s.asks.Add(1)
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove(name) })
	return s
}

// filePartBytes is how many bytes of the multipart body's file part body
// holds: none, when body holds none of it.
func filePartBytes(r *http.Request, body []byte) int64 {
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return 0
	}
	parts := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	var n int64
	for {
		part, err := parts.NextPart()
		if err != nil {
			return n
		}
		if part.FormName() == "file" {
			got, _ := io.Copy(io.Discard, part)
			n += got
		}
	}
}

// hideRowOnce soft-deletes row id when its result is called, and undoes
// that as a read of the row then finds none (a callback after that count):
// the row reads as gone to that one check, and as there to the next. It is
// how a test has the transcription's check refuse a note the handler's own
// check after it passes.
func hideRowOnce(t *testing.T, b *Bot, id uint) func() {
	t.Helper()
	var armed atomic.Bool
	name := "test:row_back_once_read"
	require.NoError(t, b.db.Callback().Query().After("gorm:query").Register(name, func(db *gorm.DB) {
		n, ok := db.Statement.Dest.(*int64)
		if !ok || *n != 0 || db.Statement.Table != "messages" || len(db.Statement.Vars) == 0 || fmt.Sprint(db.Statement.Vars[0]) != fmt.Sprint(id) {
			return
		}
		if armed.CompareAndSwap(true, false) {
			assert.NoError(t, b.db.Unscoped().Model(&Message{}).Where("id = ?", id).Update("deleted_at", nil).Error)
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove(name) })
	return func() {
		assert.NoError(t, b.db.Delete(&Message{}, id).Error)
		armed.Store(true)
	}
}

// awaitAccepted waits until the speech request connected, bounded.
func awaitAccepted(t *testing.T, wire *sttWire) {
	t.Helper()
	select {
	case <-wire.accepted: // its request connected; none of its body is read yet
	case <-time.After(10 * time.Second):
		t.Fatal("the speech request never connected")
	}
}

// HC2-61's red: the note is cleared, or deleted, once its speech request
// connected (as the speech service accepts the connection), and before any
// of its body is read. None of its body reaches the speech service, no
// transcript is stored, no turn starts, and nothing is said of it. A note
// nothing took is sent whole, with its length (not chunked), its check
// asked once in its request, and answered. At dce4e22 the speech service
// received all of a taken note's audio.
func TestVoice_ANoteTakenAsItsRequestConnectsSendsNoAudio(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, how := range []string{"nothing", "a clear", "a clear whose delete is still to run", "a deletion", "a deletion update"} {
		t.Run(how, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			b, tg := historyTestBot(t, stub)
			_ = captureInfoLocked(t)
			errs := captureErrorsLocked(t)
			wire := installSTTWire(t, b)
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
			awaitAccepted(t, wire)
			voiceGone(t, b, how, to.conv(), message.ID)
			wire.letGo()
			<-done
			waitAllIdle(t, b)

			if how == "nothing" {
				assert.Equal(t, int64(len("OggS")), wire.fileBytes.Load(), "its audio goes to the speech service whole")
				assert.False(t, wire.chunked.Load(), "with its length")
				assert.EqualValues(t, 1, wire.asks.Load(), "its check asked once in its request: on its body's first Read")
				assert.True(t, storedAnywhere(t, b, transcript), "its transcript is stored")
				assert.Len(t, stub.requestBetas(), 1, "it is answered")
				return
			}
			assert.Zero(t, wire.bodyBytes.Load(), "none of its request's body reaches the speech service")
			assert.Zero(t, wire.fileBytes.Load(), "none of its audio")
			assert.False(t, storedAnywhere(t, b, transcript), "no transcript is stored")
			assert.Equal(t, before, turnsStarted(b), "no turn starts for it")
			assert.Empty(t, stub.requestBetas())
			for _, m := range tg.sent() {
				assert.Equal(t, "Your chat history has been cleared.", m.Text, "nothing is said of the note")
			}
			assert.NotContains(t, errs.String(), "Error transcribing", "its refusal is no transcription error")
		})
	}
}

// HC2-61's guard: the transcription refuses the note (its live check
// fails, once its audio is downloaded, or as its request starts to send
// the audio) while the handler's own check after it passes (hideRowOnce:
// the note's row reads as gone to the transcription's check alone). Such a
// refusal is a note a clear or a deletion took, never one ElevenLabs could
// not understand: nothing is said, and the log tells it with an Info line.
// At dce4e22 the first case said "Sorry, I couldn't understand your voice
// message.", and the second sent the note's audio.
func TestVoice_ANoteItsTranscriptionRefusesGetsNoNotice(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, when := range []string{"once downloaded", "as its request starts to send"} {
		t.Run(when, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			b, tg := historyTestBot(t, stub)
			logged := captureInfoLocked(t)
			errs := captureErrorsLocked(t)
			wire := installSTTWire(t, b)
			message, to := voiceMessage(123, 40), replyTarget{chatID: 123}
			b.getOrCreateChatMemory(to.conv())
			userMsg, err := b.storeIncoming(message, to, b.incomingMessage(message, to))
			require.NoError(t, err)
			hide := hideRowOnce(t, b, userMsg.ID)
			if when == "once downloaded" {
				tgMock := b.tgBot.(*MockTelegramClient)
				download := tgMock.GetFileFunc
				tgMock.GetFileFunc = func(ctx context.Context, p *bot.GetFileParams) (*models.File, error) {
					hide()
					return download(ctx, p)
				}
			}
			before := turnsStarted(b)
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleVoiceMessage(context.Background(), message, userMsg, to, 123, "owner", "", "", false, "", 0)
			}()
			if when == "as its request starts to send" {
				awaitAccepted(t, wire)
				hide()
				wire.letGo()
			}
			<-done
			waitAllIdle(t, b)

			for _, m := range tg.sent() {
				assert.NotContains(t, m.Text, "couldn't understand", "no notice for a note its transcription refused")
			}
			assert.NotContains(t, errs.String(), "Error transcribing", "nor an error logged")
			assert.Contains(t, logged.String(), fmt.Sprintf("voice note %d in chat %v not transcribed", userMsg.ID, to.conv()), "an Info line tells it")
			assert.Zero(t, wire.fileBytes.Load(), "none of its audio is sent")
			assert.False(t, storedAnywhere(t, b, transcript), "no transcript is stored")
			assert.Equal(t, before, turnsStarted(b), "no turn starts for it")
			assert.Empty(t, stub.requestBetas())
		})
	}
}
