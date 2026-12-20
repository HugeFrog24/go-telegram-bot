package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// I-41: a Telegram call's error is masked at its source, the client the bot
// holds (maskedTelegram, as initTelegramBot makes it), and every line that
// logs one writes it as loggedError does, headed by the bot's identifier.

const (
	maskedSecret = "SECRETi41_AbCdEf0123456789-xyz"
	maskedForged = "ERROR: 2026/12/19 10:00:00 [other_bot] a forged line"
)

// maskedBot is a bot made as main makes it (startInit), its Telegram client
// its own (initTelegramBot's), on a stub of Telegram's, its token holding
// maskedSecret.
func maskedBot(t *testing.T, id string) (*Bot, *telegramStub) {
	t.Helper()
	_, _ = captureWarnings(t), captureInfo(t)
	tg := newTelegramStub(t)
	cfg := initTestConfig(id)
	cfg.TelegramToken = "7000041:" + maskedSecret
	_, b, err := startInit(t, cfg)
	require.NoError(t, err)
	return b, tg
}

// assertMaskedLines checks each line of out: headed by the bot's id, no
// token, no forged line, and at most maxLoggedError bytes of an error with
// the note after it, past the line's own words.
func assertMaskedLines(t *testing.T, out, id string) {
	t.Helper()
	require.NotEmpty(t, out)
	assert.False(t, strings.HasPrefix(out, maskedForged) || strings.Contains(out, "\n"+maskedForged), "a forged line: %q", out)
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		assert.True(t, strings.HasPrefix(line, "["+id+"] "), "the bot's id heads the line: %q", line)
		assert.NotContains(t, line, maskedSecret, "no token")
		assert.LessOrEqual(t, len(line), maxLoggedError+len(errorCutNote)+200, "a line of its words and 1 KiB of the error at most")
	}
}

// Q3 inverted (scoped I1 r3 F-3): a send's 403 page that echoes the
// request's path, with a newline, a forged line and more than 1 KiB. The
// error the bot's client returns holds no token; each line that logs it
// (sendSegment's, sendNotice's) is headed by the bot's id, shows no token,
// writes the newline escaped, and at most 1 KiB of the error, the note after
// it.
func TestTelegramClient_ASendsErrorIsLoggedMaskedEscapedAndCut(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := maskedBot(t, "i41_send")
	page := echoPage(http.StatusForbidden, func(r *http.Request) string {
		return r.URL.Path + "\n" + maskedForged + "\n" + strings.Repeat("filler ", 4<<10/7)
	})
	tg.next("sendMessage", page)
	_, err := b.tgBot.SendMessage(t.Context(), &bot.SendMessageParams{ChatID: 1, Text: "x"})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), maskedSecret, "the error holds no token")
	assert.Contains(t, err.Error(), "/bot***/sendMessage", "the echoed path, its token masked")

	errs := captureErrorsLocked(t)
	tg.next("sendMessage", page)
	b.sendNotice(t.Context(), replyTarget{chatID: 1}, "x")
	out := errs.String()
	t.Logf("ERROR: %q", out[:min(len(out), 400)])
	assertMaskedLines(t, out, "i41_send")
	assert.Contains(t, out, "[i41_send] Error sending segment to chat 1 with BusinessConnectionID : ")
	assert.Contains(t, out, "[i41_send] Error sending response: ")
	assert.Contains(t, out, `\n`+maskedForged, "the page's newline, escaped")
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		if strings.Contains(line, "Error sending") {
			assert.True(t, strings.HasSuffix(line, errorCutNote), "the error cut, the note after it: %q", line[max(0, len(line)-80):])
		}
	}
}

// P21 inverted (blind I1 r3 R3-2): a send through the bot's own client
// that a proxy answers with its sign-in page, a forged line, the request's
// path and 64 KiB more, is one line of sendSegment's, headed by the bot's
// id, with no token and at most 1 KiB of the error.
func TestTelegramClient_AProxysPageIsOneBoundedLineOfTheSend(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := maskedBot(t, "i41_p21")
	tg.next("sendMessage", func(w http.ResponseWriter, r *http.Request) {
		proxyPage(http.StatusOK, "<html>Sign in\n"+maskedForged+"\n"+r.URL.Path+"\n"+strings.Repeat("filler ", 64<<10/7)+"</html>")(w, r)
	})
	errs := captureErrorsLocked(t)
	_, err := b.sendSegment(context.Background(), replyTarget{chatID: 42}, "hello")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), maskedSecret, "the error holds no token")
	out := errs.String()
	t.Logf("sendSegment's ERROR: bytes=%d lines=%d head=%q", len(out), strings.Count(out, "\n"), out[:min(len(out), 300)])
	assert.Equal(t, 1, strings.Count(out, "\n"), "one line")
	assertMaskedLines(t, out, "i41_p21")
	assert.Contains(t, out, "[i41_p21] Error sending segment to chat 42")
}

// The source's mask (a): each call of the bot's own Telegram client,
// answered with a page or a refusal that echoes the request's path (the
// token in it), returns an error that holds no token, which errors.Is and
// errors.As read as go-telegram's own: a page that does not decode, a 403,
// a 429 with its retry_after, a connection cut.
func TestTelegramClient_EachCallsErrorHoldsNoTokenAndReadsAsGoTelegramsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := maskedBot(t, "i41_calls")
	calls := []struct {
		method string
		call   func(context.Context) error
	}{
		{"sendMessage", func(ctx context.Context) error {
			_, err := b.tgBot.SendMessage(ctx, &bot.SendMessageParams{ChatID: 1, Text: "x"})
			return err
		}},
		{"sendMessageDraft", func(ctx context.Context) error {
			_, err := b.tgBot.SendMessageDraft(ctx, &bot.SendMessageDraftParams{ChatID: 1, DraftID: "d1", Text: "x"})
			return err
		}},
		{"editMessageText", func(ctx context.Context) error {
			_, err := b.tgBot.EditMessageText(ctx, &bot.EditMessageTextParams{ChatID: 1, MessageID: 2, Text: "x"})
			return err
		}},
		{"deleteMessage", func(ctx context.Context) error {
			_, err := b.tgBot.DeleteMessage(ctx, &bot.DeleteMessageParams{ChatID: 1, MessageID: 2})
			return err
		}},
		{"deleteBusinessMessages", func(ctx context.Context) error {
			_, err := b.tgBot.DeleteBusinessMessages(ctx, &bot.DeleteBusinessMessagesParams{BusinessConnectionID: "c1", MessageIDs: []int{2}})
			return err
		}},
		{"getBusinessConnection", func(ctx context.Context) error {
			_, err := b.tgBot.GetBusinessConnection(ctx, &bot.GetBusinessConnectionParams{BusinessConnectionID: "c1"})
			return err
		}},
		{"sendAudio", func(ctx context.Context) error {
			_, err := b.tgBot.SendAudio(ctx, &bot.SendAudioParams{ChatID: 1, Audio: &models.InputFileString{Data: "audio-1"}})
			return err
		}},
		{"sendChatAction", func(ctx context.Context) error {
			_, err := b.tgBot.SendChatAction(ctx, &bot.SendChatActionParams{ChatID: 1, Action: models.ChatActionTyping})
			return err
		}},
		{"setMyCommands", func(ctx context.Context) error {
			_, err := b.tgBot.SetMyCommands(ctx, &bot.SetMyCommandsParams{Commands: publicBotCommands})
			return err
		}},
		{"getFile", func(ctx context.Context) error {
			_, err := b.tgBot.GetFile(ctx, &bot.GetFileParams{FileID: "file-1"})
			return err
		}},
	}
	refusal := func(code int, description string, retryAfter int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			telegramRefusal(code, description+r.URL.Path, retryAfter)(w, r)
		}
	}
	answers := []struct {
		name   string
		answer http.HandlerFunc
		check  func(t *testing.T, err error)
	}{
		{"a proxy's page", echoPage(http.StatusForbidden, func(r *http.Request) string { return r.URL.Path }), func(t *testing.T, err error) {
			var syntax *json.SyntaxError
			assert.True(t, errors.As(err, &syntax), "a page that does not decode")
			assert.False(t, telegramRefused(err))
		}},
		{"Telegram's 403", refusal(http.StatusForbidden, "Forbidden: ", 0), func(t *testing.T, err error) {
			assert.ErrorIs(t, err, bot.ErrorForbidden)
			assert.True(t, telegramRefused(err))
			assert.False(t, mayHaveReached(err, sendTrace{wrote: true}), "a refusal: not delivered")
		}},
		{"Telegram's 429", refusal(http.StatusTooManyRequests, "Too Many Requests: ", 7), func(t *testing.T, err error) {
			var flood *bot.TooManyRequestsError
			require.True(t, errors.As(err, &flood), "the flood control's error")
			assert.Equal(t, 7, flood.RetryAfter)
			wait, flooded := retryAfter(err)
			assert.True(t, flooded)
			assert.Equal(t, 7*time.Second, wait)
		}},
		{"a connection cut", cutConnection, func(t *testing.T, err error) {
			var urlErr *url.Error
			var netErr net.Error
			assert.True(t, errors.As(err, &urlErr), "the client's *url.Error")
			assert.True(t, errors.As(err, &netErr), "a net.Error")
		}},
	}
	for _, c := range calls {
		for _, a := range answers {
			t.Run(c.method+", "+a.name, func(t *testing.T) {
				tg.next(c.method, a.answer)
				err := c.call(t.Context())
				require.Error(t, err)
				assert.NotContains(t, err.Error(), maskedSecret, "the error holds no token")
				assert.NotContains(t, fmt.Sprintf("%v", err), maskedSecret)
				a.check(t, err)
			})
		}
	}
}

// The flood control through the bot's own client: Telegram's 429 is still
// a *bot.TooManyRequestsError to errors.As, its token masked, and a
// delivery waits its retry_after, then sends again.
func TestTelegramClient_AFloodThroughTheBotsClientWaitsItsRetryAfter(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := maskedBot(t, "i41_flood")
	echoed := func(w http.ResponseWriter, r *http.Request) {
		telegramRefusal(http.StatusTooManyRequests, "Too Many Requests: retry after 7 "+r.URL.Path, 7)(w, r)
	}
	tg.next("sendMessage", echoed)
	_, err := b.tgBot.SendMessage(t.Context(), &bot.SendMessageParams{ChatID: 1, Text: "x"})
	var flood *bot.TooManyRequestsError
	require.True(t, errors.As(err, &flood), "errors.As through the client's mask: %v", err)
	assert.Equal(t, 7, flood.RetryAfter)
	assert.NotContains(t, err.Error(), maskedSecret)

	waits := recordFloodWaits(b)
	tg.next("sendMessage", echoed)
	tg.next("sendMessage", func(w http.ResponseWriter, _ *http.Request) {
		telegramOK(w, `{"message_id":77,"date":1,"chat":{"id":1,"type":"private"}}`)
	})
	got, err := b.deliverTurnText(t.Context(), nil, nil, replyTarget{chatID: 1}, "Open the Farm tab.", newFloodBudget())
	require.NoError(t, err)
	assert.Equal(t, []time.Duration{7 * time.Second}, waits(), "the delivery waited the 429's retry_after once")
	assert.Equal(t, []int{77}, got.ids, "then sent again")
}

// FileDownloadLink and Start are the client's own, through the bot's
// client: a file's link holds the token (as Telegram's file server takes
// it), and Start polls getUpdates until its context ends.
func TestTelegramClient_TheLinkAndTheRunAreTheClientsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := maskedBot(t, "i41_link")
	_ = captureErrorsLocked(t)
	link := b.tgBot.FileDownloadLink(&models.File{FilePath: "documents/file_1.mp4"})
	assert.True(t, strings.HasSuffix(link, "/file/bot7000041:"+maskedSecret+"/documents/file_1.mp4"), "the link: %q", link)

	ctx, cancel := context.WithCancel(t.Context())
	ran := make(chan struct{})
	go func() {
		defer close(ran)
		b.tgBot.Start(ctx)
	}()
	assert.Eventually(t, func() bool { return tg.callsOf("getUpdates") > 0 }, 5*time.Second, 10*time.Millisecond, "Start polls getUpdates")
	cancel()
	select {
	case <-ran:
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return once its context ended")
	}
}
