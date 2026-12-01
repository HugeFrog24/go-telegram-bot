package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Blind H-A #3: no client of the bot's follows a redirect. Go's client
// carries every header but Authorization, Cookie and the like to wherever a
// redirect points, the ElevenLabs and Anthropic keys among them, and the
// URL of the request it leaves as the Referer, Telegram's token among them.
// Both stand-ins are on this machine, on different ports: different hosts
// to Go's redirect rules.

// sinkRequest is what the host a redirect points to saw of a request.
type sinkRequest struct {
	path, referer, xiKey, xAPIKey string
}

// redirectSink is the host a redirect points to: it records every request.
func redirectSink(t *testing.T) (*httptest.Server, func() []sinkRequest) {
	t.Helper()
	var mu sync.Mutex
	var seen []sinkRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		seen = append(seen, sinkRequest{path: r.URL.Path, referer: r.Referer(), xiKey: r.Header.Get("xi-api-key"), xAPIKey: r.Header.Get("X-Api-Key")})
		mu.Unlock()
		_, _ = io.WriteString(w, "ID3")
	}))
	t.Cleanup(srv.Close)
	return srv, func() []sinkRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]sinkRequest(nil), seen...)
	}
}

// redirecting answers every request with a redirect to target, as code
// says.
func redirecting(t *testing.T, target string, code int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		http.Redirect(w, r, target, code)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The media calls: a redirect from text to speech (307, which keeps the
// method, body and headers) or from a Telegram download is refused, and the
// other host sees nothing of the call: not the ElevenLabs key, not the
// reply's text, not the download's URL with the bot's token.
func TestRedirect_TheMediaCallsFollowNone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("text to speech", func(t *testing.T) {
		sink, seen := redirectSink(t)
		b, _ := mediaBot(t)
		b.config.ElevenLabsAPIKey = "probe-elevenlabs-key"
		b.ttsURL = redirecting(t, sink.URL+"/elsewhere", http.StatusTemporaryRedirect).URL + "/"

		_, err := b.generateSpeech(context.Background(), "a private reply")

		assert.ErrorIs(t, err, errRedirectRefused)
		assert.Empty(t, seen(), "the other host sees nothing")
	})
	t.Run("a Telegram download", func(t *testing.T) {
		sink, seen := redirectSink(t)
		b, tg := mediaBot(t)
		front := redirecting(t, sink.URL+"/elsewhere", http.StatusFound)
		tg.GetFileFunc = func(context.Context, *bot.GetFileParams) (*models.File, error) {
			return &models.File{FilePath: "photos/f.jpg", FileSize: 3}, nil
		}
		tg.FileDownloadLinkFunc = func(f *models.File) string {
			return front.URL + "/file/bot" + b.config.TelegramToken + "/" + f.FilePath
		}

		_, err := b.downloadTelegramFile(context.Background(), "f1")

		assert.Error(t, err)
		assert.Empty(t, seen(), "the other host sees nothing, the token in the Referer least of all")
	})
}

// The Anthropic client the bot builds follows no redirect either: the
// other host never sees the API key or the conversation.
func TestRedirect_TheAnthropicClientFollowsNone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	sink, seen := redirectSink(t)
	front := redirecting(t, sink.URL+"/v1/messages", http.StatusTemporaryRedirect)
	client := anthropic.NewClient(append(anthropicOptions(BotConfig{AnthropicAPIKey: "probe-anthropic-key"}),
		option.WithBaseURL(front.URL), option.WithMaxRetries(0))...)

	_, err := client.Beta.Messages.New(context.Background(), anthropic.BetaMessageNewParams{
		Model: "claude-opus-5-5", MaxTokens: 16,
		Messages: []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock("my PIN is 4242"))},
	})

	assert.ErrorIs(t, err, errRedirectRefused)
	assert.Empty(t, seen(), "the other host sees nothing")
}

// Nor does the Telegram client: a redirected send never reaches the other
// host, which would see the bot's token in the Referer, and the message.
func TestRedirect_TheTelegramClientFollowsNone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	sink, seen := redirectSink(t)
	front := redirecting(t, sink.URL+"/elsewhere", http.StatusTemporaryRedirect)
	b, _ := setupBotForTest(t, 123)
	tg, err := bot.New("123:probe-token", append(b.telegramOptions(), bot.WithServerURL(front.URL))...)
	require.NoError(t, err)

	_, err = tg.SendMessage(context.Background(), &bot.SendMessageParams{ChatID: customer.ID, Text: "my PIN is 4242"})

	assert.ErrorIs(t, err, errRedirectRefused)
	assert.Empty(t, seen(), "the other host sees nothing")
	assert.False(t, mayHaveReached(err, sendTrace{wrote: true, status: http.StatusTemporaryRedirect}),
		"and the refused send counts as not delivered: the server answered with a redirect")
}

// The clients that mirror their library's own defaults by hand keep them
// (scoped H-A r2, deviation 6): the Anthropic client waits for a response's
// headers for the SDK's ten minutes (anthropic-sdk-go v2.9.0's
// DefaultHTTPClient), on a copy of the standard transport, and the Telegram
// client bounds each request by go-telegram's one minute (v1.28.0's
// defaultPollTimeout). The standard transport here is the standard
// library's own, as it is outside these tests.
func TestNewBot_TheMirroredClientTimeoutsAreTheLibrariesDefaults(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	prev := http.DefaultTransport
	http.DefaultTransport = &http.Transport{DialContext: loopbackDialer}
	t.Cleanup(func() { http.DefaultTransport = prev })

	anthropicTransport, ok := anthropicHTTPClient().Transport.(*http.Transport)
	require.True(t, ok, "a copy of the standard transport")
	assert.NotSame(t, http.DefaultTransport, anthropicTransport, "a copy: the standard one is left as it is")
	assert.Equal(t, 10*time.Minute, anthropicTransport.ResponseHeaderTimeout, "the SDK's wait for a response's headers")
	assert.Zero(t, http.DefaultTransport.(*http.Transport).ResponseHeaderTimeout, "not set on the standard transport")
	assert.Equal(t, time.Minute, telegramHTTPClient().client.Timeout, "go-telegram's request timeout")
}
