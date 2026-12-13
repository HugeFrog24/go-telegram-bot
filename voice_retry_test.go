package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// R2-2 (scoped H-C2 F2 S2): HC2-61's body (liveBody) gave the speech
// request no GetBody, where the *bytes.Buffer it replaced had one, so
// net/http could no longer send the request again: on a reused connection
// that failed before writing anything (HTTP/1.1), nor on HTTP/2's GOAWAY
// or REFUSED_STREAM. A note that would have been transcribed got "couldn't
// understand". The request's GetBody now makes a fresh body over the same
// audio, which asks the note's check again on its own first Read; the
// attempts share where a refusal is kept, so transcribeVoice returns it as
// it is, whichever attempt it came from. R3-1 bounds the attempts that send
// any of the audio at three (speechAttempts: voice_bound_test.go).

// breakableConn is a connection whose every Write fails, writing nothing,
// once it is broken: a kept-alive connection the server dropped, found dead
// only as the next request is written to it.
type breakableConn struct {
	net.Conn
	broken atomic.Bool
}

func (c *breakableConn) Write(p []byte) (int, error) {
	if c.broken.Load() {
		return 0, errors.New("test: the connection is dead")
	}
	return c.Conn.Write(p)
}

// retrySTT is a speech service over HTTP/1.1 whose connections, as the
// bot dials them, the test can break (breakAll). It counts the requests
// whose head reached it, those it finished reading, their body bytes and
// their file part's bytes, whether a body came chunked, and the dials;
// onDial, when set, is told of each dial, with its number, before it
// connects. addr is its address.
type retrySTT struct {
	addr      string
	requests  atomic.Int32
	handled   atomic.Int32
	bodyBytes atomic.Int64
	fileBytes atomic.Int64
	chunked   atomic.Bool
	dials     atomic.Int32
	onDial    atomic.Pointer[func(n int32)]

	mu    sync.Mutex
	conns []*breakableConn
}

// installRetrySTT is retrySTT, as b's speech to text, with Telegram's
// downloads and text to speech as voiceStubs has them. It answers
// transcript.
func installRetrySTT(t *testing.T, b *Bot) *retrySTT {
	t.Helper()
	(&voiceStubs{text: transcript}).install(t, b, b.tgBot.(*MockTelegramClient))
	s := &retrySTT{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests.Add(1)
		defer s.handled.Add(1)
		if len(r.TransferEncoding) > 0 {
			s.chunked.Store(true)
		}
		body, _ := io.ReadAll(r.Body) // what came of it: nothing, when the request failed before its body
		s.bodyBytes.Add(int64(len(body)))
		s.fileBytes.Add(filePartBytes(r, body))
		_, _ = io.WriteString(w, `{"text":`+jsonString(transcript)+`}`)
	}))
	t.Cleanup(srv.Close)
	b.sttURL = srv.URL
	s.addr = srv.Listener.Addr().String()
	guard, ok := http.DefaultTransport.(loopbackOnly) // the test binary's: loopback alone
	require.True(t, ok)
	tr := guard.next.(*http.Transport).Clone()
	dial := tr.DialContext
	tr.DialContext = func(ctx context.Context, network, to string) (net.Conn, error) {
		if to != s.addr {
			return dial(ctx, network, to)
		}
		n := s.dials.Add(1)
		if f := s.onDial.Load(); f != nil {
			(*f)(n)
		}
		c, err := dial(ctx, network, to)
		if err != nil {
			return c, err
		}
		bc := &breakableConn{Conn: c}
		s.mu.Lock()
		s.conns = append(s.conns, bc)
		s.mu.Unlock()
		return bc, nil
	}
	t.Cleanup(tr.CloseIdleConnections)
	b.mediaHTTP = &http.Client{Transport: loopbackOnly{next: tr}, CheckRedirect: refuseRedirect}
	return s
}

// warmAndBreak transcribes a note whose check passes, so the request's
// connection is kept alive, idle, for the next; then breaks it, and starts
// the counts again (the dials go on counting).
func (s *retrySTT) warmAndBreak(t *testing.T, b *Bot) {
	t.Helper()
	idle := make(chan struct{}, 1)
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		PutIdleConn: func(err error) {
			if err == nil {
				select {
				case idle <- struct{}{}:
				default:
				}
			}
		},
	})
	got, err := b.transcribeVoice(ctx, "voice-file", time.Second, func() error { return nil })
	require.NoError(t, err)
	require.Equal(t, transcript, got)
	select {
	case <-idle: // kept alive: the next request is sent on it first
	case <-time.After(10 * time.Second):
		t.Fatal("the speech request's connection was never kept alive")
	}
	s.mu.Lock()
	for _, c := range s.conns {
		c.broken.Store(true)
	}
	s.mu.Unlock()
	s.requests.Store(0)
	s.handled.Store(0)
	s.bodyBytes.Store(0)
	s.fileBytes.Store(0)
	s.chunked.Store(false)
}

// awaitHandled waits until n requests reached the speech service and it
// finished reading each, bounded.
func (s *retrySTT) awaitHandled(t *testing.T, n int32) {
	t.Helper()
	require.Eventually(t, func() bool { return s.requests.Load() == n && s.handled.Load() == n }, 10*time.Second, 5*time.Millisecond,
		"the speech service never had and read %d requests", n)
}

// awaitHead waits until a request's head reached the speech service,
// bounded: what the check does then comes after it.
func (s *retrySTT) awaitHead() {
	for deadline := time.Now().Add(10 * time.Second); s.requests.Load() == 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
}

// R2-2's red, the scoped reviewer's P3 ported: the speech request goes
// first on a kept-alive connection that turns out dead, writing nothing.
// net/http sends it again on a new connection, and the note is
// transcribed: its audio sent whole, once, with its length; its check
// asked before the request and on the body the second attempt read (the
// first attempt read none of its own). At 70e77df the request failed
// there, unsent again.
func TestVoice_ASpeechRequestOnADeadReusedConnectionIsSentAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfoLocked(t)
	_ = captureErrorsLocked(t)
	stt := installRetrySTT(t, b)
	stt.warmAndBreak(t, b)
	var asks atomic.Int32
	var mu sync.Mutex
	var reused []bool
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			if info.Conn.RemoteAddr().String() != stt.addr {
				return // the note's download
			}
			mu.Lock()
			defer mu.Unlock()
			reused = append(reused, info.Reused)
		},
	})

	got, err := b.transcribeVoice(ctx, "voice-file", time.Second, func() error { asks.Add(1); return nil })
	require.NoError(t, err, "sent again, on a new connection")
	assert.Equal(t, transcript, got)
	mu.Lock()
	assert.Equal(t, []bool{true, false}, reused, "first on the kept-alive connection, then on a new one")
	mu.Unlock()
	assert.EqualValues(t, 2, stt.dials.Load(), "one new connection, for the second attempt")
	stt.awaitHandled(t, 1) // the dead connection's attempt never reached the service
	assert.Equal(t, int64(len("OggS")), stt.fileBytes.Load(), "its audio, whole, once")
	assert.False(t, stt.chunked.Load(), "with its length")
	assert.EqualValues(t, 2, asks.Load(), "asked before the request, and on the second attempt's body: once per attempt that read its body")
}

// R2-2's red: the request is sent again as in the test above, and its
// check refuses the note on the second attempt's body (the first read none
// of its own), once that attempt's head reached the service. None of the
// audio is sent on any attempt, and transcribeVoice returns the refusal as
// it is, kept where the attempts share it. At 70e77df the request was not
// sent again, and failed with net/http's own error.
func TestVoice_ARetriedSpeechRequestWhoseCheckRefusesSendsNoAudio(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfoLocked(t)
	_ = captureErrorsLocked(t)
	stt := installRetrySTT(t, b)
	stt.warmAndBreak(t, b)
	refusal := fmt.Errorf("test: %w", errItemDeleted)
	var asks atomic.Int32
	live := func() error {
		if asks.Add(1) == 2 { // the second attempt's body: the note taken by then
			stt.awaitHead()
			return refusal
		}
		return nil
	}

	got, err := b.transcribeVoice(context.Background(), "voice-file", 5*time.Second, live)
	assert.Empty(t, got)
	assert.Same(t, refusal, err, "the refusal, as it is")
	assert.EqualValues(t, 2, asks.Load())
	assert.EqualValues(t, 2, stt.dials.Load(), "sent again, on a new connection")
	stt.awaitHandled(t, 1) // its head, once
	assert.Zero(t, stt.bodyBytes.Load(), "none of its body reaches the service, on any attempt")
}

// R2-2's red, through the voice handler: the note is taken as its request
// is sent again (as the second attempt connects), and the handler's own
// check after the transcription passes (hideRowOnce). Nothing is said of
// the note, no transcript is stored, no turn starts, none of its audio is
// sent, and an Info line tells it. At 70e77df the request was not sent
// again, and the note got "Sorry, I couldn't understand your voice
// message.".
func TestVoice_ANoteTakenAsItsRequestIsSentAgainGetsNoNotice(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	logged := captureInfoLocked(t)
	errs := captureErrorsLocked(t)
	stt := installRetrySTT(t, b)
	stt.warmAndBreak(t, b)
	message, to := voiceMessage(123, 40), replyTarget{chatID: 123}
	b.getOrCreateChatMemory(to.conv())
	userMsg, err := b.storeIncoming(message, to, b.incomingMessage(message, to))
	require.NoError(t, err)
	hide := hideRowOnce(t, b, userMsg.ID)
	onDial := func(n int32) {
		if n == 2 { // the second attempt's connection
			hide()
		}
	}
	stt.onDial.Store(&onDial)
	before := turnsStarted(b)

	b.handleVoiceMessage(context.Background(), message, userMsg, to, 123, "owner", "", "", false, "", 0)
	waitAllIdle(t, b)

	assert.EqualValues(t, 2, stt.dials.Load(), "its request was sent again, on a new connection")
	assert.Empty(t, tg.sent(), "nothing is said of the note")
	assert.NotContains(t, errs.String(), "Error transcribing", "nor an error logged")
	assert.Contains(t, logged.String(), fmt.Sprintf("voice note %d in chat %v not transcribed", userMsg.ID, to.conv()), "an Info line tells it")
	stt.awaitHandled(t, 1) // the second attempt's head
	assert.Zero(t, stt.fileBytes.Load(), "none of its audio is sent")
	assert.False(t, storedAnywhere(t, b, transcript), "no transcript is stored")
	assert.Equal(t, before, turnsStarted(b), "no turn starts for it")
	assert.Empty(t, stub.requestBetas())
}

// h2Preface is the client's connection preface (RFC 9113, 3.4).
const h2Preface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"

// readH2Frame reads one HTTP/2 frame (RFC 9113, 4.1).
func readH2Frame(r io.Reader) (typ, flags byte, stream uint32, payload []byte, err error) {
	var h [9]byte
	if _, err = io.ReadFull(r, h[:]); err != nil {
		return 0, 0, 0, nil, err
	}
	payload = make([]byte, int(h[0])<<16|int(h[1])<<8|int(h[2]))
	if _, err = io.ReadFull(r, payload); err != nil {
		return 0, 0, 0, nil, err
	}
	return h[3], h[4], binary.BigEndian.Uint32(h[5:]) & 0x7fffffff, payload, nil
}

// writeH2Frame writes one HTTP/2 frame.
func writeH2Frame(w io.Writer, typ, flags byte, stream uint32, payload []byte) error {
	h := []byte{byte(len(payload) >> 16), byte(len(payload) >> 8), byte(len(payload)), typ, flags, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(h[5:], stream)
	_, err := w.Write(append(h, payload...))
	return err
}

// goAwayFirst is an HTTP/2 speech service's listener that serves the first
// connection itself: it speaks HTTP/2 over it far enough to read the first
// request, body and all, and then turns it away with a GOAWAY (last stream
// 0, NO_ERROR), as a server that is shutting down does. Every later
// connection goes to the service. It counts the DATA bytes of the request
// it turned away.
type goAwayFirst struct {
	net.Listener
	srv       *httptest.Server
	once      sync.Once
	served    sync.WaitGroup
	conn      atomic.Pointer[net.Conn]
	dataBytes atomic.Int64
	turned    atomic.Bool
}

func (l *goAwayFirst) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return c, err
	}
	first := false
	l.once.Do(func() { first = true })
	if !first {
		return c, nil
	}
	l.conn.Store(&c)
	l.served.Add(1)
	go func() {
		defer l.served.Done()
		l.turnAway(c)
	}()
	return l.Listener.Accept()
}

// turnAway is the first connection's HTTP/2, over TLS as the service's
// (its certificate, h2 alone).
func (l *goAwayFirst) turnAway(c net.Conn) {
	defer func() { _ = c.Close() }()
	tc := tls.Server(c, l.srv.TLS)
	preface := make([]byte, len(h2Preface))
	if _, err := io.ReadFull(tc, preface); err != nil || string(preface) != h2Preface {
		return
	}
	if writeH2Frame(tc, 0x4, 0, 0, nil) != nil { // SETTINGS, none set
		return
	}
	for {
		typ, flags, stream, payload, err := readH2Frame(tc)
		if err != nil {
			return
		}
		switch {
		case typ == 0x4 && flags&0x1 == 0: // SETTINGS: acknowledged
			err = writeH2Frame(tc, 0x4, 0x1, 0, nil)
		case typ == 0x6 && flags&0x1 == 0: // PING: answered
			err = writeH2Frame(tc, 0x6, 0x1, 0, payload)
		case typ == 0x0: // DATA, less its padding
			n := len(payload)
			if flags&0x8 != 0 && n > 0 {
				n -= 1 + int(payload[0])
			}
			l.dataBytes.Add(int64(n))
			if flags&0x1 != 0 && stream == 1 { // its body ended: GOAWAY, last stream 0, NO_ERROR
				err = writeH2Frame(tc, 0x7, 0, 0, make([]byte, 8))
				l.turned.Store(true)
			}
		}
		if err != nil {
			return
		}
	}
}

// close closes the first connection, if it came, and waits for its server.
func (l *goAwayFirst) close() {
	if c := l.conn.Load(); c != nil {
		_ = (*c).Close()
	}
	l.served.Wait()
}

// R2-2 over HTTP/2: the speech service turns the request's first
// connection away (GOAWAY) once it has its body. net/http sends the
// request again on a new connection, with a fresh body from GetBody, which
// asks the check again: a check that passes has the note transcribed,
// over HTTP/2, its body whole; one that refuses then (once that attempt's
// head reached the service) has none of the body reach it, and its refusal
// returned as it is. At 70e77df neither was sent again ("define
// Request.GetBody").
func TestVoice_ASpeechRequestAnHTTP2ServerTurnsAwayIsSentAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, how := range []string{"its check passes", "its check refuses"} {
		t.Run(how, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureInfoLocked(t)
			_ = captureErrorsLocked(t)
			(&voiceStubs{text: transcript}).install(t, b, b.tgBot.(*MockTelegramClient))
			var requests, handled atomic.Int32
			var bodyBytes, contentLength atomic.Int64
			var proto atomic.Value
			headSeen := make(chan struct{})
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 {
					close(headSeen)
				}
				defer handled.Add(1)
				proto.Store(r.Proto)
				contentLength.Store(r.ContentLength)
				body, _ := io.ReadAll(r.Body)
				bodyBytes.Add(int64(len(body)))
				_, _ = io.WriteString(w, `{"text":`+jsonString(transcript)+`}`)
			}))
			first := &goAwayFirst{Listener: srv.Listener, srv: srv}
			srv.Listener = first
			srv.EnableHTTP2 = true
			srv.StartTLS()
			t.Cleanup(srv.Close)
			t.Cleanup(first.close)
			tr := srv.Client().Transport.(*http.Transport).Clone()
			tr.ForceAttemptHTTP2 = true
			t.Cleanup(tr.CloseIdleConnections)
			b.sttURL, b.mediaHTTP = srv.URL, &http.Client{Transport: loopbackOnly{next: tr}, CheckRedirect: refuseRedirect}
			refusal := fmt.Errorf("test: %w", errItemDeleted)
			var asks atomic.Int32
			live := func() error {
				if asks.Add(1) == 3 && how == "its check refuses" { // the body of the attempt sent again
					select {
					case <-headSeen:
					case <-time.After(10 * time.Second):
					}
					return refusal
				}
				return nil
			}

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			got, err := b.transcribeVoice(ctx, "voice-file", 10*time.Second, live)
			require.True(t, first.turned.Load(), "the first connection turned the request away")
			assert.Positive(t, first.dataBytes.Load(), "with its body sent there: that attempt's check passed")
			assert.EqualValues(t, 3, asks.Load(), "asked before the request, then on each attempt's body")
			require.Eventually(t, func() bool { return handled.Load() == requests.Load() }, 10*time.Second, 5*time.Millisecond)
			assert.EqualValues(t, 1, requests.Load(), "sent again, once, to the service")
			assert.Equal(t, "HTTP/2.0", proto.Load())
			if how == "its check refuses" {
				assert.Empty(t, got)
				assert.Same(t, refusal, err, "the refusal, as it is")
				assert.Zero(t, bodyBytes.Load(), "none of its body reaches the service")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, transcript, got)
			assert.Equal(t, first.dataBytes.Load(), bodyBytes.Load(), "the same body, whole")
			assert.Equal(t, contentLength.Load(), bodyBytes.Load(), "with its length")
		})
	}
}

// protoSTT is a speech service over HTTP/1.1 or HTTP/2 (httptest, with
// TLS for HTTP/2) that tells when the first request's head reached it
// (headSeen), and counts the requests, those it finished reading, and
// their body bytes.
type protoSTT struct {
	headSeen  chan struct{}
	seenOnce  sync.Once
	requests  atomic.Int32
	handled   atomic.Int32
	bodyBytes atomic.Int64
}

// installProtoSTT is protoSTT, as b's speech to text, with Telegram's
// downloads as voiceStubs has them.
func installProtoSTT(t *testing.T, b *Bot, h2 bool) *protoSTT {
	t.Helper()
	(&voiceStubs{text: transcript}).install(t, b, b.tgBot.(*MockTelegramClient))
	s := &protoSTT{headSeen: make(chan struct{})}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests.Add(1)
		defer s.handled.Add(1)
		s.seenOnce.Do(func() { close(s.headSeen) })
		body, _ := io.ReadAll(r.Body)
		s.bodyBytes.Add(int64(len(body)))
		_, _ = io.WriteString(w, `{"text":`+jsonString(transcript)+`}`)
	}))
	var tr *http.Transport
	if h2 {
		srv.EnableHTTP2 = true
		srv.StartTLS()
		tr = srv.Client().Transport.(*http.Transport).Clone()
		tr.ForceAttemptHTTP2 = true
	} else {
		srv.Start()
		tr = http.DefaultTransport.(loopbackOnly).next.(*http.Transport).Clone()
	}
	t.Cleanup(srv.Close)
	t.Cleanup(tr.CloseIdleConnections)
	b.sttURL, b.mediaHTTP = srv.URL, &http.Client{Transport: loopbackOnly{next: tr}, CheckRedirect: refuseRedirect}
	return s
}

// R2-1 and R2-2's pin, the blind reviewer's V2 ported: the check refuses,
// or panics, on the body's first Read, once the request's head reached the
// service, over HTTP/1.1 and HTTP/2. None of the body reaches the service,
// the request is not sent again (GetBody serves only the retries net/http
// makes of a request that failed before its body, or that the server
// turned away), and transcribeVoice returns the refusal, or the panic's
// error, as it is. It passes at 70e77df, but for the panic (HTTP/1.1 and
// HTTP/2 alike), which killed the test binary there.
func TestVoice_ARefusedSpeechRequestSendsNoAudioAndIsNotSentAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, proto := range []string{"HTTP/1.1", "HTTP/2"} {
		for _, what := range []string{"a refusal", "a panic"} {
			t.Run(proto+", "+what, func(t *testing.T) {
				b, _ := historyTestBot(t, nil)
				_ = captureInfoLocked(t)
				errs := captureErrorsLocked(t)
				stt := installProtoSTT(t, b, proto == "HTTP/2")
				refusal := fmt.Errorf("test: %w", errItemDeleted)
				var asks atomic.Int32
				live := func() error {
					if asks.Add(1) == 1 {
						return nil // transcribeVoice's own check, before the request
					}
					select {
					case <-stt.headSeen:
					case <-time.After(10 * time.Second):
					}
					if what == "a panic" {
						panic("test: VOICE-CHECK-SECRET in the note's check")
					}
					return refusal
				}

				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				got, err := b.transcribeVoice(ctx, "voice-file", 10*time.Second, live)
				assert.Empty(t, got)
				want := error(refusal)
				if what == "a panic" {
					want = errVoiceCheckPanicked
					assert.Equal(t, 1, strings.Count(errs.String(), "PANIC recovered in voice note check: string"), "the panic logged once")
					assert.NotContains(t, errs.String(), "VOICE-CHECK-SECRET")
				}
				assert.Same(t, want, err, "returned as it is")
				assert.EqualValues(t, 2, asks.Load())
				require.Eventually(t, func() bool { return stt.handled.Load() == stt.requests.Load() }, 10*time.Second, 5*time.Millisecond)
				assert.EqualValues(t, 1, stt.requests.Load(), "not sent again")
				assert.Zero(t, stt.bodyBytes.Load(), "none of its body reaches the service")
			})
		}
	}
}

// earlySTT is a speech service that answers 401 as soon as it has a
// request's head, without reading its body: over HTTP/1.1 a raw server,
// which then reads what comes of the body, counting it, and closes the
// connection; over HTTP/2 httptest, whose handler returns at once.
// answered is told of each answer; conns is the HTTP/1.1 server's
// connections, each done once it read what came of its body.
type earlySTT struct {
	answered  chan struct{}
	bodyBytes atomic.Int64
	accepting sync.WaitGroup
	conns     sync.WaitGroup
}

func installEarlySTT(t *testing.T, b *Bot, h2 bool) *earlySTT {
	t.Helper()
	(&voiceStubs{text: transcript}).install(t, b, b.tgBot.(*MockTelegramClient))
	s := &earlySTT{answered: make(chan struct{}, 16)}
	if h2 {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "no key", http.StatusUnauthorized)
			w.(http.Flusher).Flush()
			s.answered <- struct{}{}
		}))
		srv.EnableHTTP2 = true
		srv.StartTLS()
		t.Cleanup(srv.Close)
		tr := srv.Client().Transport.(*http.Transport).Clone()
		tr.ForceAttemptHTTP2 = true
		t.Cleanup(tr.CloseIdleConnections)
		b.sttURL, b.mediaHTTP = srv.URL, &http.Client{Transport: loopbackOnly{next: tr}, CheckRedirect: refuseRedirect}
		return s
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s.accepting.Add(1)
	go func() {
		defer s.accepting.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.conns.Add(1)
			go func() {
				defer s.conns.Done()
				defer func() { _ = c.Close() }()
				r := bufio.NewReader(c)
				length := 0
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(k, "Content-Length") {
						length, _ = strconv.Atoi(strings.TrimSpace(v))
					}
					if line == "\r\n" {
						break
					}
				}
				_, _ = io.WriteString(c, "HTTP/1.1 401 Unauthorized\r\nContent-Length: 6\r\n\r\nno key")
				s.answered <- struct{}{}
				n, _ := io.CopyN(io.Discard, r, int64(length))
				s.bodyBytes.Add(n)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		s.accepting.Wait()
		s.conns.Wait()
	})
	tr := http.DefaultTransport.(loopbackOnly).next.(*http.Transport).Clone()
	t.Cleanup(tr.CloseIdleConnections)
	b.sttURL, b.mediaHTTP = "http://"+ln.Addr().String(), &http.Client{Transport: loopbackOnly{next: tr}, CheckRedirect: refuseRedirect}
	return s
}

// R2-2's pin, the blind reviewer's V4 ported: the service answers 401 as
// soon as it has the request's head, before reading its body, while the
// check, on the body's first Read, refuses the note. What transcribeVoice
// returns is the refusal or that answer (the blind reviewer's I2), never a
// transcript, the check asked no more than before the request and on the
// body; over HTTP/1.1, where the service reads what comes of the body,
// none of it does. It passes at 70e77df.
func TestVoice_AnEarlyAnswerToARefusedSpeechRequestGetsNoAudio(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const runs = 5
	for _, proto := range []string{"HTTP/1.1", "HTTP/2"} {
		t.Run(proto, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureInfoLocked(t)
			_ = captureErrorsLocked(t)
			stt := installEarlySTT(t, b, proto == "HTTP/2")
			refusal := fmt.Errorf("test: %w", errItemDeleted)
			for range runs {
				var asks atomic.Int32
				live := func() error {
					if asks.Add(1) == 1 {
						return nil
					}
					select {
					case <-stt.answered:
					case <-time.After(5 * time.Second):
					}
					time.Sleep(20 * time.Millisecond) // the answer on its way back meanwhile
					return refusal
				}
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				got, err := b.transcribeVoice(ctx, "voice-file", 10*time.Second, live)
				cancel()
				assert.Empty(t, got)
				if !errors.Is(err, refusal) {
					assert.ErrorContains(t, err, "elevenlabs STT error: status 401", "the refusal or the service's answer")
				}
				assert.LessOrEqual(t, asks.Load(), int32(2), "not sent again")
			}
			if proto == "HTTP/1.1" {
				read := make(chan struct{})
				go func() {
					defer close(read)
					stt.conns.Wait() // each connection read what came of its body
				}()
				select {
				case <-read:
				case <-time.After(10 * time.Second):
					t.Fatal("the service never finished reading what came of the bodies")
				}
				assert.Zero(t, stt.bodyBytes.Load(), "none of the body reaches the service")
			}
		})
	}
}
