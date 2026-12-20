package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Ruling R-e (blind H-A r2 #1, scoped r2 F3): a send whose bytes never left
// the bot is not possibly delivered, however far httptrace saw it go. Its
// WroteRequest fires once the request is in the transport's write buffer,
// before the flush, and fires again on each of the transport's own retries:
// the "written" signal starts afresh with each attempt (GetConn), and a
// failure on the write side of the socket means the request never left
// whole. A connection dropped, or an answer timed out, after the request
// was out stays possibly delivered.

// resetConn is a loopback connection whose writes fail once failWrites is
// set, as a reset socket's do: before any byte reaches the peer, or, with
// partial, after the first few bytes of each write. With bare, the write's
// error is not the socket's *net.OpError (scoped probe Q3's), so only what
// left the connection tells the failure (countWrites).
type resetConn struct {
	net.Conn
	failWrites, partial, bare *atomic.Bool
	written                   *atomic.Int64
}

func (c resetConn) Write(p []byte) (int, error) {
	if !c.failWrites.Load() {
		n, err := c.Conn.Write(p)
		c.written.Add(int64(n))
		return n, err
	}
	n := 0
	if c.partial.Load() {
		n, _ = c.Conn.Write(p[:min(len(p), 16)])
		c.written.Add(int64(n))
	}
	if c.bare.Load() {
		return n, errors.New("probe: broken pipe")
	}
	return n, &net.OpError{Op: "write", Net: "tcp", Err: syscall.ECONNRESET}
}

// countingTelegram stands in for the Bot API: it counts the requests it
// received whole, and answers each ok.
func countingTelegram(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var seen atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		seen.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":777,"date":0,"chat":{"id":8001,"type":"private"}}}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

// resettingDialer dials loopback connections whose writes fail once
// failWrites is set (resetConn), and refuses to dial once failDials is.
type resettingDialer struct {
	failWrites, partial, bare, failDials atomic.Bool
	written                              atomic.Int64
}

func (d *resettingDialer) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	if d.failDials.Load() {
		return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
	}
	c, err := loopbackDialer(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return resetConn{Conn: c, failWrites: &d.failWrites, partial: &d.partial, bare: &d.bare, written: &d.written}, nil
}

// Blind P1 inverted: a send on a fresh connection whose flush fails, not a
// byte of it written, is not delivered.
func TestDelivery_ASendNoByteOfWhichLeftIsNotDelivered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	srv, seen := countingTelegram(t)
	d := &resettingDialer{}
	d.failWrites.Store(true)
	b, _ := setupBotForTest(t, 123)
	b.tgBot = realTelegram(t, srv.URL, 2*time.Second, d.dial)

	got, err := b.deliverTurnText(context.Background(), nil, nil, replyTarget{chatID: customer.ID}, "Open the Farm tab.", newFloodBudget())

	require.Error(t, err)
	require.Zero(t, seen.Load(), "no request reached the server")
	require.Zero(t, d.written.Load(), "not a byte left the bot")
	assert.Empty(t, got.text, "it is not delivered")
	assert.True(t, got.lost)
}

// Blind P2 inverted: a pooled connection's write fails, and the transport's
// own retry on a new connection fails to dial: the send ended in a dial
// failure, and is not delivered, whatever the first attempt's trace said;
// also on a transport whose connections count nothing (the trace starts
// afresh with each attempt's connection).
func TestDelivery_ARetryThatFailsToDialIsNotDelivered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, counted := range []bool{true, false} {
		t.Run(fmt.Sprintf("counted=%v", counted), func(t *testing.T) {
			srv, seen := countingTelegram(t)
			d := &resettingDialer{}
			b, _ := setupBotForTest(t, 123)
			b.tgBot = realTelegram(t, srv.URL, 2*time.Second, d.dial)
			if !counted {
				b.tgBot = uncountedTelegram(t, srv.URL, 2*time.Second, d.dial)
			}
			_, err := b.deliverTurnText(context.Background(), nil, nil, replyTarget{chatID: customer.ID}, "First.", newFloodBudget())
			require.NoError(t, err)
			d.failWrites.Store(true)
			d.failDials.Store(true)

			got, err := b.deliverTurnText(context.Background(), nil, nil, replyTarget{chatID: customer.ID}, "Second.", newFloodBudget())

			require.Error(t, err)
			var op *net.OpError
			require.True(t, errors.As(err, &op) && op.Op == "dial", "the send ended in the retry's dial failure: %v", err)
			require.Equal(t, int64(1), seen.Load(), "the second send never reached the server")
			assert.Empty(t, got.text, "it is not delivered")
		})
	}
}

// uncountedTelegram is realTelegram on a transport whose connections count
// nothing written to them: only the trace and the error tell what left.
func uncountedTelegram(t *testing.T, url string, timeout time.Duration, dial func(ctx context.Context, network, addr string) (net.Conn, error)) TelegramClient {
	t.Helper()
	client := &http.Client{Timeout: timeout, Transport: &http.Transport{DialContext: dial}}
	tg, err := bot.New("123:test", bot.WithServerURL(url), bot.WithSkipGetMe(), bot.WithHTTPClient(time.Minute, telegramHTTP{client: client}))
	require.NoError(t, err)
	return tg
}

// Scoped probe Q3 inverted, on a reused connection and on a fresh one: a
// send whose write fails with nothing written is not delivered, whether the
// transport's retry then fails to dial or there is no retry (a fresh
// connection is never retried), and whether the write's error is the
// socket's or one that does not tell (bare, as the probe's is): nothing left
// the connection. On a transport that counts nothing, the socket's error
// tells it. Every failure here is the dialer's, by script, at once: the
// client's timeout is one no load reaches (I-12), as no send of it waits
// for an answer that does not come; under load, a 2 s one could cut the
// warm-up's send short.
func TestDelivery_NothingWrittenIsNotPossiblyDelivered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const timeout = 30 * time.Second
	cases := []struct{ reused, bare, uncounted bool }{
		{true, false, false}, {false, false, false}, {true, true, false}, {false, true, false},
		{true, false, true}, {false, false, true}, // the socket's error alone tells it
	}
	for _, c := range cases {
		reused := c.reused
		t.Run(fmt.Sprintf("reused=%v bare=%v uncounted=%v", c.reused, c.bare, c.uncounted), func(t *testing.T) {
			srv, seen := countingTelegram(t)
			d := &resettingDialer{}
			d.bare.Store(c.bare)
			b, _ := setupBotForTest(t, 123)
			b.tgBot = realTelegram(t, srv.URL, timeout, d.dial)
			if c.uncounted {
				b.tgBot = uncountedTelegram(t, srv.URL, timeout, d.dial)
			}
			to := replyTarget{chatID: customer.ID}
			want := int64(0)
			if reused {
				_, err := b.deliverTurnText(context.Background(), nil, nil, to, "Warm-up.", newFloodBudget())
				require.NoError(t, err)
				want = 1
			}
			d.failWrites.Store(true)
			d.failDials.Store(reused) // a fresh connection's first write fails; or the redial does

			got, err := b.deliverTurnText(context.Background(), nil, nil, to, "Open the Farm tab.", newFloodBudget())

			require.Error(t, err)
			require.Equal(t, want, seen.Load(), "Telegram never saw the send")
			assert.Empty(t, got.text, "a send none of whose bytes left the bot is not possibly delivered")
		})
	}
}

// Blind P6 inverted, end to end through the bot's own send: the two sends
// that never left are not delivered, and the two whose request went out
// before the connection dropped or the answer timed out are possibly
// delivered.
func TestDelivery_WhatLeftTheBotIsToldFromWhatDidNot(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	deliver := func(t *testing.T, tg TelegramClient) delivered {
		b, _ := setupBotForTest(t, 123)
		b.tgBot = tg
		got, err := b.deliverTurnText(context.Background(), nil, nil, replyTarget{chatID: customer.ID}, "Open the Farm tab.", newFloodBudget())
		require.Error(t, err)
		return got
	}
	t.Run("unflushed", func(t *testing.T) {
		srv, _ := countingTelegram(t)
		d := &resettingDialer{}
		d.failWrites.Store(true)
		assert.Empty(t, deliver(t, realTelegram(t, srv.URL, 2*time.Second, d.dial)).text)
	})
	t.Run("the transport's retry fails to dial", func(t *testing.T) {
		srv, _ := countingTelegram(t)
		d := &resettingDialer{}
		tg := realTelegram(t, srv.URL, 2*time.Second, d.dial)
		_, err := tg.SendMessage(context.Background(), &bot.SendMessageParams{ChatID: customer.ID, Text: "First."})
		require.NoError(t, err)
		d.failWrites.Store(true)
		d.failDials.Store(true)
		assert.Empty(t, deliver(t, tg).text)
	})
	t.Run("the connection drops after the request is out", func(t *testing.T) {
		srv := telegramAnswering(t, func(w http.ResponseWriter, _ *http.Request) {
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
		})
		assert.Equal(t, "Open the Farm tab.", deliver(t, realTelegram(t, srv.URL, 2*time.Second, nil)).text)
	})
	t.Run("the answer times out after the request is out", func(t *testing.T) {
		srv := telegramAnswering(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
		assert.Equal(t, "Open the Farm tab.", deliver(t, realTelegram(t, srv.URL, 300*time.Millisecond, nil)).text)
	})
}

// Blind P3 inverted, end to end: a turn whose only send never left the bot
// files nothing and leaves its question unanswered.
func TestDelivery_AReplyThatNeverLeftIsNotFiled(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	srv, seen := countingTelegram(t)
	d := &resettingDialer{}
	d.failWrites.Store(true)
	b, _ := historyTestBot(t, newAnthropicStub(t, answerStream("Open the Farm tab.")))
	real := realTelegram(t, srv.URL, 2*time.Second, d.dial)
	b.tgBot.(*MockTelegramClient).SendMessageFunc = func(ctx context.Context, p *bot.SendMessageParams) (*models.Message, error) {
		return real.SendMessage(ctx, p)
	}

	b.handleUpdate(context.Background(), nil, directText(10, customer, "Where is the candle farm?"))
	waitAllIdle(t, b)

	require.Zero(t, seen.Load(), "nothing reached Telegram")
	assert.Empty(t, replyRows(t, b, customer.ID), "nothing is filed")
	assert.Nil(t, storedRow(t, b, customer.ID, "Where is the candle farm?").AnsweredOn, "and the question is not answered")
}

// The bot's own Telegram client (telegramOptions) tells a send the status of
// an answer that is not Telegram's JSON: a proxy's 4xx page is not
// delivered, a gateway's 5xx page possibly is.
func TestDelivery_TheBotsTelegramClientTellsAProxysRefusal(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for status, maybe := range map[int]bool{http.StatusForbidden: false, http.StatusBadGateway: true} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := telegramAnswering(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, "<html>not Telegram</html>")
			})
			b, _ := setupBotForTest(t, 123)
			tg, err := bot.New("123:test", append(b.telegramOptions(), bot.WithServerURL(srv.URL))...)
			require.NoError(t, err)
			b.tgBot = tg

			got, err := b.deliverTurnText(context.Background(), nil, nil, replyTarget{chatID: customer.ID}, "Open the Farm tab.", newFloodBudget())

			require.Error(t, err)
			assert.Equal(t, maybe, got.text != "", "possibly delivered")
		})
	}
}

// R3-2 (blind N2): every *url.Error a Telegram request returns through the
// bot's own client (telegramHTTP.Do) names only the request's scheme and
// host: no path (the token), no query, no fragment. A refused redirect,
// whose Location carries the request's URL in its query (a captive
// portal's, query-escaped or in base64) and a fragment; a refused
// connection; a reset. Its Op and its chain are as net/http made them.
func TestDelivery_TheTelegramClientsErrorsNameOnlyTheHost(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const token = "123456:SECRETdelivery_0123456789"
	portal := func(encode func(string) string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://portal.invalid/login?orig_url="+encode("https://api.telegram.org"+r.URL.Path)+"#frag", http.StatusFound)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	refused := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := l.Addr().String()
		require.NoError(t, l.Close())
		return "http://" + addr
	}
	reset := httptest.NewServer(http.HandlerFunc(cutConnection))
	t.Cleanup(reset.Close)
	base64Of := func(s string) string { return base64.URLEncoding.EncodeToString([]byte(s)) }
	for _, c := range []struct {
		name, base string
		redirect   bool
	}{
		{"a redirect, the request's URL query-escaped in its Location", portal(url.QueryEscape), true},
		{"a redirect, the request's URL in base64 in its Location", portal(base64Of), true},
		{"a refused connection", refused(), false},
		{"a reset", reset.URL, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, c.base+"/bot"+token+"/getMe", strings.NewReader("{}"))
			require.NoError(t, err)
			resp, err := telegramHTTPClient().Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			require.Error(t, err)
			var urlErr *url.Error
			require.ErrorAs(t, err, &urlErr)
			assert.Equal(t, c.base, urlErr.URL, "the request's scheme and host alone")
			assert.Equal(t, "Post", urlErr.Op, "the Op net/http made")
			assert.Equal(t, c.redirect, errors.Is(err, errRedirectRefused))
			for _, part := range []string{"SECRET", base64Of("https://api.telegram.org/bot" + token), "/bot", "getMe", "orig_url", "#frag"} {
				assert.NotContains(t, err.Error(), part)
			}
		})
	}
}

// R3-2: mayHaveReached reads what it read once telegramHTTP.Do has cut the
// *url.Error's URL: a send through the bot's own Telegram client
// (telegramOptions) answered with a redirect is not delivered, its error
// still a redirect refused. (A write-side failure through the same Do:
// NothingWrittenIsNotPossiblyDelivered, its uncounted cases, and
// ARequestCutShortOnTheWireIsNotDelivered.)
func TestDelivery_ARedirectedSendIsNotDelivered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	srv := telegramAnswering(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://portal.invalid/login?orig_url="+url.QueryEscape(r.URL.Path), http.StatusFound)
	})
	b, _ := setupBotForTest(t, 123)
	tg, err := bot.New("123:test", append(b.telegramOptions(), bot.WithServerURL(srv.URL))...)
	require.NoError(t, err)
	b.tgBot = tg

	got, err := b.deliverTurnText(context.Background(), nil, nil, replyTarget{chatID: customer.ID}, "Open the Farm tab.", newFloodBudget())

	require.Error(t, err)
	require.ErrorIs(t, err, errRedirectRefused)
	assert.Empty(t, got.text, "a redirected send is not delivered")
	assert.Contains(t, err.Error(), `"`+srv.URL+`"`, "the URL: the request's scheme and host")
	assert.NotContains(t, err.Error(), "orig_url")
}

// A request cut short on its way out, its first bytes written before the
// socket failed, never reached Telegram whole: not delivered, though bytes
// left the connection.
func TestDelivery_ARequestCutShortOnTheWireIsNotDelivered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	srv, seen := countingTelegram(t)
	d := &resettingDialer{}
	d.failWrites.Store(true)
	d.partial.Store(true)
	b, _ := setupBotForTest(t, 123)
	b.tgBot = realTelegram(t, srv.URL, 2*time.Second, d.dial)

	got, err := b.deliverTurnText(context.Background(), nil, nil, replyTarget{chatID: customer.ID}, "Open the Farm tab.", newFloodBudget())

	require.Error(t, err)
	require.Zero(t, seen.Load(), "no request reached the server whole")
	require.NotZero(t, d.written.Load(), "a part of it left the bot")
	assert.Empty(t, got.text, "it is not delivered")
}

// The bot's Telegram client counts what is written to its connections
// (countWrites) when the standard transport is the standard library's own,
// as it is outside these tests (their transport is the isolation guard).
func TestDelivery_TheBotsTelegramTransportCountsWhatLeft(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	prev := http.DefaultTransport
	http.DefaultTransport = &http.Transport{DialContext: loopbackDialer}
	t.Cleanup(func() { http.DefaultTransport = prev })
	srv, _ := countingTelegram(t)

	transport, ok := telegramHTTPClient().client.Transport.(*http.Transport)
	require.True(t, ok, "a copy of the standard transport")
	assert.NotSame(t, http.DefaultTransport, transport, "a copy: the standard one is left as it is")
	conn, err := transport.DialContext(context.Background(), "tcp", srv.Listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	counted := countedOf(conn)
	require.NotNil(t, counted, "its connections count what is written to them")
	assert.Same(t, counted, countedOf(tls.Client(conn, &tls.Config{MinVersion: tls.VersionTLS13})), "under TLS too")
	assert.Equal(t, prev, countWrites(prev), "a round tripper that is not a transport is left as it is")
}

// netConnOf is a connection wrapping another that names it (NetConn), as a
// TLS connection does, and as a proxy's tunnel may.
type netConnOf struct{ net.Conn }

func (c netConnOf) NetConn() net.Conn { return c.Conn }

// selfNamed is a wrapper whose NetConn names itself.
type selfNamed struct{ net.Conn }

func (c *selfNamed) NetConn() net.Conn { return c }

// Blind H-A r3 #3: behind an https:// proxy the connection the trace gets is
// TLS over TLS over the counted one; the counter is found through any number
// of layers that name the connection under them (NetConn), and a chain with
// no counter, or one that names itself, ends with none.
func TestDelivery_TheByteCounterIsFoundUnderEveryLayer(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	client, server := net.Pipe()
	t.Cleanup(func() { _, _ = client.Close(), server.Close() })
	counted := &countedConn{Conn: client}
	cfg := &tls.Config{MinVersion: tls.VersionTLS13}

	assert.Same(t, counted, countedOf(counted))
	assert.Same(t, counted, countedOf(tls.Client(counted, cfg)), "under TLS")
	assert.Same(t, counted, countedOf(tls.Client(tls.Client(counted, cfg), cfg)), "under TLS in TLS, as behind an https:// proxy")
	assert.Same(t, counted, countedOf(netConnOf{tls.Client(netConnOf{counted}, cfg)}), "under any layer that names the one under it")
	assert.Nil(t, countedOf(tls.Client(tls.Client(client, cfg), cfg)), "none counted")
	assert.Nil(t, countedOf(&selfNamed{Conn: client}), "a layer that names itself ends the search")
	assert.Nil(t, countedOf(nil))
}

// traceAttempt runs one of the transport's attempts at a request on ctx's
// trace, as the transport does: it gets its connection afresh (GetConn), gets
// conn (GotConn), writes the request into its buffer (WroteRequest), then
// flushes it, of which flushed bytes reach a counted connection.
func traceAttempt(ctx context.Context, conn net.Conn, flushed int) {
	trace := httptrace.ContextClientTrace(ctx)
	trace.GetConn("api.telegram.org:443")
	trace.GotConn(httptrace.GotConnInfo{Conn: conn, Reused: true})
	trace.WroteRequest(httptrace.WroteRequestInfo{})
	if c := countedOf(conn); c != nil {
		c.written.Add(int64(flushed))
	}
}

// What the last of the transport's attempts at a request wrote is what
// counts: one on a counted connection that wrote nothing is not written,
// whatever was written on it before (its count is taken as it is got); one
// on a connection that counts nothing, after one on a counted connection
// that wrote nothing, is written as WroteRequest says, the earlier
// connection's count no longer read.
func TestDelivery_TheLastAttemptsConnectionIsTheOneCounted(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	client, server := net.Pipe()
	t.Cleanup(func() { _, _ = client.Close(), server.Close() })
	failed := func(context.Context) (int, error) { return 0, errors.New("the answer timed out") }

	t.Run("a counted connection that wrote nothing of it", func(t *testing.T) {
		counted := &countedConn{Conn: client}
		counted.written.Store(517) // a TLS handshake, or an earlier request
		_, seen, _ := sendTraced(context.Background(), func(ctx context.Context) (int, error) {
			traceAttempt(ctx, counted, 0)
			return failed(ctx)
		})
		assert.False(t, seen.wrote, "nothing of it left the bot")
	})
	t.Run("a counted connection that wrote it", func(t *testing.T) {
		counted := &countedConn{Conn: client}
		counted.written.Store(517)
		_, seen, _ := sendTraced(context.Background(), func(ctx context.Context) (int, error) {
			traceAttempt(ctx, counted, 120)
			return failed(ctx)
		})
		assert.True(t, seen.wrote)
	})
	t.Run("a retry on a connection that counts nothing", func(t *testing.T) {
		counted := &countedConn{Conn: client}
		_, seen, _ := sendTraced(context.Background(), func(ctx context.Context) (int, error) {
			traceAttempt(ctx, counted, 0) // nothing left: the transport retries
			traceAttempt(ctx, netConnOf{client}, 0)
			return failed(ctx)
		})
		assert.True(t, seen.wrote, "the retry's request is out as far as its trace tells")
	})
}
