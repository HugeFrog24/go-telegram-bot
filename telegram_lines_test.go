package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// I-41 (b), line by line: each line that logs an error a call of the bot's
// Telegram client returned writes it as loggedError does, headed by the
// bot's id. The call is answered with a proxy's page that echoes the
// request's path, with a newline, a forged line and 4 KiB more: the line
// shows no token, writes the newline escaped, so no forged line follows it,
// and at most 1 KiB of the error, the note after it. One case a line (I-44
// added those no test held). A line that a turn's delivery, a voice note's
// answer, a sticker's answer or a photo's upload logs is reached on a bot
// of the case's own, on Telegram's mock (onPage), whose calls return the
// error the bot's own client returned for the page. A video's watch line
// is reached on a video bot of the case's own (videoTurnBot), whose
// download of the video fails with that error (files.fail): the line is
// the note its download's failure leaves (notWatched).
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
			a.responseEnd(anthropic.BetaStopReasonEndTurn)
		}},
		{"previewFrame", "getFile", "its preview frame is not used (", 0, captureInfoLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			item := &models.Message{ID: 3, Video: &models.Video{FileID: "v_lines", Thumbnail: &models.PhotoSize{FileID: "thumb_lines"}}}
			assert.Equal(t, placeholderJPEG(), b.previewFrame(t.Context(), Message{ChatID: 1}, item))
		}},
		{"sendStats, the stats' failure notice", "sendMessage", "Error sending response: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			failQueries(t, b, func(tx *gorm.DB) bool {
				_, users := tx.Statement.Model.(*User)
				_, count := tx.Statement.Dest.(*int64)
				return users && count
			})
			b.sendStats(t.Context(), to, 1, 0)
		}},
		{"sendStats, the permission notice", "sendMessage", "Error sending response: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			b.sendStats(t.Context(), to, 7, 8)
		}},
		{"sendStats, the user stats' failure notice", "sendMessage", "Error sending response: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			b.sendStats(t.Context(), to, 7, 7) // no user 7
		}},
		{"sendStats, the user stats", "sendMessage", "Error sending user stats message: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			_, err := b.getOrCreateUser(7, "someone", false)
			require.NoError(t, err)
			b.sendStats(t.Context(), to, 7, 7)
		}},
		{"sendWhoAmI, the user's failure notice", "sendMessage", "Error sending response: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			failQueries(t, b, func(tx *gorm.DB) bool { _, user := tx.Statement.Dest.(*User); return user })
			b.sendWhoAmI(t.Context(), to, 7, "someone")
		}},
		{"sendWhoAmI, the role's failure notice", "sendMessage", "Error sending response: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, _ *telegramStub) {
			_, err := b.getOrCreateUser(7, "someone", false)
			require.NoError(t, err)
			failQueries(t, b, func(tx *gorm.DB) bool { _, role := tx.Statement.Dest.(*Role); return role })
			b.sendWhoAmI(t.Context(), to, 7, "someone")
		}},
		{"sendSegment, flood control", "", "flood control on a send to chat 1 with BusinessConnectionID : ", 0, captureWarningsLocked, func(t *testing.T, b *Bot, tg *telegramStub) {
			tg.next("sendMessage", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": http.StatusTooManyRequests,
					"description": "Too Many Requests: " + r.URL.Path + "\n" + maskedForged + "\n" + strings.Repeat("filler ", 4<<10/7),
					"parameters":  map[string]any{"retry_after": 1}})
			})
			_, err := b.sendSegment(t.Context(), to, "x")
			_, flooded := retryAfter(err)
			require.True(t, flooded, "a 429: %v", err)
		}},
		{"deliverTurnText, it may have reached the chat", "", "a message to chat 1 may have reached it before its send failed (", 0, captureWarningsLocked, func(t *testing.T, b *Bot, tg *telegramStub) {
			tg.next("sendMessage", echoPage(http.StatusOK, func(r *http.Request) string {
				return r.URL.Path + "\n" + maskedForged + "\n" + strings.Repeat("filler ", 4<<10/7)
			})) // a 2xx that does not decode: it may have reached the chat
			got, err := b.deliverTurnText(t.Context(), nil, nil, to, "hello", newFloodBudget())
			require.Error(t, err)
			assert.True(t, got.maybe)
		}},
		{"deliverTurn, its error reply", "", "Error sending response: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, tg *telegramStub) {
			pageTurn(t, b.config.ID, pageErr(t, b, tg), false, func(context.Context, *Bot, *chatTurn, replyOutput) (string, error) {
				return "", errors.New("the model call failed")
			})
		}},
		{"deliverTurn, its reply", "", "delivering reply to chat 789: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, tg *telegramStub) {
			// With drafts, the reply goes out as one final message once the
			// call returns (finish), whose failure is this line's.
			pageTurn(t, b.config.ID, pageErr(t, b, tg), true, func(context.Context, *Bot, *chatTurn, replyOutput) (string, error) {
				return "Open the Farm tab.", nil
			})
		}},
		{"deliverStoppedTurn", "", "sending stopped partial to chat 789: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, tg *telegramStub) {
			pageTurn(t, b.config.ID, pageErr(t, b, tg), true, func(ctx context.Context, h *Bot, turn *chatTurn, out replyOutput) (string, error) {
				out.onProgress("Partial answer")
				waitDraftShown(t, h, turn, out, "Partial answer")
				require.True(t, h.stopTurn(chatKey(789), int(turn.seq)))
				<-ctx.Done()
				return "", ctx.Err()
			})
		}},
		{"answerVoice", "", "sending the answer to a voice note in chat ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, tg *telegramStub) {
			pageVoiceReply(t, b.config.ID, pageErr(t, b, tg))
		}},
		{"speakReply, the audio's send", "", "Error sending audio to chat 8001, falling back to text: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, tg *telegramStub) {
			pageVoiceReply(t, b.config.ID, pageErr(t, b, tg))
		}},
		{"handleStickerMessage, the response's send", "", "Error sending response: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, tg *telegramStub) {
			err := pageErr(t, b, tg)
			h, _ := historyTestBot(t, newAnthropicStub(t, answer("Nice sticker.")))
			onPage(h, b.config.ID, err)
			h.config.MessagePerHour, h.config.MessagePerDay = 1000, 10000
			h.handleUpdate(context.Background(), nil, rv4Sticker(groupChatID, 900, mallory))
			waitIdle(t, h, groupChatID)
		}},
		{"uploadPhotoItems, the upload", "", "photo upload failed: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, tg *telegramStub) {
			pagePhoto(t, b.config.ID, pageErr(t, b, tg))
		}},
		{"uploadPhotoItems, its notice", "", "Error sending photo failure message: ", 0, captureErrorsLocked, func(t *testing.T, b *Bot, tg *telegramStub) {
			pagePhoto(t, b.config.ID, pageErr(t, b, tg))
		}},
		{"watchVideo, its download's note", "", "not watched: its download failed: ", 0, captureInfoLocked, func(t *testing.T, b *Bot, tg *telegramStub) {
			err := pageErr(t, b, tg)
			h, _, _, files := videoTurnBot(t)
			h.config.ID = b.config.ID
			files.mu.Lock()
			files.fail["v60"] = err
			files.mu.Unlock()
			h.handleUpdate(context.Background(), nil, privateVideo(60, "", models.Video{Duration: 5}))
			waitAllIdle(t, h)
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

// onPage makes each message h sends, h a bot of a case's own on Telegram's
// mock, fail with err, the error the bot's own client returned for a call
// answered with the page, and heads h's lines with id, as the case's bot's
// (I-44).
func onPage(h *Bot, id string, err error) *MockTelegramClient {
	h.config.ID = id
	mock := h.tgBot.(*MockTelegramClient)
	mock.SendMessageFunc = func(context.Context, *bot.SendMessageParams) (*models.Message, error) { return nil, err }
	return mock
}

// pageTurn runs a text turn in chat 789 on a bot of its own (onPage), its
// model call call, every message it sends failing with err; with drafts, the
// turn streams its reply as drafts, which go out.
func pageTurn(t *testing.T, id string, err error, drafts bool, call func(ctx context.Context, h *Bot, turn *chatTurn, out replyOutput) (string, error)) {
	t.Helper()
	h, _ := historyTestBot(t, newAnthropicStub(t))
	onPage(h, id, err)
	h.config.StreamDrafts = drafts
	const chatID = int64(789)
	first := storeUserText(t, h, chatID, "first")
	req := textReq(chatID)
	turn, turnCtx, ok := h.beginTextTurn(req, first.Seq)
	require.True(t, ok)
	h.runTurn(turn, turnCtx, req, func(ctx context.Context, out replyOutput) (string, error) {
		h.snapshotForTurn(turn, h.getOrCreateChatMemory(chatKey(chatID)))
		return call(ctx, h, turn, out)
	})
}

// pageVoiceReply has a customer's voice note answered, spoken, on a bot of
// its own (onPage): the audio's send fails with err, and so does the text
// it falls back to.
func pageVoiceReply(t *testing.T, id string, err error) {
	t.Helper()
	h, _, _, _, _ := voiceNoteBot(t, true)
	onPage(h, id, err).SendAudioFunc = func(context.Context, *bot.SendAudioParams) (*models.Message, error) { return nil, err }
	h.handleUpdate(context.Background(), nil, customerVoiceNote(5, 0, 0))
	waitAllIdle(t, h)
}

// pagePhoto has the owner's photo answered on a bot of its own (onPage): its
// download fails with err, and so does the notice that says so.
func pagePhoto(t *testing.T, id string, err error) {
	t.Helper()
	h, _ := historyTestBot(t, newAnthropicStub(t))
	onPage(h, id, err).GetFileFunc = func(context.Context, *bot.GetFileParams) (*models.File, error) { return nil, err }
	h.handleUpdate(context.Background(), nil, photoUpdate(70))
	waitAllIdle(t, h)
}

// failQueries makes each query of b's database that match takes fail, as a
// disk's error would, until the test ends.
func failQueries(t *testing.T, b *Bot, match func(*gorm.DB) bool) {
	t.Helper()
	name := "test:fail_queries"
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		if match(tx) {
			_ = tx.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove(name) })
}
