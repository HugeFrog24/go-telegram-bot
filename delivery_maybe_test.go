package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"syscall"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Ruling R-b (scoped H-A F6): a send whose request may have reached Telegram
// (it was written out whole, then the connection broke or the answer timed
// out) counts as possibly delivered: it is filed, what it covered answered,
// and it is logged as a warning, since a duplicate answer is worse than one
// the user can ask for again. A send that certainly never reached Telegram
// (a dial or DNS failure before the write) and one Telegram itself refused
// (ok=false) are not delivered.

// realTelegram is go-telegram's own client, against the stand-in at url,
// with requests bounded by timeout and connections made by dial (the
// standard transport's when nil, which counts what is written to them
// otherwise, as the bot's own transport does: countWrites), through the
// bot's telegramHTTP, which tells a send the HTTP status of its answer.
func realTelegram(t *testing.T, url string, timeout time.Duration, dial func(ctx context.Context, network, addr string) (net.Conn, error)) TelegramClient {
	t.Helper()
	client := &http.Client{Timeout: timeout}
	if dial != nil {
		client.Transport = countWrites(&http.Transport{DialContext: dial})
	}
	tg, err := bot.New("123:test", bot.WithServerURL(url), bot.WithSkipGetMe(), bot.WithHTTPClient(time.Minute, telegramHTTP{client: client}))
	require.NoError(t, err)
	return tg
}

// telegramAnswering stands in for the Bot API: it reads each request whole,
// then answers it as answer does.
func telegramAnswering(t *testing.T, answer func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The real client's failures, classified (ruling R-e): what Telegram or a
// proxy refused with a 4xx, or failed before the request was out, is not
// delivered; a 5xx, Telegram's or a gateway's, and what failed after the
// request was out may have been, and is kept as sent.
func TestDelivery_APossiblyDeliveredSendIsKeptAsSent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	refusing := func(code int, description string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"ok":false,"error_code":%d,"description":%q}`, code, description)
		}
	}
	answeringRaw := func(status int, body string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	answeringJSON := func(status int, body string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	failedDial := func(err error) func(context.Context, string, string) (net.Conn, error) {
		return func(context.Context, string, string) (net.Conn, error) { return nil, err }
	}
	cases := []struct {
		name   string
		answer func(http.ResponseWriter, *http.Request)
		dial   func(context.Context, string, string) (net.Conn, error)
		maybe  bool
	}{
		{"Telegram refuses it", refusing(400, "Bad Request: chat not found"), nil, false},
		{"Telegram refuses it with another 4xx", refusing(406, "Not Acceptable"), nil, false},
		{"Telegram fails it with a 5xx", refusing(500, "Internal Server Error"), nil, true},
		{"a proxy refuses it, not in Telegram's JSON", answeringRaw(http.StatusForbidden, "<html>blocked</html>"), nil, false},
		{"a gateway fails it, not in Telegram's JSON", answeringRaw(http.StatusBadGateway, "<html>bad gateway</html>"), nil, true},
		// Scoped H-A r3 S2: JSON that is not Telegram's, with no error_code,
		// which go-telegram reads as ok=false with code 0.
		{"a gateway refuses it in JSON of its own", answeringJSON(http.StatusForbidden, `{"message":"Forbidden"}`), nil, false},
		{"a gateway rate-limits it in JSON of its own", answeringJSON(http.StatusTooManyRequests, `{"error":"rate limited"}`), nil, false},
		{"a gateway refuses it with a JSON null", answeringJSON(http.StatusForbidden, `null`), nil, false},
		{"a gateway fails it in JSON of its own", answeringJSON(http.StatusBadGateway, `{"message":"Bad gateway"}`), nil, true},
		{"the connection cannot be made", nil, failedDial(&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}), false},
		{"the host is not found", nil, failedDial(&net.DNSError{Err: "no such host", Name: "api.telegram.org", IsNotFound: true}), false},
		{"the connection breaks after the request is out", func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}, nil, true},
		{"the answer times out after the request is out", func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}, nil, true},
		{"the answer is not Telegram's", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "<html>gateway</html>")
		}, nil, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, _ := setupBotForTest(t, 123)
			url := "http://127.0.0.1:1"
			if c.answer != nil {
				url = telegramAnswering(t, c.answer).URL
			}
			b.tgBot = realTelegram(t, url, 500*time.Millisecond, c.dial)

			got, err := b.deliverTurnText(context.Background(), nil, nil, replyTarget{chatID: customer.ID}, "Open the Farm tab.", newFloodBudget())

			require.Error(t, err)
			assert.True(t, got.lost, "nothing more of the reply goes out")
			if c.maybe {
				assert.Equal(t, "Open the Farm tab.", got.text, "it may have reached the user: it counts as sent")
			} else {
				assert.Empty(t, got.text, "it never reached the user")
			}
			assert.Empty(t, got.ids, "Telegram named no message")
		})
	}
}

// The classification itself (ruling R-e), for the errors the bot meets:
// Telegram's refusals with a 4xx code, a proxy's 4xx page, a redirect, the
// bot's own refusals, a failed write and anything before the request was
// out are not delivered; Telegram's 5xx, a gateway's, and any other failure
// once the request was out are possibly delivered.
func TestDelivery_MayHaveReachedTelegram(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	transport := func(err error) error {
		return fmt.Errorf("error do request for method sendMessage, %w", &url.Error{Op: "Post", URL: "https://api.telegram.org/bot***/sendMessage", Err: err})
	}
	notJSON := errors.New("error decode response body for method sendMessage, <html>, invalid character '<' looking for beginning of value")
	cases := []struct {
		name   string
		err    error
		wrote  bool
		status int
		maybe  bool
	}{
		{"Telegram refused it (403)", errBlocked, true, 403, false},
		{"Telegram refused it (400)", fmt.Errorf("%w, Bad Request: message text is empty", bot.ErrorBadRequest), true, 400, false},
		{"flood control", flooded(3), true, 429, false},
		{"the chat migrated", &bot.MigrateError{Message: "bad request", MigrateToChatID: -100}, true, 400, false},
		{"Telegram refused it with another 4xx code", errors.New("error response from telegram for method sendMessage, 406 Not Acceptable"), true, 406, false},
		{"Telegram failed it with a 5xx code", errors.New("error response from telegram for method sendMessage, 502 Bad Gateway"), true, 502, true},
		{"Telegram failed it with a 5xx code, its status unseen", errors.New("error response from telegram for method sendAudio, 500 Internal Server Error"), true, 0, true},
		{"Telegram's 4xx code goes before the status", errors.New("error response from telegram for method sendMessage, 420 Flood"), true, 502, false},
		{"a gateway's JSON 4xx with no error code", errors.New("error response from telegram for method sendMessage, 0 "), true, 403, false},
		{"a gateway's JSON 429 with no error code", errors.New("error response from telegram for method sendMessage, 0 "), true, 429, false},
		{"a gateway's JSON 5xx with no error code", errors.New("error response from telegram for method sendMessage, 0 "), true, 502, true},
		{"no error code, its status unseen", errors.New("error response from telegram for method sendMessage, 0 "), true, 0, true},
		{"a proxy's 4xx page", notJSON, true, 403, false},
		{"a gateway's 5xx page", notJSON, true, 502, true},
		{"a 200 that is not Telegram's JSON", notJSON, true, 200, true},
		{"an answer that is not JSON, its status unseen", notJSON, true, 0, true},
		{"a page that reads like Telegram's refusal is not one",
			errors.New("error decode response body for method sendMessage, error response from telegram for method sendMessage, 400 x, invalid character"), true, 0, true},
		{"a redirect", fmt.Errorf("error do request for method sendMessage, %w", errRedirectRefused), true, 307, false},
		{"its connection was disabled", errConnectionStopped, false, 0, false},
		{"a context ended before the request was out", transport(context.Canceled), false, 0, false},
		{"a dial failed", transport(&net.OpError{Op: "dial", Err: errors.New("refused")}), false, 0, false},
		{"the write failed, nothing of the request left", transport(&net.OpError{Op: "write", Net: "tcp", Err: syscall.ECONNRESET}), true, 0, false},
		{"the read failed once the request was out", transport(&net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}), true, 0, true},
		{"a timeout after the request was out", transport(context.DeadlineExceeded), true, 0, true},
		{"a broken connection after the request was out", transport(io.ErrUnexpectedEOF), true, 0, true},
	}
	for _, c := range cases {
		assert.Equal(t, c.maybe, mayHaveReached(c.err, sendTrace{wrote: c.wrote, status: c.status}), c.name)
	}
}

// wroteThenFailed stands in for a send whose request went out whole, then
// failed with err: what the transport tells a request's trace, then says.
func wroteThenFailed(ctx context.Context, err error) error {
	if trace := httptrace.ContextClientTrace(ctx); trace != nil && trace.WroteRequest != nil {
		trace.WroteRequest(httptrace.WroteRequestInfo{})
	}
	return fmt.Errorf("error do request for method sendMessage, %w", &url.Error{Op: "Post", URL: "https://api.telegram.org/bot***/sendMessage", Err: err})
}

// A reply whose send timed out after its request went out is kept as sent,
// and answers its question: the next turn reads it as answered and does not
// answer it again (I3).
func TestDelivery_ATimeoutAfterTheWriteIsNotAnsweredTwice(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, answerStream("Open the Farm tab."), answerStream("The mill is north of it."))
	b, _ := historyTestBot(t, stub)
	tg := b.tgBot.(*MockTelegramClient)
	sends := installSends(tg, nil)
	inner := tg.SendMessageFunc
	first := true
	tg.SendMessageFunc = func(ctx context.Context, p *bot.SendMessageParams) (*models.Message, error) {
		if first {
			first = false
			return nil, wroteThenFailed(ctx, context.DeadlineExceeded)
		}
		return inner(ctx, p)
	}

	b.handleUpdate(context.Background(), nil, directText(10, customer, "Where is the candle farm?"))
	waitAllIdle(t, b)

	rows := replyRows(t, b, customer.ID)
	require.Len(t, rows, 1, "the reply that may have reached the user is kept")
	assert.Equal(t, "Open the Farm tab.", rows[0].Text)
	assert.Empty(t, rows[0].TelegramMessageIDs, "Telegram named no message")
	assert.True(t, rows[0].PossiblyDelivered, "it may have gone out with no id")
	assert.False(t, rows[0].Aside, "outside a Business chat it is in the conversation")
	assert.NotNil(t, storedRow(t, b, customer.ID, "Where is the candle farm?").AnsweredOn, "its question counts as answered")

	b.handleUpdate(context.Background(), nil, directText(11, customer, "And the mill?"))
	waitAllIdle(t, b)

	require.Len(t, stub.requestBetas(), 2)
	assert.True(t, requestHas(t, stub, 1, "Open the Farm tab."), "the next turn reads it as answered")
	_, last := stub.lastMessage(t, 1)
	assert.Equal(t, "And the mill?", last)
	_, sent := sends.snapshot()
	assert.Equal(t, []string{"The mill is north of it."}, sent, "and answers only the new question")
}

// A voice answer whose audio send timed out after its request went out may
// be on the user's screen: it counts as sent, and its text fallback, which
// would repeat it, does not go out.
func TestDelivery_AnAudioThatMayHaveGoneOutIsNotRepeatedAsText(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := setupBotForTest(t, 123)
	useAnthropicStub(b, newAnthropicStub(t, answerStream("Table booked.")))
	(&voiceStubs{text: transcript}).install(t, b, tg)
	speakingTTS(t, b)
	sends := installSends(tg, nil)
	tg.SendAudioFunc = func(ctx context.Context, _ *bot.SendAudioParams) (*models.Message, error) {
		return nil, wroteThenFailed(ctx, context.DeadlineExceeded)
	}

	b.handleUpdate(context.Background(), nil, &models.Update{Message: voiceMessage(123, 906)})
	waitAllIdle(t, b)

	calls, _ := sends.snapshot()
	assert.Empty(t, calls, "no text fallback")
	rows := replyRows(t, b, 123)
	require.Len(t, rows, 1, "the answer is kept as sent")
	assert.Equal(t, "Table booked.", rows[0].Text)
	assert.True(t, rows[0].PossiblyDelivered, "as one that may have gone out with no id")
	assert.NotNil(t, storedRow(t, b, 123, transcript).AnsweredOn, "and answers the note")
}

// A request cut short while it was being written (its trace's WroteRequest
// carries the write's error) never reached Telegram whole: its send counts
// as not delivered, whatever failure follows.
func TestDelivery_ARequestCutShortWhileWrittenIsNotDelivered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := setupBotForTest(t, 123)
	tg.SendMessageFunc = func(ctx context.Context, _ *bot.SendMessageParams) (*models.Message, error) {
		if trace := httptrace.ContextClientTrace(ctx); trace != nil && trace.WroteRequest != nil {
			trace.WroteRequest(httptrace.WroteRequestInfo{Err: io.ErrClosedPipe})
		}
		return nil, fmt.Errorf("error do request for method sendMessage, %w", &url.Error{Op: "Post", URL: "https://api.telegram.org/bot***/sendMessage", Err: io.ErrClosedPipe})
	}

	got, err := b.deliverTurnText(context.Background(), nil, nil, replyTarget{chatID: customer.ID}, "Open the Farm tab.", newFloodBudget())

	require.Error(t, err)
	assert.Empty(t, got.text, "it never reached the user")
}
