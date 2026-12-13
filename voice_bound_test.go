package main

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// R3-1 (blind H-C2 F2 round 2 M1 and I-R2b): round 2's GetBody let net/http
// send the speech request again as often as its own loops do. A service
// that turns every new HTTP/2 connection away (GOAWAY) once it has read the
// request's body had the audio sent hundreds of times a second until the
// call's deadline, each time over a new TLS connection and after a check
// (net/http's Transport retries such a request with no count); one that
// refuses every stream on a connection it keeps (REFUSED_STREAM) had it sent
// eight times in about a minute. The attempts that send any of the audio are
// now bounded (speechAttempts, 3), counted on each attempt's body's first
// Read; the next attempt's body is refused (errSpeechResentTooOften), and the
// request fails with it.

// turnAwayEvery is an HTTP/2 speech service, over TLS as the httptest
// server's (its certificate, h2 alone), that a raw HTTP/2 speaker serves on
// every connection: once a request's body ended (END_STREAM) it turns the
// request away, with RST_STREAM REFUSED_STREAM on a connection it keeps when
// refuse is set, else with a GOAWAY (last stream 0, NO_ERROR) on that
// connection. It counts the connections, the request heads, every DATA byte,
// and each ended body's DATA bytes, in order.
type turnAwayEvery struct {
	net.Listener
	srv    *httptest.Server
	refuse bool

	conns, heads atomic.Int32
	dataBytes    atomic.Int64

	mu     sync.Mutex
	bodies []int64 // each ended body's DATA bytes
	open   []net.Conn
	served sync.WaitGroup
}

func (l *turnAwayEvery) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return c, err
		}
		l.conns.Add(1)
		l.mu.Lock()
		l.open = append(l.open, c)
		l.served.Add(1)
		l.mu.Unlock()
		go func() {
			defer l.served.Done()
			l.speak(c)
		}()
	}
}

func (l *turnAwayEvery) speak(c net.Conn) {
	defer func() { _ = c.Close() }()
	tc := tls.Server(c, l.srv.TLS)
	preface := make([]byte, len(h2Preface))
	if _, err := io.ReadFull(tc, preface); err != nil || string(preface) != h2Preface {
		return
	}
	if writeH2Frame(tc, 0x4, 0, 0, nil) != nil { // SETTINGS, none set
		return
	}
	streamBytes := map[uint32]int64{}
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
		case typ == 0x1: // HEADERS: a request's head
			l.heads.Add(1)
		case typ == 0x0: // DATA, less its padding
			n := len(payload)
			if flags&0x8 != 0 && n > 0 {
				n -= 1 + int(payload[0])
			}
			l.dataBytes.Add(int64(n))
			streamBytes[stream] += int64(n)
			if flags&0x1 == 0 {
				break
			}
			l.mu.Lock()
			l.bodies = append(l.bodies, streamBytes[stream])
			l.mu.Unlock()
			if l.refuse {
				code := make([]byte, 4)
				binary.BigEndian.PutUint32(code, 0x7) // REFUSED_STREAM
				err = writeH2Frame(tc, 0x3, 0, stream, code)
			} else {
				err = writeH2Frame(tc, 0x7, 0, 0, make([]byte, 8))
			}
		}
		if err != nil {
			return
		}
	}
}

// ended is every ended body's DATA bytes, in order.
func (l *turnAwayEvery) ended() []int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]int64(nil), l.bodies...)
}

// installTurnAwayEvery makes a turnAwayEvery b's speech service, over
// HTTP/2, with a client that follows no redirect, as the bot's; Telegram's
// downloads as voiceStubs has them.
func installTurnAwayEvery(t *testing.T, b *Bot, refuse bool) *turnAwayEvery {
	t.Helper()
	(&voiceStubs{text: transcript}).install(t, b, b.tgBot.(*MockTelegramClient))
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	l := &turnAwayEvery{Listener: srv.Listener, srv: srv, refuse: refuse}
	srv.Listener = l
	srv.EnableHTTP2 = true
	srv.StartTLS()
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.ForceAttemptHTTP2 = true
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		srv.Close()
		l.mu.Lock()
		for _, c := range l.open {
			_ = c.Close()
		}
		l.mu.Unlock()
		l.served.Wait()
	})
	b.sttURL, b.mediaHTTP = srv.URL, &http.Client{Transport: loopbackOnly{next: tr}, CheckRedirect: refuseRedirect}
	return l
}

// assertThreeWholeBodies asserts that exactly three of the request's
// bodies reached the service whole (each read to its end, END_STREAM, the
// same length), and not a byte of any other.
func assertThreeWholeBodies(t *testing.T, l *turnAwayEvery) {
	t.Helper()
	bodies := l.ended()
	require.Len(t, bodies, 3, "the audio sent three times: the first attempt, and two sent again")
	assert.Positive(t, bodies[0])
	for _, n := range bodies[1:] {
		assert.Equal(t, bodies[0], n, "each time whole")
	}
	assert.Equal(t, 3*bodies[0], l.dataBytes.Load(), "and none of a fourth")
}

// R3-1's red, the blind reviewer's P3 ported: every new HTTP/2 connection
// is turned away (GOAWAY) once the request's body is read. net/http's
// Transport sends the request again at once, on a new connection, with no
// count (transport.go:741-744, :764-768 in Go 1.27.4). The audio goes out
// three times, whole; the fourth attempt's body is refused on its first
// Read, its check not asked; transcribeVoice returns errSpeechResentTooOften
// as it is, long before the call's deadline. At f5d8ffb the request went on
// until that deadline (the reviewer's P3: 688 to 1,799 attempts in 3 s).
func TestVoice_ASpeechRequestEveryConnectionTurnsAwaySendsItsAudioThreeTimesAtMost(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfoLocked(t)
	_ = captureErrorsLocked(t)
	svc := installTurnAwayEvery(t, b, false)
	var asks atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	start := time.Now()
	got, err := b.transcribeVoice(ctx, "voice-file", time.Second, func() error { asks.Add(1); return nil })
	took := time.Since(start)
	assert.Empty(t, got)
	assert.Same(t, errSpeechResentTooOften, err, "the bound's refusal, as it is")
	assert.Less(t, took, 2*time.Second, "ended by the bound, not the deadline")
	assert.EqualValues(t, 4, asks.Load(), "asked before the request, then on the three attempts' bodies: not for the fourth")
	assertThreeWholeBodies(t, svc)
	assert.EqualValues(t, 4, svc.conns.Load(), "a new connection for each attempt")
}

// R3-1's red, through the voice handler: the same service. The note is
// live, so the bound's refusal is a failed transcription, as at 70e77df when
// the request failed: "Error transcribing" is logged, and its sender gets
// "Sorry, I couldn't understand your voice message." once; no transcript is
// stored, and no turn starts. Its audio went to the service three times.
func TestVoice_ANoteEveryConnectionTurnsAwayIsAFailedTranscription(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	_ = captureInfoLocked(t)
	errs := captureErrorsLocked(t)
	svc := installTurnAwayEvery(t, b, false)
	message, to := voiceMessage(123, 40), replyTarget{chatID: 123}
	b.getOrCreateChatMemory(to.conv())
	userMsg, err := b.storeIncoming(message, to, b.incomingMessage(message, to))
	require.NoError(t, err)
	before := turnsStarted(b)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	b.handleVoiceMessage(ctx, message, userMsg, to, 123, "owner", "", "", false, "", 0)
	waitAllIdle(t, b)

	assert.Equal(t, []string{"Sorry, I couldn't understand your voice message."}, sentTexts(tg.sent), "the notice, once")
	assert.Equal(t, 1, strings.Count(errs.String(), "Error transcribing voice message from user 123: "+errSpeechResentTooOften.Error()),
		"the bound's refusal, logged as a failed transcription")
	assert.False(t, storedAnywhere(t, b, transcript), "no transcript is stored")
	assert.Equal(t, before, turnsStarted(b), "no turn starts")
	assert.Empty(t, stub.requestBetas())
	assertThreeWholeBodies(t, svc)
}

// R3-1 (the blind reviewer's I-R2b): a service that refuses every stream
// (REFUSED_STREAM) once its body is read, on a connection it keeps. HTTP/2
// sends the request again on it, at once and then after 1 s and 2 s
// (internal/http2/transport.go:424-447): the third resend's body is
// refused by the bound, so the audio went out three times and the call
// ends after about 3 s, where at f5d8ffb it was sent eight times in about
// 64 s.
func TestVoice_ASpeechRequestWhoseStreamsAreRefusedSendsItsAudioThreeTimesAtMost(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfoLocked(t)
	_ = captureErrorsLocked(t)
	svc := installTurnAwayEvery(t, b, true)
	var asks atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	got, err := b.transcribeVoice(ctx, "voice-file", time.Second, func() error { asks.Add(1); return nil })
	assert.Empty(t, got)
	assert.Same(t, errSpeechResentTooOften, err, "the bound's refusal, as it is")
	assert.EqualValues(t, 4, asks.Load(), "asked before the request, then on the three attempts' bodies")
	assertThreeWholeBodies(t, svc)
	assert.EqualValues(t, 1, svc.conns.Load(), "all on the connection it keeps")
}

// R3-1's bound on the check itself, its bodies read as net/http reads them:
// the request's first body, then one for each GetBody call. Each body counts
// one attempt, on its first Read; a body made but never read (net/http's
// HTTP/2 retry makes one it drops when its Transport rewinds instead) counts
// none. The fourth attempt is refused with errSpeechResentTooOften, its
// check not asked, and so is every later Read, of any body. An earlier
// refusal or panic wins: the bound changes nothing for a check that refused.
// The bound's error is no clear's.
func TestVoice_TheSpeechRequestsAttemptsAreCountedByTheBodiesRead(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	audio := []byte("the note's multipart body")
	read := func(body *liveBody) ([]byte, error) { return io.ReadAll(body) }
	assert.False(t, errors.Is(errSpeechResentTooOften, errPhotoCleared), "no clear's or deletion's refusal")
	assert.False(t, errors.Is(errSpeechResentTooOften, errVoiceCheckPanicked))

	t.Run("three attempts pass, the fourth is refused, unasked", func(t *testing.T) {
		var asks atomic.Int32
		check := &speechCheck{live: func() error { asks.Add(1); return nil }}
		for i := range speechAttempts {
			got, err := read(check.body(audio))
			require.NoError(t, err, "attempt %d", i+1)
			assert.Equal(t, audio, got, "attempt %d reads the audio whole", i+1)
		}
		fourth := check.body(audio)
		n, err := fourth.Read(make([]byte, 8))
		assert.Zero(t, n)
		assert.Same(t, errSpeechResentTooOften, err, "the fourth attempt's first Read")
		n, err = fourth.Read(make([]byte, 8))
		assert.Zero(t, n, "nor on a later Read of its body")
		assert.Same(t, errSpeechResentTooOften, err)
		_, err = read(check.body(audio))
		assert.Same(t, errSpeechResentTooOften, err, "nor any later attempt's")
		assert.EqualValues(t, speechAttempts, asks.Load(), "live asked for the three attempts alone")
		assert.Same(t, errSpeechResentTooOften, check.refusal(), "kept, for transcribeVoice to return")
	})

	t.Run("a body never read counts nothing", func(t *testing.T) {
		var asks atomic.Int32
		check := &speechCheck{live: func() error { asks.Add(1); return nil }}
		bodies := []*liveBody{check.body(audio)}
		for range 2 * speechAttempts { // as GetBody makes them, twice an attempt on HTTP/2's GOAWAY path
			bodies = append(bodies, check.body(audio))
		}
		for _, i := range []int{0, 2, 4} { // the first, then the rewound body of each resend
			got, err := read(bodies[i])
			require.NoError(t, err, "body %d", i)
			assert.Equal(t, audio, got)
		}
		_, err := read(bodies[6])
		assert.Same(t, errSpeechResentTooOften, err, "the fourth body read")
		assert.EqualValues(t, speechAttempts, asks.Load())
	})

	t.Run("a body read in pieces counts once", func(t *testing.T) {
		var asks atomic.Int32
		check := &speechCheck{live: func() error { asks.Add(1); return nil }}
		body := check.body(audio)
		p := make([]byte, 4)
		for range 3 {
			n, err := body.Read(p)
			require.NoError(t, err)
			assert.Equal(t, 4, n)
		}
		assert.EqualValues(t, 1, asks.Load())
		for range speechAttempts - 1 {
			_, err := read(check.body(audio))
			require.NoError(t, err)
		}
		_, err := read(check.body(audio))
		assert.Same(t, errSpeechResentTooOften, err)
	})

	for _, how := range []string{"refusal", "panic"} {
		t.Run("an earlier "+how+" wins", func(t *testing.T) {
			_ = captureErrorsLocked(t)
			refusal := fmt.Errorf("test: %w", errItemDeleted)
			var asks atomic.Int32
			check := &speechCheck{b: &Bot{config: BotConfig{ID: "test_bot"}}, live: func() error {
				if asks.Add(1) == 2 {
					if how == "panic" {
						panic("test: in the note's check")
					}
					return refusal
				}
				return nil
			}}
			want := error(refusal)
			if how == "panic" {
				want = errVoiceCheckPanicked
			}
			_, err := read(check.body(audio))
			require.NoError(t, err)
			for range 2 * speechAttempts {
				_, err = read(check.body(audio))
				assert.Same(t, want, err, "every later attempt's, never the bound's")
			}
			assert.EqualValues(t, 2, asks.Load(), "asked no more after it")
			assert.Same(t, want, check.refusal())
		})
	}
}
