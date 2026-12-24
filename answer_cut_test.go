package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A model response can end early: the connection closes and the stream just
// stops, its message with no stop reason (here), or the connection breaks or
// goes silent mid-response (answer_broken_test.go). What it finished goes
// out as an answer does, and then one message says that it was cut short.

const (
	// cutNotice is that message, as refless shows it.
	cutNotice = "Sorry, the connection closed before my answer was finished. Please ask again. (ref)"
	// cutRaw is what a sender who is shown raw errors reads instead.
	cutRaw = "⚠️ Anthropic call failed: the connection closed before the answer was finished"
)

// cutAfter is a response that stops after parts, with no stop reason.
func cutAfter(parts ...[]string) []string { return evStream(parts...) }

// streaming is a text block still being written: no stop event.
func streaming(index int, text string) []string {
	events := evTextBlock(index, text)
	return events[:len(events)-1]
}

// askIn asks b text in c, and waits for the turn.
func askIn(t *testing.T, b *Bot, c citedChat, id int, text string) {
	t.Helper()
	b.handleUpdate(context.Background(), nil, c.ask(id, text))
	waitAllIdle(t, b)
}

// In every chat the finished text goes out as it always did, then the
// notice, to the same place, then the sources of what went out. The reply is
// filed as one an error cut is, and the log says it once, without the answer.
func TestCutAnswer_WhatWasFinishedGoesOutThenTheNotice(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	cited := evCitedTextBlock(0, newsLocation, "The farm reopened.")
	for _, cut := range []struct {
		name   string
		stream []string
		parts  []string
	}{
		{"mid-block", cutAfter(cited, evPartBreak(1), streaming(2, "It opens at")), []string{"The farm reopened."}},
		{"between blocks", cutAfter(cited, evPartBreak(1), evTextBlock(2, "It opens at 9.")), []string{"The farm reopened.", "It opens at 9."}},
	} {
		for _, c := range citedChats() {
			t.Run(cut.name+", in "+c.name, func(t *testing.T) {
				stub := newAnthropicStub(t, cut.stream)
				b, _ := citedBot(t, c, false, stub)
				errs := captureErrorsLocked(t)
				sends := logSends(b)

				askIn(t, b, c, 900, "is it open?")

				whole := strings.Join(cut.parts, "\n\n")
				want := slices.Clone(cut.parts)
				if c.drafts {
					want = []string{whole}
				}
				assert.Equal(t, append(want, cutNotice, sourcesOf(newsURL)), refless(sends.texts()...))
				for _, p := range sends.params() {
					assert.Equal(t, c.key.chatID, p.ChatID)
					assert.Equal(t, c.key.businessConnectionID, p.BusinessConnectionID)
				}
				assert.Equal(t, []string{whole + "\n\n" + cutNotice}, refless(filedReplies(t, b, c.key)...))
				assert.Len(t, stub.requestBetas(), 1, "the model is not asked again")
				assert.Equal(t, 1, strings.Count(errs.String(), "\n"), "one line: %s", errs.String())
				assert.Contains(t, errs.String(), "model call failed in chat")
				assert.Contains(t, errs.String(), "the connection closed before the answer was finished")
				assert.NotContains(t, errs.String(), "farm")
			})
		}
	}
}

// With no finished text the notice goes out alone: after nothing at all, a
// message only begun, a thought, or text still being written.
func TestCutAnswer_WithNothingFinishedTheNoticeIsAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, stream := range map[string][]string{
		"an empty stream": {}, "a message only begun": cutAfter(), "after a thought": cutAfter(evThinkingBlock(0, "")),
		"mid-block": cutAfter(streaming(0, "It opens at")),
	} {
		for _, c := range citedChats() {
			t.Run(name+", in "+c.name, func(t *testing.T) {
				b, _ := citedBot(t, c, false, newAnthropicStub(t, stream))
				_ = captureErrorsLocked(t)
				sends := logSends(b)
				askIn(t, b, c, 900, "is it open?")
				assert.Equal(t, []string{cutNotice}, refless(sends.texts()...))
				assert.Equal(t, []string{cutNotice}, refless(filedReplies(t, b, c.key)...))
			})
		}
	}
}

// Any step of a turn can be cut: the request after a pause, and the one
// after a tool call. What the steps before it finished goes out too.
func TestCutAnswer_AtALaterStepOfTheTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	cut := cutAfter(evTextBlock(0, "It opens at 9."), evPartBreak(1), streaming(2, "And it"))
	for _, drafts := range []bool{false, true} {
		t.Run(fmt.Sprintf("after a pause, drafts %v", drafts), func(t *testing.T) {
			c := citedChats()[2]
			c.drafts = drafts
			stub := newAnthropicStub(t, evStream(evTextBlock(0, "The farm reopened."), evMessageEnd("pause_turn")), cut)
			b, _ := citedBot(t, c, false, stub)
			_ = captureErrorsLocked(t)
			sends := logSends(b)
			askIn(t, b, c, 900, "is it open?")
			require.Len(t, stub.requestBetas(), 2)
			want := []string{"The farm reopened.", "It opens at 9.", cutNotice}
			if drafts {
				want = []string{"The farm reopened.\n\nIt opens at 9.", cutNotice}
			}
			assert.Equal(t, want, refless(sends.texts()...))
		})
	}
	for name, c := range map[string]struct {
		cut  []string
		want []string
	}{
		"with text":        {cut, []string{"It opens at 9.", cutNotice}},
		"nothing finished": {cutAfter(streaming(0, "It")), []string{cutNotice}},
	} {
		t.Run("after a tool call, "+name, func(t *testing.T) {
			b, stub, _ := recordBot(t, shopChat, callsOf("a", viewFramesToolName, frameAt("v1", 1, 1, 1)), c.cut)
			_ = captureErrorsLocked(t)
			sends := logSends(b)
			b.handleUpdate(context.Background(), nil, businessText("bc1", 57, customer, "what is in v1?"))
			waitAllIdle(t, b)
			require.Len(t, stub.requestBetas(), 2)
			assert.Equal(t, c.want, refless(sends.texts()...))
		})
	}
}

// A sender who is shown raw errors reads one that says the same.
func TestCutAnswer_ARawErrorSaysTheSame(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t, cutAfter(evTextBlock(0, "At 9."))))
	_ = captureErrorsLocked(t)
	sends := logSends(b)
	b.handleUpdate(context.Background(), nil, directText(900, owner, "is it open?"))
	waitAllIdle(t, b)
	assert.Equal(t, []string{"At 9.", cutRaw}, sends.texts())
}

// A voice reply speaks what was finished, or sends it as text when it cannot
// be spoken; the notice is text, never spoken, and one row holds both.
func TestCutAnswer_OfAVoiceReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const part = "The farm reopened."
	for _, c := range []struct {
		name          string
		finished      bool
		speaks        bool
		spoken, texts []string
		filed         string
	}{
		{"spoken", true, true, []string{part}, []string{cutRaw, sourcesOf(newsURL)}, part + "\n\n" + cutRaw},
		{"as text", true, false, nil, []string{part, cutRaw, sourcesOf(newsURL)}, part + "\n\n" + cutRaw},
		{"nothing finished", false, true, nil, []string{cutRaw}, cutRaw},
	} {
		t.Run(c.name, func(t *testing.T) {
			stream := cutAfter(streaming(0, "The farm"))
			if c.finished {
				stream = cutAfter(evCitedTextBlock(0, newsLocation, part), evPartBreak(1), streaming(2, "It opens"))
			}
			b, _ := historyTestBot(t, newAnthropicStub(t, stream))
			tg := b.tgBot.(*MockTelegramClient)
			(&voiceStubs{text: transcript}).install(t, b, tg)
			spoken := func() []string { return nil }
			if c.speaks {
				spoken = ttsRequests(t, b)
			}
			_ = captureErrorsLocked(t)
			sends := logSends(b)
			var audios, before atomic.Int32
			tg.SendAudioFunc = func(context.Context, *bot.SendAudioParams) (*models.Message, error) {
				audios.Add(1)
				before.Store(int32(len(sends.texts())))
				return &models.Message{ID: 3001}, nil
			}

			b.handleUpdate(context.Background(), nil, &models.Update{Message: voiceMessage(123, 906)})
			waitAllIdle(t, b)

			assert.Equal(t, c.spoken, spoken())
			assert.Equal(t, int32(len(c.spoken)), audios.Load())
			assert.Zero(t, before.Load(), "nothing before the audio")
			assert.Equal(t, c.texts, sends.texts())
			rows := replyRows(t, b, 123)
			require.Len(t, rows, 1)
			assert.Equal(t, c.filed, rows[0].Text)
		})
	}
}

// A sticker's answer is told apart from a failed call's: what was finished
// goes out, not the stock remark, and the notice after it, or alone.
func TestCutAnswer_OfASticker(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, c := range map[string]struct {
		stream []string
		want   []string
		filed  string
	}{
		"with text": {cutAfter(evCitedTextBlock(0, newsLocation, "😀"), evPartBreak(1), streaming(2, "And")),
			[]string{"😀", cutNotice, sourcesOf(newsURL)}, "😀\n\n" + cutNotice},
		"nothing finished": {cutAfter(streaming(0, "And")), []string{cutNotice}, cutNotice},
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t, c.stream))
			errs := captureErrorsLocked(t)
			sends := logSends(b)
			b.handleUpdate(context.Background(), nil, &models.Update{Message: stickerFrom(customer, 14)})
			waitAllIdle(t, b)
			assert.Equal(t, c.want, refless(sends.texts()...))
			assert.Equal(t, []string{c.filed}, refless(filedReplies(t, b, chatKey(customer.ID))...))
			assert.Equal(t, 1, strings.Count(errs.String(), "\n"), "one line: %s", errs.String())
		})
	}
}

// A photo's answer goes as a text's does.
func TestCutAnswer_OfAPhoto(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t, cutAfter(evTextBlock(0, "A receipt."), evPartBreak(1), streaming(2, "It"))))
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	_ = captureErrorsLocked(t)
	sends := logSends(b)
	b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: 14,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, Caption: "what is this?",
		Photo: []models.PhotoSize{{FileID: "p14", Width: 1, Height: 1}}}})
	waitAllIdle(t, b)
	assert.Equal(t, []string{"A receipt.", cutNotice}, refless(sends.texts()...))
}

// The next request holds the question, the part that went out with the
// notice, and the new question.
func TestCutAnswer_TheNextRequestHoldsIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range citedChats() {
		t.Run(c.name, func(t *testing.T) {
			stub := newAnthropicStub(t, cutAfter(evTextBlock(0, "At 9."), evPartBreak(1), streaming(2, "And")), answer("Yes."))
			b, _ := citedBot(t, c, false, stub)
			_ = captureErrorsLocked(t)
			sends := logSends(b)
			askIn(t, b, c, 900, "when does it open?")
			askIn(t, b, c, 901, "every day?")
			assert.Equal(t, []string{"At 9.", cutNotice, "Yes."}, refless(sends.texts()...))
			assert.Equal(t, []string{"At 9.\n\n" + cutNotice}, refless(assistantTexts(t, stub.body(t, 1))...))
			_, last := stub.lastMessage(t, 1)
			assert.Equal(t, "every day?", last)
		})
	}
}

// When a message of the finished part is lost, nothing more of it goes out,
// nor its sources, and one message says that something is missing. The send's
// failure is logged.
func TestCutAnswer_ALostPartGetsOneMessage(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stream := cutAfter(evCitedTextBlock(0, newsLocation, "One."), evPartBreak(1), evTextBlock(2, "Two."), evPartBreak(3), evTextBlock(4, "Three."))
	run := func(t *testing.T, b *Bot, ask *models.Update, line string) []string {
		(&voiceStubs{text: transcript}).install(t, b, b.tgBot.(*MockTelegramClient))
		errs := captureErrorsLocked(t)
		sends := logSends(b)
		sends.fail = func(_ context.Context, text string) error {
			if strings.Contains(text, "Two.") {
				return errBlocked
			}
			return nil
		}
		b.handleUpdate(context.Background(), nil, ask)
		waitAllIdle(t, b)
		assert.Contains(t, errs.String(), line)
		return refless(sends.texts()...)
	}
	for _, c := range citedChats() {
		t.Run(c.name, func(t *testing.T) {
			b, _ := citedBot(t, c, false, newAnthropicStub(t, stream))
			want := []string{"One.", cutNotice}
			if c.drafts {
				want = []string{cutNotice}
			}
			assert.Equal(t, want, run(t, b, c.ask(900, "what is new?"), errBlocked.Error()))
			assert.Equal(t, []string{strings.Join(want, "\n\n")}, refless(filedReplies(t, b, c.key)...))
		})
	}
	const held = "sending the finished part of an answer to chat"
	t.Run("a sticker", func(t *testing.T) {
		b, _ := historyTestBot(t, newAnthropicStub(t, stream))
		assert.Equal(t, []string{cutNotice}, run(t, b, &models.Update{Message: stickerFrom(customer, 14)}, held))
	})
	t.Run("a voice reply's text", func(t *testing.T) {
		b, _ := historyTestBot(t, newAnthropicStub(t, stream))
		assert.Equal(t, []string{cutRaw}, run(t, b, &models.Update{Message: voiceMessage(123, 906)}, held))
	})
}

// A clear of the whole conversation that catches the finished part before any
// of it went out has it written again, whole this time: neither the part nor
// its notice goes out.
func TestCutAnswer_CaughtByAClearIsWrittenAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	first := cutAfter(evTextBlock(0, staleText), evPartBreak(1), streaming(2, "And"))
	t.Run("a draft's final message", func(t *testing.T) {
		b, _, sends, turn, turnCtx, req := draftTurn(t)
		errs := captureErrorsLocked(t)
		useAnthropicStub(b, newAnthropicStub(t, first, answer("Tomorrow at 9.")))
		clearOnFirstClaim(b, func() {})
		b.runTurn(turn, turnCtx, req, func(ctx context.Context, out replyOutput) (string, error) {
			sinks := out.sinks()
			sinks.onProgress = nil // no draft on screen yet: one shown is not written again
			history, _ := b.snapshotForTurn(turn, b.getOrCreateChatMemory(chatKey(customer.ID)))
			return b.getAnthropicResponse(ctx, chatKey(customer.ID), history, false, "", "", "", false, "en", 0, sinks)
		})
		waitAllIdle(t, b)
		assert.NotContains(t, errs.String(), "model call failed", "no notice was made")
		_, sent := sends.snapshot()
		assert.Equal(t, []string{clearedNotice, "Tomorrow at 9."}, sent)
	})
	t.Run("a sticker's answer", func(t *testing.T) {
		b, _ := historyTestBot(t, newAnthropicStub(t, first, answer("😀")))
		b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
		errs := captureErrorsLocked(t)
		sends := installSends(b.tgBot.(*MockTelegramClient), nil)
		askedAndAnswered(t, b, customer)
		clearOnFirstClaim(b, func() {})
		b.handleUpdate(context.Background(), nil, &models.Update{Message: stickerFrom(customer, 14)})
		waitAllIdle(t, b)
		assert.NotContains(t, errs.String(), "model call failed", "no notice was made")
		_, sent := sends.snapshot()
		assert.Equal(t, []string{clearedNotice, "😀"}, sent)
	})
	t.Run("a voice reply's text", func(t *testing.T) {
		b, _ := historyTestBot(t, newAnthropicStub(t, first, answer("Tomorrow at 9.")))
		tg := b.tgBot.(*MockTelegramClient)
		b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
		(&voiceStubs{text: transcript}).install(t, b, tg)
		errs := captureErrorsLocked(t)
		sends := installSends(tg, nil)
		asker := &models.User{ID: 123, Username: "owner"}
		askedAndAnswered(t, b, asker)
		hooked := false
		hook := func(*chatTurn) {
			if !hooked {
				hooked = true
				b.handleUpdate(context.Background(), nil, privateCommand(asker, 10, "/clear"))
			}
		}
		b.beforeClaim.Store(&hook)
		b.handleUpdate(context.Background(), nil, &models.Update{Message: voiceMessage(asker.ID, 14)})
		waitAllIdle(t, b)
		assert.NotContains(t, errs.String(), "model call failed", "no notice was made")
		_, sent := sends.snapshot()
		assert.Equal(t, []string{clearedNotice, "Tomorrow at 9."}, sent)
	})
	t.Run("segments that were all refused, at the notice", func(t *testing.T) {
		stub := newAnthropicStub(t, first, answer("Tomorrow at 9."))
		b, _ := historyTestBot(t, stub)
		b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
		_ = captureErrorsLocked(t)
		sends := installSends(b.tgBot.(*MockTelegramClient), func(_ int, text string) error {
			if text == staleText {
				return errBlocked
			}
			return nil
		})
		askedAndAnswered(t, b, customer)
		var claims atomic.Int32
		hook := func(*chatTurn) {
			if claims.Add(1) == 2 {
				b.handleUpdate(context.Background(), nil, privateCommand(customer, 10, "/clear"))
			}
		}
		b.beforeClaim.Store(&hook)
		b.handleUpdate(context.Background(), nil, directText(12, customer, "Q12: and tomorrow?"))
		waitAllIdle(t, b)
		_, sent := sends.snapshot()
		assert.Equal(t, []string{clearedNotice, "Tomorrow at 9."}, sent)
	})
}

// A Stop, a clear or a disabled connection that comes once the finished part
// is on its way wins: no notice follows, in any kind of reply, whether the
// connection or a limit on its length ended the answer.
func TestCutAnswer_NoNoticeOnceTheTurnIsStopped(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, stream := range map[string][]string{
		"cut short":    cutAfter(evTextBlock(0, "One."), evPartBreak(1), streaming(2, "Two")),
		"at its limit": evStream(evTextBlock(0, "One."), evMessageEnd("max_tokens")),
	} {
		t.Run(name, func(t *testing.T) { noNoticeOnceStopped(t, stream) })
	}
}

// noNoticeOnceStopped is that test for the response stream, whose finished
// part is "One.".
func noNoticeOnceStopped(t *testing.T, stream []string) {
	stop := func(t *testing.T, b *Bot, turn *chatTurn) { assert.True(t, b.stopTurn(turn.conv, int(turn.seq))) }
	clearAll := func(from *models.User) func(*testing.T, *Bot, *chatTurn) {
		return func(_ *testing.T, b *Bot, _ *chatTurn) {
			b.handleUpdate(context.Background(), nil, privateCommand(from, 6000, "/clear"))
		}
	}
	disable := func(_ *testing.T, b *Bot, _ *chatTurn) { disableBC1(b) }
	chats := citedChats()
	asker := &models.User{ID: 123, Username: "owner"}
	for _, c := range []struct {
		name   string
		drafts bool
		ask    *models.Update
		k      convKey
		act    func(*testing.T, *Bot, *chatTurn)
		sent   []string
		filed  []string
	}{
		{"a Stop, of a draft", true, chats[3].ask(900, "new?"), chats[3].key, stop, []string{"One."}, []string{"One."}},
		{"a clear, of a draft", true, chats[3].ask(900, "new?"), chats[3].key, clearAll(citedAsker), []string{"One.", clearedNotice}, nil},
		{"a clear, of segments", false, chats[2].ask(900, "new?"), chats[2].key, clearAll(citedAsker), []string{"One.", clearedNotice}, nil},
		{"a disable, in a Business chat", false, chats[1].ask(900, "new?"), shopChat, disable, []string{"One."}, []string{"One."}},
		{"a clear, of a sticker's answer", false, &models.Update{Message: stickerFrom(customer, 900)}, chatKey(customer.ID), clearAll(customer), []string{"One.", clearedNotice}, nil},
		{"a clear, of a voice reply's text", false, &models.Update{Message: voiceMessage(123, 900)}, chatKey(123), clearAll(asker), []string{"One.", clearedNotice}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t, stream))
			b.config.StreamDrafts = c.drafts
			b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
			(&voiceStubs{text: transcript}).install(t, b, b.tgBot.(*MockTelegramClient))
			errs := captureErrorsLocked(t)
			var running atomic.Pointer[chatTurn]
			hook := func(turn *chatTurn) { running.Store(turn) }
			b.beforeClaim.Store(&hook)
			sends := logSends(b)
			acted := make(chan struct{})
			sends.fail = func(_ context.Context, text string) error {
				if text == "One." {
					go func() { // the send has its own message out, and the update handler its own
						defer close(acted)
						c.act(t, b, running.Load())
					}()
					if c.name == "a Stop, of a draft" || strings.HasPrefix(c.name, "a disable") {
						<-acted
					} else {
						require.Eventually(t, func() bool { return b.clearedTurn(running.Load()) }, 10*time.Second, time.Millisecond)
					}
				}
				return nil
			}
			b.handleUpdate(context.Background(), nil, c.ask)
			await(t, acted, "what stops the turn")
			waitAllIdle(t, b)
			assert.ElementsMatch(t, c.sent, sends.texts())
			assert.Equal(t, c.filed, filedReplies(t, b, c.k))
			assert.NotContains(t, errs.String(), "model call failed")
		})
	}

	// The Stop comes between the cut and the draft's final message: the
	// finished part goes out all the same, not what the draft last showed.
	t.Run("a Stop, before the final message", func(t *testing.T) {
		b, _, sends, turn, turnCtx, req := draftTurn(t)
		_ = captureErrorsLocked(t)
		useAnthropicStub(b, newAnthropicStub(t, stream))
		b.runTurn(turn, turnCtx, req, func(ctx context.Context, out replyOutput) (string, error) {
			sinks := out.sinks()
			sinks.onProgress = nil // the draft shows nothing yet: the final message holds it all
			history, _ := b.snapshotForTurn(turn, b.getOrCreateChatMemory(chatKey(customer.ID)))
			text, err := b.getAnthropicResponse(ctx, chatKey(customer.ID), history, false, "", "", "", false, "en", 0, sinks)
			assert.True(t, b.stopTurn(turn.conv, int(turn.seq)))
			return text, err
		})
		waitAllIdle(t, b)
		_, sent := sends.snapshot()
		assert.Equal(t, []string{"One."}, sent)
	})
}

// An edit that restarts a turn before anything of it showed: its stream's cut,
// or its limit, says nothing, and the rerun answers.
func TestCutAnswer_ARestartedTurnSaysNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, end := range map[string][]string{"cut short": nil, "at its limit": append(evTextBlock(1, "Two")[2:], evMessageEnd("max_tokens")...)} {
		t.Run(name, func(t *testing.T) {
			restartedTurnSaysNothing(t, cutAfter(evTextBlock(0, "One."), []string{readMarker}, streaming(1, "Two"), end))
		})
	}
}

// restartedTurnSaysNothing is that test for the response events.
func restartedTurnSaysNothing(t *testing.T, events []string) {
	t.Helper()
	logged := captureErrorsLocked(t)
	at := eventIndex(t, events, readMarker) + 1
	stub, open := newGatedAnthropicStub(t, events, at, answer("Whole."))
	c := citedChats()[2]
	b, _ := citedBot(t, c, false, stub)
	sends := logSends(b)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, c.ask(900, "new?"))
	}()
	stub.awaitHeld(t)
	require.Eventually(t, func() bool { return strings.Contains(logged.String(), readMarkerLogged) }, 10*time.Second, time.Millisecond)
	b.handleUpdate(context.Background(), nil, &models.Update{EditedMessage: &models.Message{
		ID: 900, Chat: models.Chat{ID: citedAsker.ID, Type: models.ChatTypePrivate}, From: citedAsker, Text: "what is new?"}})
	open()
	await(t, done, "the first turn")
	waitAllIdle(t, b)
	assert.Equal(t, []string{"Whole."}, sends.texts())
	assert.NotContains(t, logged.String(), "model call failed")
}

// A response that has its stop reason is complete, though its stream ended
// before message_stop. One that a limit on its length ended has a notice of
// its own (answer_limit_test.go).
func TestCutAnswer_AStopReasonIsNoCut(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, c := range map[string]struct {
		stream []string
		want   string
	}{
		"no message_stop":             {evStream(evTextBlock(0, "At 9."), evMessageEnd("end_turn")[:1]), "At 9."},
		"max_tokens, nothing written": {evStream(evMessageEnd("max_tokens")), "generic"},
		"end_turn, nothing written":   {evStream(evMessageEnd("end_turn")[:1]), "generic"},
		"an error":                    {append(evStream(streaming(0, "At")), overloadedEvent), "generic"},
	} {
		for _, chat := range citedChats() {
			t.Run(name+", in "+chat.name, func(t *testing.T) {
				b, _ := citedBot(t, chat, false, newAnthropicStub(t, c.stream))
				_ = captureErrorsLocked(t)
				sends := logSends(b)
				askIn(t, b, chat, 900, "when does it open?")
				want := c.want
				if want == "generic" {
					want = genericReply(b)
				}
				assert.Equal(t, []string{want}, refless(sends.texts()...))
			})
		}
	}
}

// The status message is deleted before the notice, as before an error reply.
func TestCutAnswer_FollowsTheStatusMessagesDeletion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const note = "Checking the hours next."
	for _, c := range []struct {
		name   string
		ask    *models.Update
		blocks [][]string
		held   int
		want   []string
	}{
		{"a group turn", textUpdate(-1002, 900, citedAsker, "is it open?"),
			[][]string{evTextBlock(0, "The farm reopened."), evThinkingBlock(1, note)}, 2,
			[]string{"send The farm reopened.", "send note", "delete note", "send " + cutNotice}},
		{"a voice note", &models.Update{Message: voiceMessage(123, 906)},
			[][]string{evThinkingBlock(0, note), evTextBlock(1, "The farm reopened.")}, 1,
			[]string{"send note", "audio", "delete note", "send " + cutRaw}},
	} {
		t.Run(c.name, func(t *testing.T) {
			last := len(c.blocks) + 1
			stream := cutAfter(append(slices.Clone(c.blocks), streaming(last-1, "It"))...)
			stub, open := newGatedAnthropicStub(t, stream, len(evStream(c.blocks[:c.held]...)))
			b, _ := historyTestBot(t, stub)
			tg := b.tgBot.(*MockTelegramClient)
			(&voiceStubs{text: transcript}).install(t, b, tg)
			ttsRequests(t, b)
			setNotes(b, true)
			b.statusFirstDelay = time.Millisecond
			_ = captureErrorsLocked(t)
			rec := &turnTelegram{nextID: 100}
			rec.install(tg)
			tg.SendAudioFunc = func(context.Context, *bot.SendAudioParams) (*models.Message, error) {
				rec.record(turnCall{kind: "audio"})
				return &models.Message{ID: 3001}, nil
			}
			noteID := func() int {
				for _, call := range rec.snapshot() {
					if call.kind == "send" && strings.Contains(call.text, note) {
						return call.id
					}
				}
				return 0
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(context.Background(), nil, c.ask)
			}()
			require.Eventually(t, func() bool { return noteID() != 0 }, 5*time.Second, time.Millisecond, "the note on screen")
			open()
			await(t, done, "the turn")
			waitAllIdle(t, b)

			var calls []string
			for _, call := range rec.snapshot() {
				switch {
				case call.kind == "audio":
					calls = append(calls, "audio")
				case call.id == noteID():
					calls = append(calls, call.kind+" note")
				default:
					calls = append(calls, call.kind+" "+refless(call.text)[0])
				}
			}
			assert.Equal(t, c.want, calls)
		})
	}
}

// A disable that lands while a voice reply is being spoken, or that stopped
// the connection a moment before it stops the turn: nothing goes out, and no
// failure is logged, neither the speech's nor the cut's.
func TestCutAnswer_AVoiceReplyWhoseConnectionStops(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, stopConn := range map[string]func(*Bot){
		"the turn stopped": disableBC1,
		"the turn not stopped yet": func(b *Bot) {
			b.businessConnsMu.Lock()
			defer b.businessConnsMu.Unlock()
			conn := b.businessConns["bc1"]
			conn.enabled = false
			b.businessConns["bc1"] = conn
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t, cutAfter(evTextBlock(0, "One."), evPartBreak(1), streaming(2, "Two"))))
			tg := b.tgBot.(*MockTelegramClient)
			b.config.Business.VoiceNotes = true
			(&voiceStubs{text: transcript}).install(t, b, tg)
			tts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				stopConn(b)
				_, _ = io.WriteString(w, "ID3-audio")
			}))
			t.Cleanup(tts.Close)
			b.ttsURL = tts.URL + "/"
			var audios atomic.Int32
			tg.SendAudioFunc = func(context.Context, *bot.SendAudioParams) (*models.Message, error) {
				audios.Add(1)
				return &models.Message{ID: 3001}, nil
			}
			errs := captureErrorsLocked(t)
			sends := logSends(b)

			b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 5,
				Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
				Voice: &models.Voice{FileID: "voice-file"}}})
			waitAllIdle(t, b)

			require.True(t, b.connectionStopped("bc1"))
			assert.Empty(t, sends.texts())
			assert.Zero(t, audios.Load())
			assert.Empty(t, filedReplies(t, b, shopChat))
			assert.NotContains(t, errs.String(), "falling back to text")
			assert.NotContains(t, errs.String(), "model call failed")
		})
	}
}
