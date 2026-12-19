package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// I2 round 2, R2-2: each line that logs an error a call of the Anthropic
// API returned (a model call, the Files API's upload, delete or list), or
// one of ElevenLabs' (whose error quotes its answer's body with
// debug_screening), writes it as loggedError does, headed by the bot's id.
// The call is answered with a proxy's page: a newline, a forged line and
// filler. The line writes the newline escaped, so no forged line follows
// it, and at most 1 KiB of the error, the note after it.

// anthropicPage is a server that answers every request with a proxy's 403
// page: a newline, a forged line, then filler bytes more.
func anthropicPage(t *testing.T, filler int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(proxyPage(http.StatusForbidden,
		"<html>Access denied\n"+maskedForged+"\n"+strings.Repeat("filler ", filler/7)+"</html>"))
	t.Cleanup(srv.Close)
	return srv
}

// pageClient is an Anthropic client every call of which srv answers.
func pageClient(srv *httptest.Server) anthropic.Client {
	return anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
}

// assertBoundedLine checks that out holds a line with text, and that it is
// headed by the bot's id, writes the page's newline escaped, no forged line
// after it, and ends with the error cut, the note after it.
func assertBoundedLine(t *testing.T, out, text, id string) {
	t.Helper()
	assert.NotContains(t, "\n"+out, "\n"+maskedForged, "no forged line")
	var line string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, text) {
			line = l
			break
		}
	}
	require.NotEmpty(t, line, "the line %q in %q", text, out[:min(len(out), 600)])
	assert.True(t, strings.HasPrefix(line, "["+id+"] "), "the bot's id heads the line: %q", line[:min(len(line), 120)])
	assert.Contains(t, line, `\n`+maskedForged, "the page's newline, escaped")
	assert.True(t, strings.HasSuffix(line, errorCutNote), "the error cut, the note after it: %q", line[max(0, len(line)-80):])
	assert.LessOrEqual(t, len(line), maxLoggedError+len(errorCutNote)+200, "its words and 1 KiB of the error at most")
}

// The blind I2 review's PC, inverted: a proxy in front of Anthropic answers
// a model call with its page, a newline, a forged line and 64 KiB more.
// The line the failed call is logged on (anthropicErrorReplyIn) is one
// line, headed by the bot's id, the newline escaped, the error cut to
// 1 KiB, the note after it: no forged line. At 2157be8 it wrote the error
// with %v, the page whole.
func TestErrorReply_AProxysPageOnAModelCallIsOneBoundedLine(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	srv := anthropicPage(t, 64<<10)
	b := streamTestBot(t, &anthropicStub{url: srv.URL}, false)
	_ = captureErrorsLocked(t)
	_, err := askStubbedModel(t, b, (&sinkRecorder{}).sinks(false))
	require.Error(t, err)
	errs := captureErrorsLocked(t)
	reply := b.anthropicErrorReplyIn(replyTarget{chatID: 789}, err, 789)
	assert.NotContains(t, reply, "Access denied", "the plain apology, as before")
	out := errs.String()
	require.Equal(t, 1, strings.Count(out, "\n"), "one line: %q", out[:min(len(out), 300)])
	assertBoundedLine(t, out, "model call failed in chat 789 (ref ", b.config.ID)
}

// failingClose is a response body whose Close fails with err.
type failingClose struct {
	io.Reader
	err error
}

func (f failingClose) Close() error { return f.err }

// roundTrip is an http.RoundTripper of a func.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// R2-2, line by line: one case a function whose line R2-2 changed, each
// line of anthropicErrorReplyIn and of reconcileUploads; each call answered
// by the page (4 KiB of filler). I-44 added a voice note's transcription,
// ElevenLabs' answer the page, and the reply assembler's line on a model
// call (getAnthropicResponse heads it with the bot's id), its segment's
// send failing with the page's text. The accumulate line of streamMessages
// writes the SDK's own text, which holds nothing loggedError changes: its
// case holds its head alone.
func TestAnthropicCalls_EachLineThatLogsACallsErrorWritesItAsLoggedErrorDoes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	modelErr := func(t *testing.T, b *Bot, srv *httptest.Server) error {
		b.anthropicClient = pageClient(srv)
		_, err := askStubbedModel(t, b, (&sinkRecorder{}).sinks(false))
		require.Error(t, err)
		return err
	}
	for _, c := range []struct {
		name, line string
		logger     func(*testing.T) *lockedBuffer
		call       func(t *testing.T, b *Bot, srv *httptest.Server)
	}{
		{"anthropicErrorReplyIn, shown to its sender", "model call failed in chat 123, the error shown to its sender: ", captureErrorsLocked, func(t *testing.T, b *Bot, srv *httptest.Server) {
			b.anthropicErrorReplyIn(replyTarget{chatID: 123}, modelErr(t, b, srv), 123)
		}},
		{"anthropicErrorReplyIn, a reference", "model call failed in chat 789 (ref ", captureErrorsLocked, func(t *testing.T, b *Bot, srv *httptest.Server) {
			b.anthropicErrorReplyIn(replyTarget{chatID: 789}, modelErr(t, b, srv), 789)
		}},
		{"handleStickerMessage", "Error generating sticker response: ", captureErrorsLocked, func(t *testing.T, b *Bot, srv *httptest.Server) {
			b.anthropicClient = pageClient(srv)
			oneConnection(t, b)
			b.config.MessagePerHour, b.config.MessagePerDay = 1000, 10000
			b.handleUpdate(context.Background(), nil, rv4Sticker(groupChatID, 900, mallory))
			waitIdle(t, b, groupChatID)
		}},
		{"reconcileUploads, its list", "reconcile: listing the Files API: ", captureErrorsLocked, func(t *testing.T, b *Bot, srv *httptest.Server) {
			b.anthropicClient = pageClient(srv)
			liftFilesPace(b)
			b.reconcileUploads(context.Background())
		}},
		{"reconcileUploads, a delete", "reconcile: deleting unrecorded upload file_orphan failed, to be retried: ", captureErrorsLocked, func(t *testing.T, b *Bot, srv *httptest.Server) {
			files := &filesListing{}
			listing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/v1/files") {
					files.mu.Lock()
					defer files.mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					files.list(w, r)
					return
				}
				srv.Config.Handler.ServeHTTP(w, r) // the delete: the page
			}))
			t.Cleanup(listing.Close)
			b.anthropicClient = pageClient(listing)
			liftFilesPace(b)
			files.add("file_orphan", upload(b, customer.ID, 1), 2*reconcileGrace, b.clock.Now())
			journalListed(t, b, files)
			assert.Zero(t, b.reconcileUploads(context.Background()))
		}},
		{"compensatingDelete", "compensating delete for file_x failed, to be retried: ", captureErrorsLocked, func(t *testing.T, b *Bot, srv *httptest.Server) {
			b.anthropicClient = pageClient(srv)
			b.compensatingDelete(context.Background(), 7, []string{"file_x"})
		}},
		{"deleteRowFiles", "anthropic delete file_x (row 7), to be retried: ", captureErrorsLocked, func(t *testing.T, b *Bot, srv *httptest.Server) {
			b.anthropicClient = pageClient(srv)
			failed, _ := b.deleteRowFiles(context.Background(), Message{ID: 7, ImageFileIDs: []string{"file_x"}}, b.inlineBatch())
			assert.Equal(t, []string{"file_x"}, failed)
		}},
		{"cleanupFailed", "cleanup job: deleting file file_x failed (attempt 1), next try at ", captureErrorsLocked, func(t *testing.T, b *Bot, srv *httptest.Server) {
			b.anthropicClient = pageClient(srv)
			liftFilesPace(b)
			require.NoError(t, b.db.Create(&FileCleanup{BotID: b.botID, FileID: "file_x", NextAttemptAt: wallUTC(b.clock.Now())}).Error)
			_, failed := b.runFileCleanup(context.Background())
			assert.Equal(t, 1, failed)
		}},
		{"sheetFailed", "video message 7 in chat 5 not watched: its sheet failed: ", captureInfoLocked, func(t *testing.T, b *Bot, srv *httptest.Server) {
			b.anthropicClient = pageClient(srv)
			_, err := b.uploadImageToAnthropic(context.Background(), []byte("jpeg"), "sheet.jpg", "image/jpeg")
			require.Error(t, err)
			prep, ok := b.sheetFailed(context.Background(), Message{ID: 7, ChatID: 5}, watchable{Kind: "video"}, 1, 4, err)
			assert.True(t, ok)
			assert.NotEmpty(t, prep.note)
		}},
		{"speakReply", "Error generating speech, falling back to text: ", captureErrorsLocked, func(t *testing.T, _ *Bot, srv *httptest.Server) {
			v, _, _, _, _ := voiceNoteBot(t, true) // its own bot, its id b's (setupBotForTest's)
			v.ttsURL = srv.URL + "/"
			v.config.DebugScreening = true // ElevenLabs' error quotes its answer's body then
			v.handleUpdate(context.Background(), nil, customerVoiceNote(5, 0, 0))
			waitAllIdle(t, v)
		}},
		{"handleVoiceMessage, its transcription", "Error transcribing voice message from user 8001: ", captureErrorsLocked, func(t *testing.T, _ *Bot, srv *httptest.Server) {
			v, _, _, _, _ := voiceNoteBot(t, true) // its own bot, its id b's (setupBotForTest's)
			v.sttURL = srv.URL
			v.config.DebugScreening = true // ElevenLabs' error quotes its answer's body then
			v.handleUpdate(context.Background(), nil, customerVoiceNote(5, 0, 0))
			waitAllIdle(t, v)
		}},
		{"getAnthropicResponse, its assembler's line", "[stream] onSegment failed: ", captureErrorsLocked, func(t *testing.T, b *Bot, _ *httptest.Server) {
			useAnthropicStub(b, newAnthropicStub(t, answer("Hi.")))
			rec := &sinkRecorder{segmentErr: errors.New("<html>Access denied\n" + maskedForged + "\n" + strings.Repeat("filler ", 4<<10/7) + "</html>")}
			_, _ = askStubbedModel(t, b, rec.sinks(false))
			assert.Equal(t, []string{"Hi."}, rec.segments, "the segment was handed on, and its send failed")
		}},
		{"streamMessages, its close", "[stream] close failed: ", captureErrorsLocked, func(t *testing.T, b *Bot, srv *httptest.Server) {
			closeErr := errors.New("<html>Access denied\n" + maskedForged + "\n" + strings.Repeat("filler ", 4<<10/7) + "</html>")
			b.anthropicClient = anthropic.NewClient(option.WithBaseURL("http://anthropic.invalid"), option.WithAPIKey("test"), option.WithMaxRetries(0),
				option.WithHTTPClient(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Request: r,
						Body: failingClose{Reader: strings.NewReader(sseFrames(answerStream("Hi."))), err: closeErr}}, nil
				})}))
			_, err := askStubbedModel(t, b, (&sinkRecorder{}).sinks(false))
			require.NoError(t, err)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := anthropicPage(t, 4<<10)
			b, _ := setupBotForTest(t, 123)
			_ = captureInfo(t)
			_ = captureErrors(t)
			logged := c.logger(t)
			c.call(t, b, srv)
			assertBoundedLine(t, logged.String(), c.line, b.config.ID)
		})
	}
	t.Run("streamMessages, its accumulate", func(t *testing.T) {
		stub := newAnthropicStub(t, evStream([]string{evBlockStart(1, `{"type":"text","text":""}`)}, evMessageEnd("end_turn")))
		b := streamTestBot(t, stub, false)
		errs := captureErrorsLocked(t)
		_, _ = askStubbedModel(t, b, (&sinkRecorder{}).sinks(false))
		var line string
		for _, l := range strings.Split(errs.String(), "\n") {
			if strings.Contains(l, "[stream] accumulate failed: ") {
				line = l
				break
			}
		}
		require.NotEmpty(t, line, "a block out of order: %q", errs.String())
		assert.True(t, strings.HasPrefix(line, "["+b.config.ID+"] "), "the bot's id heads the line: %q", line)
	})
}
