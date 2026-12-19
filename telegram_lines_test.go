package main

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// I-41 (b), line by line: each line that logs an error a call of the bot's
// Telegram client returned writes it as loggedError does, headed by the
// bot's id. The call is answered with a proxy's page that echoes the
// request's path, with a newline, a forged line and 4 KiB more: the line
// shows no token, writes the newline escaped, so no forged line follows it,
// and at most 1 KiB of the error, the note after it. One case a function
// whose lines item 1 changed and that a test can call alone; the others
// (a turn's delivery, a voice note's answer, a sticker's, a photo's upload,
// a video's watch) are named in the batch's evidence.
func TestTelegramClient_EachLineThatLogsACallsErrorWritesItAsLoggedErrorDoes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const id = "i41_lines"
	page := echoPage(http.StatusForbidden, func(r *http.Request) string {
		return r.URL.Path + "\n" + maskedForged + "\n" + strings.Repeat("filler ", 4<<10/7)
	})
	to := replyTarget{chatID: 1}
	conn := convKey{chatID: 5, businessConnectionID: "bc_lines"}
	// pageErr is the error the bot's client returns for a call answered
	// with page: what a caller hands on to a line of its own.
	pageErr := func(t *testing.T, b *Bot, tg *telegramStub) error {
		tg.next("sendMessage", page)
		_, err := b.tgBot.SendMessage(t.Context(), &bot.SendMessageParams{ChatID: 1, Text: "x"})
		require.Error(t, err)
		return err
	}
	for _, c := range []struct {
		name, method, line string
		calls              int // how many of method's calls page answers; 1 when 0
		logger             func(*testing.T) *lockedBuffer
		call               func(t *testing.T, b *Bot, tg *telegramStub)
	}{
		{"sendStats", "sendMessage", "Error sending stats message: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			b.sendStats(t.Context(), to, 1, 0)
		}},
		{"sendWhoAmI", "sendMessage", "Error sending /whoami message: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			b.sendWhoAmI(t.Context(), to, 7, "someone")
		}},
		{"refuseVoice", "sendMessage", "Error sending voice notice: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			b.refuseVoice(t.Context(), to, "no voice notes here")
		}},
		{"sendRateLimitExceededMessage", "sendMessage", "Error sending rate limit exceeded message: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			b.sendRateLimitExceededMessage(t.Context(), to)
		}},
		{"runCommand", "sendMessage", "Error sending response: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			b.runCommand(t.Context(), to, "/stats", &models.Message{Text: "/stats sideways"}, profile{id: 7, username: "someone"})
		}},
		{"commandAllowed", "sendMessage", "Error sending the command limit notice: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			user := User{TelegramID: 7, Role: Role{Name: "user"}}
			for range 1000 { // until the limit refuses one, its notice with it
				if !b.commandAllowed(t.Context(), to, user, limitKey{user: 7}) {
					break
				}
			}
		}},
		{"businessNotesAllowed", "getBusinessConnection", "business rights lookup for connection bc_lines failed, no progress notes: ", businessLookupAttempts, captureErrorsLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			assert.False(t, b.businessNotesAllowed(t.Context(), conn.businessConnectionID))
		}},
		{"businessServed", "getBusinessConnection", "update dropped: business connection bc_lines, chat 5, message 6: the connection could not be looked up: ", businessLookupAttempts, captureErrorsLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			_, served := b.businessServed(t.Context(), conn.businessConnectionID, 5, 6)
			assert.False(t, served)
		}},
		{"servesDeletions", "getBusinessConnection", "deletion of 1 message(s) in chat 5 of business connection bc_lines: the connection could not be looked up, so no tombstones are laid: ", businessLookupAttempts, captureErrorsLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			assert.False(t, b.servesDeletions(t.Context(), conn, 1))
		}},
		{"lookUpBusinessConnection", "getBusinessConnection", "business connection bc_lines: lookup 1 failed, trying again in ", businessLookupAttempts, captureInfoLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			_, err := b.lookUpBusinessConnection(t.Context(), conn.businessConnectionID)
			require.Error(t, err)
		}},
		{"handRepliesDeletedLater", "getBusinessConnection", "the owner's hand replies deleted in chat ", businessLookupAttempts, captureErrorsLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			b.handRepliesDeletedLater(t.Context(), conn, []int{9})
			b.maintaining.Wait()
		}},
		{"startChatAction", "sendChatAction", `chat action "typing" failed for chat 1: `, 0, captureInfoLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			b.startChatAction(t.Context(), to, models.ChatActionTyping)()
		}},
		{"draftStream.send", "sendMessageDraft", "draft d_lines for chat 1 failed, falling back to final message only: ", 0, captureInfoLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			d := &draftStream{b: b, to: to, draftID: "d_lines", ctx: t.Context()}
			assert.False(t, d.send("hello"))
		}},
		{"statusLine.failed", "", "status message send in chat 1 failed, no more notes this turn: ", 0, captureInfoLocked, func(t *testing.T, b *Bot, tg *telegramStub) {
			err := pageErr(t, b, tg)
			(&statusLine{b: b, to: to, deliverCtx: t.Context()}).failed("send", err)
		}},
		{"statusLine.deleteShown", "deleteMessage", "could not delete status message 8 in chat 1: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			(&statusLine{b: b, to: to, msgID: 8}).deleteShown(t.Context())
		}},
		{"sendVoiceReply", "sendAudio", "an audio message to chat ", 0, captureWarningsLocked, func(t *testing.T, b *Bot, tg *telegramStub) {
			tg.next("sendAudio", echoPage(http.StatusOK, func(r *http.Request) string {
				return r.URL.Path + "\n" + maskedForged + "\n" + strings.Repeat("filler ", 4<<10/7)
			})) // a 2xx that does not decode: it may have reached the chat
			assert.Error(t, b.sendVoiceReply(t.Context(), nil, to, "hello", []byte("audio")))
		}},
		{"replyAssembler.commit", "", "[stream] onSegment failed: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, tg *telegramStub) {
			a, rec := newTestAssembler(false)
			a.botID = b.config.ID
			rec.segmentErr = pageErr(t, b, tg)
			a.textDone("Hi")
		}},
		{"previewFrame", "getFile", "its preview frame is not used (", 0, captureInfoLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			item := &models.Message{ID: 3, Video: &models.Video{FileID: "v_lines", Thumbnail: &models.PhotoSize{FileID: "thumb_lines"}}}
			assert.Equal(t, placeholderJPEG(), b.previewFrame(t.Context(), Message{ChatID: 1}, item))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, tg := maskedBot(t, id)
			b.lookupBackoff = time.Millisecond
			if c.method != "" && c.method != "sendAudio" {
				for range max(c.calls, 1) {
					tg.next(c.method, page)
				}
			}
			logged := c.logger(t)
			c.call(t, b, tg)
			out := logged.String()
			assert.NotContains(t, "\n"+out, "\n"+maskedForged, "no forged line")
			var line string
			for _, l := range strings.Split(out, "\n") {
				if strings.Contains(l, c.line) {
					line = l
					break
				}
			}
			require.NotEmpty(t, line, "the line %q in %q", c.line, out[:min(len(out), 600)])
			assertMaskedLines(t, line+"\n", id)
			assert.Contains(t, line, `\n`+maskedForged, "the page's newline, escaped")
			assert.True(t, strings.HasSuffix(line, errorCutNote) || strings.Contains(line, errorCutNote+")"), "the error cut, the note after it: %q", line[max(0, len(line)-80):])
		})
	}
}
