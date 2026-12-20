package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// I-42: no part of a redirect's Location reaches an error or a log line,
// whether it parses or not; a redirect whose Location does not parse is
// refused, as one that parses is: not delivered.

// portalLocation is a captive portal's Location that does not parse (an
// invalid escape in its path), the request's URL in its query in base64.
func portalLocation(r *http.Request) string {
	return "http://portal.invalid/%zz/login?orig_url=" + base64.URLEncoding.EncodeToString([]byte("https://api.telegram.org"+r.URL.Path))
}

// redirectingTo answers a 302 to location(r).
func redirectingTo(location func(*http.Request) string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", location(r))
		w.WriteHeader(http.StatusFound)
	}
}

// assertNoLocation checks that out holds no part of portalLocation's
// Location for a request to path: neither its host, nor its query, nor the
// request's URL in base64.
func assertNoLocation(t *testing.T, out, path string) {
	t.Helper()
	assert.NotContains(t, out, "portal.invalid", "the Location's host")
	assert.NotContains(t, out, "orig_url", "the Location's query")
	assert.NotContains(t, out, "%zz", "the Location's path")
	assert.NotContains(t, out, base64.URLEncoding.EncodeToString([]byte("https://api.telegram.org"+path)), "the request's URL in base64")
	assert.NotContains(t, out, maskedSecret)
}

// P20b inverted (blind I1 r3 R3-1): a Location that does not parse reaches
// neither a send's error nor the init's WARN line, in any part: the
// redirect is refused (errRedirectRefused), naming none of it.
func TestDelivery_ALocationThatDoesNotParseReachesNoErrorAndNoLine(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("a send", func(t *testing.T) {
		b, tg := maskedBot(t, "i42_send")
		tg.next("sendMessage", redirectingTo(portalLocation))
		_, err := b.tgBot.SendMessage(t.Context(), &bot.SendMessageParams{ChatID: 1, Text: "hi"})
		require.Error(t, err)
		t.Logf("the send's error: %q", err.Error())
		assertNoLocation(t, err.Error(), "/bot7000041:"+maskedSecret+"/sendMessage")
		assert.ErrorIs(t, err, errRedirectRefused, "refused, as a redirect that parses is")
		assert.Contains(t, err.Error(), "redirect refused: to a Location that does not parse")
	})
	t.Run("the init", func(t *testing.T) {
		warned := captureWarnings(t)
		_ = captureInfo(t)
		tg := newTelegramStub(t)
		tg.script("getMe", redirectingTo(portalLocation))
		waits := recordInitWaits(t)
		cfg := initTestConfig("i42_init")
		cfg.TelegramToken = "7000041:" + maskedSecret
		_, _, err := startInit(t, cfg)
		require.NoError(t, err, "tried again, then started")
		out := warned.String()
		t.Logf("WARN: %q", out)
		assert.Len(t, *waits, 1, "one attempt failed")
		assert.Contains(t, out, "getMe failed (attempt 1): ")
		assert.Contains(t, out, "redirect refused: to a Location that does not parse")
		assertNoLocation(t, out, "/bot7000041:"+maskedSecret+"/getMe")
	})
}

// P20c inverted: a send through the bot's own client answered with a
// redirect counts as not delivered, its Location parsing or not.
func TestDelivery_ARedirectedSendIsNotDeliveredWhetherItsLocationParsesOrNot(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct{ name, location string }{
		{"a Location that parses", "http://portal.invalid/login"},
		{"a Location that does not parse", "http://portal.invalid/%zz/login"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, tg := maskedBot(t, "i42_delivery")
			_ = captureErrorsLocked(t)
			tg.next("sendMessage", redirectingTo(func(*http.Request) string { return c.location }))
			got, err := b.deliverTurnText(context.Background(), nil, nil, replyTarget{chatID: customer.ID}, "Open the Farm tab.", newFloodBudget())
			require.Error(t, err)
			t.Logf("%s: err=%q; counted as sent=%v", c.name, err.Error(), got.text != "")
			assert.ErrorIs(t, err, errRedirectRefused)
			assert.Empty(t, got.text, "not delivered")
			assert.False(t, got.maybe)
		})
	}
}

// A 3xx with no Location is no redirect to net/http, which returns it as
// the request's answer: go-telegram reads its page, which does not decode.
// The send counts as possibly delivered, as any answer that is not
// Telegram's and not a 4xx does (mayHaveReached), the same before and
// after I-42; no Location reaches anything, there being none.
func TestDelivery_A3xxWithNoLocationIsAnAnswerNotARedirect(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := maskedBot(t, "i42_empty")
	_, _ = captureErrorsLocked(t), captureWarnings(t)
	moved := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusFound)
		_, _ = w.Write([]byte("<html>Moved</html>"))
	}
	tg.next("sendMessage", moved)
	got, err := b.deliverTurnText(context.Background(), nil, nil, replyTarget{chatID: customer.ID}, "Open the Farm tab.", newFloodBudget())
	require.Error(t, err)
	t.Logf("err=%q; counted as sent=%v", err.Error(), got.text != "")
	var syntax *json.SyntaxError
	assert.True(t, errors.As(err, &syntax), "its page, which does not decode")
	assert.NotErrorIs(t, err, errRedirectRefused, "no redirect")
	assert.Equal(t, "Open the Farm tab.", got.text, "possibly delivered: kept as sent")
	assert.True(t, got.maybe)
}

// A download the file server redirects to a Location that does not parse:
// its error holds no part of the Location (withoutLink), and the redirect
// reads as refused.
func TestDelivery_ADownloadsLocationThatDoesNotParseReachesNoError(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := maskedBot(t, "i42_download")
	tg.next("getFile", func(w http.ResponseWriter, _ *http.Request) {
		telegramOK(w, `{"file_id":"f1","file_unique_id":"u1","file_size":10,"file_path":"documents/f42.mp4"}`)
	})
	tg.next("f42.mp4", redirectingTo(portalLocation))
	_, err := b.downloadTelegramFile(t.Context(), "f1")
	require.Error(t, err)
	t.Logf("the download's error: %q", err.Error())
	assertNoLocation(t, err.Error(), "/file/bot7000041:"+maskedSecret+"/documents/f42.mp4")
	assert.ErrorIs(t, err, errRedirectRefused)
	assert.False(t, strings.Contains(err.Error(), "failed to parse Location header"), "net/http's cause, gone")
}

// The scoped I2 review's Q3 (R2-4): a 300 or a 304 is no redirect to
// net/http, which follows only a 301, 302, 303, 307 or 308: it returns it
// as the request's answer, its Location never parsed, here one that does
// not parse. The send counts as possibly delivered, not refused, and its
// error holds no part of the Location.
func TestDelivery_A3xxNetHTTPDoesNotFollowIsAnAnswerItsLocationNeverRead(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, status := range []int{http.StatusMultipleChoices, http.StatusNotModified} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			b, tg := maskedBot(t, "r24_3xx")
			_, _ = captureErrorsLocked(t), captureWarnings(t)
			tg.next("sendMessage", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", portalLocation(r))
				w.WriteHeader(status)
			})
			got, err := b.deliverTurnText(context.Background(), nil, nil, replyTarget{chatID: customer.ID}, "Open the Farm tab.", newFloodBudget())
			require.Error(t, err)
			t.Logf("err=%q; counted as sent=%v", err.Error(), got.text != "")
			assert.NotErrorIs(t, err, errRedirectRefused, "no redirect: not refused")
			assert.Equal(t, "Open the Farm tab.", got.text, "possibly delivered: kept as sent")
			assert.True(t, got.maybe)
			assertNoLocation(t, err.Error(), "/bot7000041:"+maskedSecret+"/sendMessage")
		})
	}
}
