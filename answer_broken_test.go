package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A connection that breaks, or goes silent, once the model's response began
// cuts the answer short as one that closes early does: the finished text goes
// out, then the notice. An API error does not, nor does anything that fails
// before the response began, or the turn's own cancel.

// cutBroken is cutRaw for a connection dropped mid-body.
const cutBroken = cutRaw + ": unexpected EOF"

// droppedAfter is a response whose connection drops after parts.
func droppedAfter(parts ...[]string) []string {
	return append(evStream(parts...), connDropped)
}

// rawModel is a stub whose Messages requests handle answers, for what a
// script of events cannot show.
func rawModel(t *testing.T, handle func(w http.ResponseWriter)) *anthropicStub {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		handle(w)
	}))
	t.Cleanup(srv.Close)
	return &anthropicStub{url: srv.URL}
}

// In every chat, notes or none, the finished text goes out, then the notice,
// then the sources, and one row holds the text and the notice. The log has
// the cause, once.
func TestBrokenAnswer_WhatWasFinishedGoesOutThenTheNotice(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	cited := evCitedTextBlock(0, newsLocation, "The farm reopened.")
	for _, cut := range []struct {
		name   string
		stream []string
		parts  []string
	}{
		{"mid-block", droppedAfter(cited, evPartBreak(1), streaming(2, "It opens at")), []string{"The farm reopened."}},
		{"between blocks", droppedAfter(cited, evPartBreak(1), evTextBlock(2, "It opens at 9.")), []string{"The farm reopened.", "It opens at 9."}},
	} {
		for _, c := range citedChats() {
			for _, notes := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, in %s, notes %v", cut.name, c.name, notes), func(t *testing.T) {
					stub := newAnthropicStub(t, cut.stream)
					b, _ := citedBot(t, c, notes, stub)
					errs := captureErrorsLocked(t)
					sends := logSends(b)

					askIn(t, b, c, 900, "is it open?")

					whole := strings.Join(cut.parts, "\n\n")
					want := slices.Clone(cut.parts)
					if c.drafts {
						want = []string{whole}
					}
					assert.Equal(t, append(want, cutNotice, sourcesOf(newsURL)), refless(sends.texts()...))
					assert.Equal(t, []string{whole + "\n\n" + cutNotice}, refless(filedReplies(t, b, c.key)...))
					assert.Len(t, stub.requestBetas(), 1, "the model is not asked again")
					assert.Equal(t, 1, strings.Count(errs.String(), "\n"), "one line: %s", errs.String())
					assert.Contains(t, errs.String(), "the connection closed before the answer was finished: unexpected EOF")
				})
			}
		}
	}
}

// With nothing finished the notice goes out alone, once the response began.
func TestBrokenAnswer_WithNothingFinishedTheNoticeIsAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, stream := range map[string][]string{"only begun": droppedAfter(), "mid-block": droppedAfter(streaming(0, "It opens"))} {
		for _, c := range citedChats() {
			t.Run(name+", in "+c.name, func(t *testing.T) {
				b, _ := citedBot(t, c, false, newAnthropicStub(t, stream))
				_ = captureErrorsLocked(t)
				sends := logSends(b)
				askIn(t, b, c, 900, "is it open?")
				assert.Equal(t, []string{cutNotice}, refless(sends.texts()...))
			})
		}
	}
}

// The request after a pause, or after a tool call, breaks: what the steps
// before it finished goes out too.
func TestBrokenAnswer_AtALaterStepOfTheTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	broken := droppedAfter(evTextBlock(0, "It opens at 9."), evPartBreak(1), streaming(2, "And it"))
	for name, first := range map[string][]string{
		"a pause":     evStream(evTextBlock(0, "Let me look."), evMessageEnd("pause_turn")),
		"a tool call": evStream(evTextBlock(0, "Let me look."), evToolUseBlock(1, "toolu_1", viewFramesToolName, frameAt("v1", 1, 1, 1)), evMessageEnd("tool_use")),
	} {
		t.Run(name, func(t *testing.T) {
			b, stub, _ := recordBot(t, shopChat, first, broken)
			_ = captureErrorsLocked(t)
			sends := logSends(b)
			b.handleUpdate(context.Background(), nil, businessText("bc1", 57, customer, "what is in v1?"))
			waitAllIdle(t, b)
			require.Len(t, stub.requestBetas(), 2)
			assert.Equal(t, []string{"Let me look.", "It opens at 9.", cutNotice}, refless(sends.texts()...))
		})
	}
}

// A voice reply, a sticker's answer and a photo's: the part as each goes
// out, then the notice. The owner, who is shown raw errors, reads the cause.
func TestBrokenAnswer_OfMedia(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stream := droppedAfter(evCitedTextBlock(0, newsLocation, "The farm reopened."), evPartBreak(1), streaming(2, "It"))
	photo := &models.Message{ID: 14, Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer,
		Caption: "what is this?", Photo: []models.PhotoSize{{FileID: "p14", Width: 1, Height: 1}}}
	for _, c := range []struct {
		name   string
		ask    *models.Message
		spoken []string
		want   []string
	}{
		{"a voice note", voiceMessage(123, 906), []string{"The farm reopened."}, []string{cutBroken, sourcesOf(newsURL)}},
		{"a sticker", stickerFrom(customer, 14), nil, []string{"The farm reopened.", cutNotice, sourcesOf(newsURL)}},
		{"a photo", photo, nil, []string{"The farm reopened.", cutNotice, sourcesOf(newsURL)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t, stream))
			tg := b.tgBot.(*MockTelegramClient)
			(&voiceStubs{text: transcript}).install(t, b, tg)
			spoken := ttsRequests(t, b)
			tg.SendAudioFunc = func(context.Context, *bot.SendAudioParams) (*models.Message, error) {
				return &models.Message{ID: 3001}, nil
			}
			_ = captureErrorsLocked(t)
			sends := logSends(b)
			b.handleUpdate(context.Background(), nil, &models.Update{Message: c.ask})
			waitAllIdle(t, b)
			assert.Equal(t, c.spoken, spoken())
			assert.Equal(t, c.want, refless(sends.texts()...))
			assert.Len(t, replyRows(t, b, c.ask.Chat.ID), 1)
		})
	}
}

// The next request holds the part and the notice, and the model is asked
// nothing in between.
func TestBrokenAnswer_TheNextRequestHoldsIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	c := citedChats()[3]
	stub := newAnthropicStub(t, droppedAfter(evTextBlock(0, "At 9."), evPartBreak(1), streaming(2, "And")), answer("Yes."))
	b, _ := citedBot(t, c, false, stub)
	_ = captureErrorsLocked(t)
	askIn(t, b, c, 900, "when does it open?")
	askIn(t, b, c, 901, "every day?")
	require.Len(t, stub.requestBetas(), 2)
	assert.Equal(t, []string{"At 9.\n\n" + cutNotice}, refless(assistantTexts(t, stub.body(t, 1))...))
}

// Every way a connection breaks once the response began is a cut, its cause
// kept: a reset, a body that ends short, an HTTP/2 stream's or connection's
// error, and a silence past the idle timeout.
func TestBrokenAnswer_HowTheConnectionBreaks(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	begun := sseFrames(evStream(evTextBlock(0, "At 9."), evPartBreak(1), streaming(2, "And")))
	send := func(w http.ResponseWriter) {
		_, _ = io.WriteString(w, begun)
		w.(http.Flusher).Flush()
	}
	check := func(t *testing.T, b *Bot) error {
		t.Helper()
		reply, err := askStubbedModel(t, b, replySinks{})
		assert.Equal(t, "At 9.", reply)
		require.ErrorIs(t, err, errAnswerCut)
		return err
	}
	t.Run("a reset", func(t *testing.T) {
		stub := rawModel(t, func(w http.ResponseWriter) {
			send(w)
			time.Sleep(100 * time.Millisecond) // what was sent is read before the reset
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.(*net.TCPConn).SetLinger(0)
				_ = conn.Close()
			}
		})
		err := check(t, streamTestBot(t, stub, false))
		var reset *net.OpError
		assert.ErrorAs(t, err, &reset)
	})
	t.Run("a body that ends short", func(t *testing.T) {
		stub := rawModel(t, func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", "1000000")
			send(w)
		})
		assert.ErrorIs(t, check(t, streamTestBot(t, stub, false)), io.ErrUnexpectedEOF)
	})
	for name, breaks := range map[string]func(*httptest.Server){
		"an HTTP/2 stream":     func(*httptest.Server) { panic(http.ErrAbortHandler) },
		"an HTTP/2 connection": func(srv *httptest.Server) { srv.CloseClientConnections() },
	} {
		t.Run(name, func(t *testing.T) {
			var srv *httptest.Server
			srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, 2, r.ProtoMajor)
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				send(w)
				time.Sleep(100 * time.Millisecond)
				breaks(srv)
			}))
			srv.EnableHTTP2 = true
			srv.StartTLS()
			t.Cleanup(srv.Close)
			b, _ := setupBotForTest(t, 123)
			b.anthropicClient = anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"),
				option.WithMaxRetries(0), option.WithHTTPClient(srv.Client()))
			assert.ErrorContains(t, check(t, b), "the connection closed before the answer was finished: ")
		})
	}
	t.Run("a silence", func(t *testing.T) {
		stub, _ := newGatedAnthropicStub(t, evStream(evTextBlock(0, "At 9."), evMessageEnd("end_turn")), 4)
		b := streamTestBot(t, stub, false)
		b.streamIdle = 300 * time.Millisecond
		err := check(t, b)
		assert.ErrorIs(t, err, errStreamIdle)
		assert.ErrorContains(t, err, "silent for 300ms", "the error names the timeout")
	})
}

// An API error is no cut, whatever its form, nor is an event that is no
// JSON: the call fails as it always did, with no text.
func TestBrokenAnswer_AnErrorOfTheAPIIsNone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	begun := sseFrames(evStream(evTextBlock(0, "At 9."), evPartBreak(1), streaming(2, "And")))
	for name, c := range map[string]struct {
		tail string
		api  bool // the SDK reads it as an API error
	}{
		"an error event":                  {sseFrames([]string{overloadedEvent}), true},
		"an error event, then a drop":     {sseFrames([]string{overloadedEvent}), true},
		"an error event that is no JSON":  {"event: error\ndata: down\n\n", true},
		"another event that is no JSON":   {"event: content_block_stop\ndata: down\n\n", false},
		"an event longer than is allowed": {"data: " + strings.Repeat("x", 40<<20) + "\n\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			b := streamTestBot(t, rawModel(t, func(w http.ResponseWriter) {
				_, _ = io.WriteString(w, begun+c.tail)
				if strings.HasSuffix(name, "a drop") {
					w.(http.Flusher).Flush()
					panic(http.ErrAbortHandler)
				}
			}), false)
			reply, err := askStubbedModel(t, b, replySinks{})
			assert.Empty(t, reply)
			require.Error(t, err)
			assert.NotErrorIs(t, err, errAnswerCut)
			var apiErr *anthropic.Error
			if assert.Equal(t, c.api, errors.As(err, &apiErr)) && c.api {
				assert.Equal(t, http.StatusOK, apiErr.StatusCode, "the response's own status")
			}
		})
	}
	t.Run("an HTTP status", func(t *testing.T) {
		b := streamTestBot(t, rawModel(t, func(w http.ResponseWriter) {
			http.Error(w, overloadedEvent, http.StatusServiceUnavailable)
		}), false)
		_, err := askStubbedModel(t, b, replySinks{})
		assert.NotErrorIs(t, err, errAnswerCut)
	})
}

// A connection that breaks, or goes silent, before the response began fails
// the call as it always did, and the general apology goes out.
func TestBrokenAnswer_BeforeTheResponseBeganIsNone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	gated, _ := newGatedAnthropicStub(t, evStream(evMessageEnd("end_turn")), 0)
	for name, stub := range map[string]*anthropicStub{
		"a drop with nothing sent": newAnthropicStub(t, []string{connDropped}),
		"a silence":                gated,
	} {
		t.Run(name, func(t *testing.T) {
			c := citedChats()[0]
			b, _ := citedBot(t, c, false, stub)
			b.streamIdle = 300 * time.Millisecond
			_ = captureErrorsLocked(t)
			sends := logSends(b)
			askIn(t, b, c, 900, "is it open?")
			assert.Equal(t, []string{genericReply(b)}, refless(sends.texts()...))
		})
	}
}

// The turn's own cancel, or its deadline, is no cut.
func TestBrokenAnswer_TheTurnsOwnCancelIsNone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, end := range map[string]func(context.Context) (context.Context, context.CancelFunc){
		"a cancel": context.WithCancel,
		"a deadline": func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, 300*time.Millisecond)
		},
	} {
		t.Run(name, func(t *testing.T) {
			stub, _ := newGatedAnthropicStub(t, evStream(evTextBlock(0, "At 9."), evMessageEnd("end_turn")), 4)
			b := streamTestBot(t, stub, false)
			ctx, cancel := end(t.Context())
			defer cancel()
			if name == "a cancel" {
				go func() {
					<-stub.held
					cancel()
				}()
			}
			reply, err := b.getAnthropicResponse(ctx, chatKey(42), []anthropic.BetaMessageParam{
				anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock("when?"))}, false, "", "", "", false, "en", 0, replySinks{})
			assert.Empty(t, reply)
			require.Error(t, err)
			assert.NotErrorIs(t, err, errAnswerCut)
		})
	}
}

// A response that has its stop reason when the connection breaks is
// complete: its answer goes out alone, a tool call it ends with is answered,
// and the failure is logged.
func TestBrokenAnswer_AfterTheStopReasonIsWhole(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	ended := func(stop string, parts ...[]string) []string {
		return droppedAfter(append(parts, evMessageEnd(stop)[:1])...)
	}
	const logged = "the stream failed after its response's end: unexpected EOF"
	for _, c := range citedChats() {
		t.Run(c.name, func(t *testing.T) {
			b, _ := citedBot(t, c, false, newAnthropicStub(t, ended("end_turn", evTextBlock(0, "At 9."))))
			errs := captureErrorsLocked(t)
			sends := logSends(b)
			askIn(t, b, c, 900, "when does it open?")
			assert.Equal(t, []string{"At 9."}, sends.texts())
			assert.Equal(t, 1, strings.Count(errs.String(), "\n"), "one line: %s", errs.String())
			assert.Contains(t, errs.String(), logged)
		})
	}
	t.Run("a tool call", func(t *testing.T) {
		b, stub, _ := recordBot(t, shopChat, ended("tool_use", evToolUseBlock(0, "toolu_1", viewFramesToolName, frameAt("v1", 1, 1, 1))), answer("A cat."))
		errs := captureErrorsLocked(t)
		sends := logSends(b)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 57, customer, "what is in v1?"))
		waitAllIdle(t, b)
		require.Len(t, stub.requestBetas(), 2)
		assert.Equal(t, []string{"A cat."}, sends.texts())
		assert.Contains(t, errs.String(), logged)
	})
}

// A raw error shown to its sender holds the cause as the log has it, nothing
// in it that the log would escape.
func TestBrokenAnswer_TheRawErrorIsAsTheLogHasIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	reply := b.anthropicErrorReply(fmt.Errorf("%w: %w", errAnswerCut, fmt.Errorf("bad\x1b[2J\nline%s", strings.Repeat("x", 2*maxLoggedError))), true)
	assert.True(t, strings.HasPrefix(reply, cutRaw+`: bad\x1b[2J\nlinexxx`), "%.120q", reply)
	assert.True(t, strings.HasSuffix(reply, errorCutNote))
}

// An audio message that may have gone out keeps the text that stands in for
// it back; its send's failure is logged once, not again as the part's.
func TestCutAnswer_AnAudioThatMayBeOutIsLoggedOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t, cutAfter(evTextBlock(0, "One."), evPartBreak(1), streaming(2, "Two"))))
	tg := b.tgBot.(*MockTelegramClient)
	(&voiceStubs{text: transcript}).install(t, b, tg)
	ttsRequests(t, b)
	tg.SendAudioFunc = func(ctx context.Context, _ *bot.SendAudioParams) (*models.Message, error) {
		return nil, wroteThenFailed(ctx, context.DeadlineExceeded)
	}
	errs := captureErrorsLocked(t)
	sends := logSends(b)
	b.handleUpdate(context.Background(), nil, &models.Update{Message: voiceMessage(123, 906)})
	waitAllIdle(t, b)
	assert.Equal(t, []string{cutRaw}, sends.texts())
	assert.Contains(t, errs.String(), "Error sending audio to chat")
	assert.NotContains(t, errs.String(), "sending the finished part")
}
