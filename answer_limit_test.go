package main

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An answer can stop at a limit on its length, max_tokens or the model's
// context window: all it wrote goes out as an answer does, its last block,
// broken off, included, and then one message says that it is unfinished, as
// after an answer its connection cut short (answer_cut_test.go).

const (
	// limitNotice is that message, as refless shows it.
	limitNotice = "Sorry, my answer reached its length limit before it was finished. Ask me to continue if you want the rest. (ref)"
	// limitRaw and windowRaw are what a sender who is shown raw errors reads
	// instead, at max_tokens 4096 and at the context window.
	limitRaw  = "⚠️ The answer stopped at max_tokens=4096 before it was finished. Ask me to continue, or raise max_tokens."
	windowRaw = "⚠️ The answer stopped at the model's context window before it was finished."
)

// limits are the stop reasons of an answer that stopped at its limit, with
// what the log and a sender who is shown raw errors read for each.
var limits = map[string]struct{ logged, raw string }{
	"max_tokens":                    {"the answer stopped at max_tokens=4096 before it was finished", limitRaw},
	"model_context_window_exceeded": {"the answer stopped at the model's context window before it was finished", windowRaw},
}

// In every chat what was written goes out, then the notice, to the same
// place, then the sources. The reply is filed with its notice, and the log
// says it once, with the notice's reference and without the answer.
func TestAnswerLimit_WhatWasWrittenGoesOutThenTheNotice(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for stop, limit := range limits {
		for _, c := range citedChats() {
			t.Run(stop+", in "+c.name, func(t *testing.T) {
				stub := newAnthropicStub(t, evStream(evCitedTextBlock(0, newsLocation, "The farm reopened."), evPartBreak(1),
					evTextBlock(2, "It opens at"), evMessageEnd(stop)))
				b, _ := citedBot(t, c, false, stub)
				b.config.MaxTokens = 4096
				errs := captureErrorsLocked(t)
				sends := logSends(b)

				askIn(t, b, c, 900, "is it open?")

				whole := "The farm reopened.\n\nIt opens at"
				want := []string{"The farm reopened.", "It opens at"}
				if c.drafts {
					want = []string{whole}
				}
				sent := sends.texts()
				assert.Equal(t, append(want, limitNotice, sourcesOf(newsURL)), refless(sent...))
				for _, p := range sends.params() {
					assert.Equal(t, c.key.chatID, p.ChatID)
					assert.Equal(t, c.key.businessConnectionID, p.BusinessConnectionID)
				}
				assert.Equal(t, []string{whole + "\n\n" + limitNotice}, refless(filedReplies(t, b, c.key)...))
				assert.Len(t, stub.requestBetas(), 1, "the model is not asked again")
				assert.Equal(t, 1, strings.Count(errs.String(), "\n"), "one line: %s", errs.String())
				assert.Contains(t, errs.String(), limit.logged)
				assert.NotContains(t, errs.String(), "farm")
				ref := errorRefIn.FindString(sent[len(sent)-2])
				require.NotEmpty(t, ref)
				assert.Contains(t, errs.String(), ref)
			})
		}
	}
}

// The limit can be reached at a later step of the turn, by a response that
// wrote nothing itself too: the text of the steps before it is there. A limit
// is told whatever the stream does after the stop reason.
func TestAnswerLimit_AtALaterStepOfTheTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	paused := evStream(evTextBlock(0, "One."), evMessageEnd("pause_turn"))
	for name, c := range map[string]struct {
		streams [][]string
		want    []string
	}{
		"after a pause":                  {[][]string{paused, evStream(evTextBlock(0, "Two"), evMessageEnd("max_tokens"))}, []string{"One.", "Two", limitNotice}},
		"after a pause, nothing written": {[][]string{paused, evStream(evThinkingBlock(0, ""), evMessageEnd("max_tokens"))}, []string{"One.", limitNotice}},
		"the connection drops after it":  {[][]string{append(evStream(evTextBlock(0, "One"), evMessageEnd("max_tokens")[:1]), connDropped)}, []string{"One", limitNotice}},
		"no message_stop":                {[][]string{evStream(evTextBlock(0, "One"), evMessageEnd("max_tokens")[:1])}, []string{"One", limitNotice}},
		"only the last response's counts": {[][]string{paused, evStream(evTextBlock(0, "Two."), evMessageEnd("end_turn"))},
			[]string{"One.", "Two."}},
	} {
		t.Run(name, func(t *testing.T) {
			chat := citedChats()[2]
			b, _ := citedBot(t, chat, false, newAnthropicStub(t, c.streams...))
			_ = captureErrorsLocked(t)
			sends := logSends(b)
			askIn(t, b, chat, 900, "new?")
			assert.Equal(t, c.want, refless(sends.texts()...))
		})
	}
}

// With no text at all the call failed, and gets the ordinary error reply, a
// sticker its stock remark; the log names the limit.
func TestAnswerLimit_WithNothingWrittenItIsAFailedCall(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stream := evStream(evThinkingBlock(0, "a long thought"), evMessageEnd("max_tokens"))
	ask := func(t *testing.T, update *models.Update) (*Bot, []string) {
		b, _ := historyTestBot(t, newAnthropicStub(t, stream))
		errs := captureErrorsLocked(t)
		sends := logSends(b)
		b.handleUpdate(context.Background(), nil, update)
		waitAllIdle(t, b)
		assert.Equal(t, 1, strings.Count(errs.String(), "\n"), "one line: %s", errs.String())
		assert.Contains(t, errs.String(), "output budget exhausted before any text")
		return b, refless(sends.texts()...)
	}
	t.Run("a text", func(t *testing.T) {
		b, sent := ask(t, directText(900, customer, "is it open?"))
		assert.Equal(t, []string{genericReply(b)}, sent)
	})
	t.Run("a sticker", func(t *testing.T) {
		_, sent := ask(t, &models.Update{Message: stickerFrom(customer, 14)})
		assert.Equal(t, []string{"That's a cool sticker!"}, sent)
	})
}

// A sender who is shown raw errors reads the limit the answer reached.
func TestAnswerLimit_AnOwnerReadsTheLimit(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for stop, limit := range limits {
		t.Run(stop, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t, evStream(evTextBlock(0, "At"), evMessageEnd(stop))))
			b.config.MaxTokens = 4096
			_ = captureErrorsLocked(t)
			sends := logSends(b)
			b.handleUpdate(context.Background(), nil, directText(900, owner, "is it open?"))
			waitAllIdle(t, b)
			assert.Equal(t, []string{"At", limit.raw}, sends.texts())
		})
	}
}

// A voice reply speaks what was written, or sends it as text when it cannot
// be spoken; the notice is text, never spoken, and one row holds both.
func TestAnswerLimit_OfAVoiceReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, speaks := range []bool{true, false} {
		name := "as text"
		if speaks {
			name = "spoken"
		}
		t.Run(name, func(t *testing.T) {
			const part = "The farm reopened and"
			b, _ := historyTestBot(t, newAnthropicStub(t, evStream(evCitedTextBlock(0, newsLocation, part), evMessageEnd("max_tokens"))))
			b.config.MaxTokens = 4096
			tg := b.tgBot.(*MockTelegramClient)
			(&voiceStubs{text: transcript}).install(t, b, tg)
			wantTexts, wantSpoken := []string{part, limitRaw, sourcesOf(newsURL)}, []string(nil)
			spoken := func() []string { return nil }
			if speaks {
				spoken = ttsRequests(t, b)
				wantTexts, wantSpoken = wantTexts[1:], []string{part}
			}
			_ = captureErrorsLocked(t)
			sends := logSends(b)
			var before atomic.Int32
			tg.SendAudioFunc = func(context.Context, *bot.SendAudioParams) (*models.Message, error) {
				before.Store(int32(len(sends.texts())))
				return &models.Message{ID: 3001}, nil
			}

			b.handleUpdate(context.Background(), nil, &models.Update{Message: voiceMessage(123, 906)})
			waitAllIdle(t, b)

			assert.Equal(t, wantSpoken, spoken())
			assert.Zero(t, before.Load(), "nothing before the audio")
			assert.Equal(t, wantTexts, sends.texts())
			rows := replyRows(t, b, 123)
			require.Len(t, rows, 1)
			assert.Equal(t, part+"\n\n"+limitRaw, rows[0].Text)
		})
	}
}

// A sticker's and a photo's answers go as a text's does.
func TestAnswerLimit_OfAStickerAndAPhoto(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, message := range map[string]*models.Message{
		"a sticker": stickerFrom(customer, 14),
		"a photo": {ID: 14, Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, Caption: "what is this?",
			Photo: []models.PhotoSize{{FileID: "p14", Width: 1, Height: 1}}},
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t, evStream(evCitedTextBlock(0, newsLocation, "A receipt for"), evMessageEnd("max_tokens"))))
			serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
			errs := captureErrorsLocked(t)
			sends := logSends(b)
			b.handleUpdate(context.Background(), nil, &models.Update{Message: message})
			waitAllIdle(t, b)
			assert.Equal(t, []string{"A receipt for", limitNotice, sourcesOf(newsURL)}, refless(sends.texts()...))
			assert.Equal(t, []string{"A receipt for\n\n" + limitNotice}, refless(filedReplies(t, b, chatKey(customer.ID))...))
			assert.Equal(t, 1, strings.Count(errs.String(), "\n"), "one line: %s", errs.String())
		})
	}
}

// Asked to continue, the model has what went out of its answer: the next
// request holds the question, the part with its notice, and what was asked.
func TestAnswerLimit_TheModelCanContinue(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range citedChats() {
		t.Run(c.name, func(t *testing.T) {
			stub := newAnthropicStub(t, evStream(evTextBlock(0, "It opens at"), evMessageEnd("max_tokens")), answer("9."))
			b, _ := citedBot(t, c, false, stub)
			_ = captureErrorsLocked(t)
			sends := logSends(b)
			askIn(t, b, c, 900, "when does it open?")
			askIn(t, b, c, 901, "continue")
			assert.Equal(t, []string{"It opens at", limitNotice, "9."}, refless(sends.texts()...))
			assert.Equal(t, []string{"It opens at\n\n" + limitNotice}, refless(assistantTexts(t, stub.body(t, 1))...))
			_, last := stub.lastMessage(t, 1)
			assert.Equal(t, "continue", last)
		})
	}
}
