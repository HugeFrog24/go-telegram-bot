package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// H1: every message the bot writes into a chat, but for its progress notes,
// a reply's drafts, a voice reply's audio and a reply's sources, which go
// out on their own (delivery.go's header), goes out through one length-aware path, rides out
// flood control within a bound, and the bot records only what reached the
// user.

// sendStub stands in for sendMessage. It refuses, as Telegram does, a text
// over 4096 UTF-16 code units, and a call fail names; it delivers every
// other with the next message id from 2001. A send on a context already
// ended is refused before it counts.
type sendStub struct {
	mu     sync.Mutex
	calls  []string // every text it was asked to send, in order
	sent   []string // the texts it delivered
	ids    []int    // their message ids
	nextID int
	fail   func(call int, text string) error // call counts from 1
}

func installSends(tg *MockTelegramClient, fail func(call int, text string) error) *sendStub {
	s := &sendStub{nextID: 2000, fail: fail}
	tg.SendMessageFunc = func(ctx context.Context, p *bot.SendMessageParams) (*models.Message, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.calls = append(s.calls, p.Text)
		if utf16Len(p.Text) > telegramMessageLimit {
			return nil, fmt.Errorf("%w, Bad Request: message is too long", bot.ErrorBadRequest)
		}
		if s.fail != nil {
			if err := s.fail(len(s.calls), p.Text); err != nil {
				return nil, err
			}
		}
		s.nextID++
		s.sent, s.ids = append(s.sent, p.Text), append(s.ids, s.nextID)
		return &models.Message{ID: s.nextID}, nil
	}
	return s
}

func (s *sendStub) snapshot() (calls, sent []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...), append([]string(nil), s.sent...)
}

func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

// flooded is the 429 Telegram's flood control answers with.
func flooded(retryAfter int) error {
	return &bot.TooManyRequestsError{Message: "too many requests, Too Many Requests: retry after", RetryAfter: retryAfter}
}

// errBlocked is a send Telegram refuses for good.
var errBlocked = fmt.Errorf("%w, Forbidden: bot was blocked by the user", bot.ErrorForbidden)

// recordFloodWaits makes b's flood-control waits end at once, and records
// each.
func recordFloodWaits(b *Bot) func() []time.Duration {
	var mu sync.Mutex
	var waits []time.Duration
	b.floodAfter = func(d time.Duration) <-chan time.Time {
		mu.Lock()
		waits = append(waits, d)
		mu.Unlock()
		ch := make(chan time.Time, 1)
		ch <- time.Now()
		return ch
	}
	return func() []time.Duration {
		mu.Lock()
		defer mu.Unlock()
		return append([]time.Duration(nil), waits...)
	}
}

// replyRows is every reply of the bot's stored for the chat that is no
// notice: the turn replies in the conversation.
func replyRows(t *testing.T, b *Bot, chatID int64) []Message {
	t.Helper()
	var rows []Message
	require.NoError(t, b.db.Where("chat_id = ? AND is_user = ? AND (aside = ? OR aside IS NULL)", chatID, false, false).
		Order("id").Find(&rows).Error)
	return rows
}

// answerStream is a model answer in one part per text: a text block each,
// the second and later each after a part break (evPartBreak), so each is a
// run of its own, a segment of its own.
func answerStream(texts ...string) []string {
	var parts [][]string
	for i, text := range texts {
		if i > 0 {
			parts = append(parts, evPartBreak(2*i-1))
		}
		parts = append(parts, evTextBlock(2*i, text))
	}
	return evStream(append(parts, evMessageEnd("end_turn"))...)
}

// longAnswer is a reply Telegram takes as three messages: a paragraph of
// 3000 characters, then 2500 emoji, 5000 UTF-16 code units, which a count of
// characters would let through as one message.
var (
	longAnswerPara  = strings.TrimSpace(strings.Repeat("The candle farm is in the Farm tab. ", 84))
	longAnswerEmoji = strings.Repeat("😀", 2500)
	longAnswer      = longAnswerPara + "\n\n" + longAnswerEmoji
)

// An over-long text block is split into messages Telegram takes, counted in
// UTF-16 code units, and the reply recorded is the whole block.
func TestDelivery_AnOverLongBlockIsSplit(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, drafts := range []bool{false, true} {
		t.Run(fmt.Sprintf("drafts %v", drafts), func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t, answerStream(longAnswer)))
			b.config.StreamDrafts = drafts
			sends := installSends(b.tgBot.(*MockTelegramClient), nil)

			b.handleUpdate(context.Background(), nil, directText(10, customer, "Where is the candle farm?"))
			waitAllIdle(t, b)

			calls, sent := sends.snapshot()
			assert.Equal(t, []string{longAnswerPara, strings.Repeat("😀", 2048), strings.Repeat("😀", 452)}, sent)
			assert.Equal(t, sent, calls, "nothing was refused")
			rows := replyRows(t, b, customer.ID)
			require.Len(t, rows, 1)
			assert.Equal(t, longAnswer, rows[0].Text)
			assert.Equal(t, []int{2001, 2002, 2003}, rows[0].TelegramMessageIDs)
		})
	}
}

// A notice is split the same way.
func TestDelivery_AnOverLongNoticeIsSplit(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	sends := installSends(b.tgBot.(*MockTelegramClient), nil)

	require.NoError(t, b.sendResponse(context.Background(), replyTarget{chatID: customer.ID}, longAnswer))

	_, sent := sends.snapshot()
	assert.Equal(t, []string{longAnswerPara, strings.Repeat("😀", 2048), strings.Repeat("😀", 452)}, sent)
}

// A draft shows no more than one message holds, counted the same way.
func TestDelivery_ADraftIsClampedToOneMessage(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assert.Equal(t, strings.Repeat("😀", 2048), clampToTelegram(strings.Repeat("😀", 2500)))
	assert.Equal(t, "short", clampToTelegram("short"))
}

// A 429 is waited out for its retry_after, and the message then goes out
// once.
func TestDelivery_A429ThenSuccessIsDeliveredOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t, answerStream("Open the Farm tab.")))
	waits := recordFloodWaits(b)
	sends := installSends(b.tgBot.(*MockTelegramClient), func(call int, _ string) error {
		if call == 1 {
			return flooded(3)
		}
		return nil
	})

	b.handleUpdate(context.Background(), nil, directText(10, customer, "Where is the candle farm?"))
	waitAllIdle(t, b)

	calls, sent := sends.snapshot()
	assert.Equal(t, []string{"Open the Farm tab.", "Open the Farm tab."}, calls, "sent again after the 429")
	assert.Equal(t, []string{"Open the Farm tab."}, sent, "and delivered once")
	assert.Equal(t, []time.Duration{3 * time.Second}, waits(), "after its retry_after")
	rows := replyRows(t, b, customer.ID)
	require.Len(t, rows, 1)
	assert.Equal(t, []int{2001}, rows[0].TelegramMessageIDs)
	assert.NotNil(t, storedRow(t, b, customer.ID, "Where is the candle farm?").AnsweredOn)
}

// Flood control is ridden out within a bound: at most sendAttempts sends of
// one message, and no wait longer than what is left of the delivery's
// budget.
func TestDelivery_FloodRetriesAreBounded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	cases := []struct {
		name       string
		retryAfter int
		calls      int
		waits      []time.Duration
	}{
		{"a short wait, every time", 1, sendAttempts, []time.Duration{time.Second, time.Second}},
		{"a wait past the budget", int(floodWaitBudget/time.Second) + 1, 1, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t, answerStream("Open the Farm tab.")))
			waits := recordFloodWaits(b)
			sends := installSends(b.tgBot.(*MockTelegramClient), func(int, string) error { return flooded(c.retryAfter) })

			b.handleUpdate(context.Background(), nil, directText(10, customer, "Where is the candle farm?"))
			waitAllIdle(t, b)

			calls, sent := sends.snapshot()
			assert.Len(t, calls, c.calls)
			assert.Empty(t, sent)
			assert.Equal(t, c.waits, waits())
			assert.Empty(t, replyRows(t, b, customer.ID), "nothing reached the user: nothing is recorded")
		})
	}
}

// A delivery that fails for good records nothing, in segments and after a
// draft alike: no reply row, nothing in memory, and the question is not
// answered. The conversation's next turn answers it: its request holds both
// questions, ends with the new one, and its reply answers both.
func TestDelivery_APermanentFailureStoresNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, drafts := range []bool{false, true} {
		t.Run(fmt.Sprintf("drafts %v", drafts), func(t *testing.T) {
			stub := newAnthropicStub(t, answerStream("Open the Farm tab."), answerStream("Both are in the Farm tab."))
			b, _ := historyTestBot(t, stub)
			b.config.StreamDrafts = drafts
			down := true
			var downMu sync.Mutex
			sends := installSends(b.tgBot.(*MockTelegramClient), func(int, string) error {
				downMu.Lock()
				defer downMu.Unlock()
				if down {
					return errBlocked
				}
				return nil
			})

			b.handleUpdate(context.Background(), nil, directText(10, customer, "Where is the candle farm?"))
			waitAllIdle(t, b)

			calls, sent := sends.snapshot()
			require.Equal(t, []string{"Open the Farm tab."}, calls, "sent once: a refusal is final")
			assert.Empty(t, sent)
			assert.Empty(t, replyRows(t, b, customer.ID), "no reply is recorded")
			assert.Nil(t, storedRow(t, b, customer.ID, "Where is the candle farm?").AnsweredOn, "and the question is not answered")
			assert.Equal(t, []string{"Where is the candle farm?"}, memoryIn(b, chatKey(customer.ID)))

			downMu.Lock()
			down = false
			downMu.Unlock()
			b.handleUpdate(context.Background(), nil, directText(11, customer, "And the mill?"))
			waitAllIdle(t, b)

			require.Len(t, stub.requestBetas(), 2)
			assert.True(t, requestHas(t, stub, 1, "Where is the candle farm?"), "the next request holds the unanswered question")
			_, last := stub.lastMessage(t, 1)
			assert.Equal(t, "And the mill?", last)
			rows := replyRows(t, b, customer.ID)
			require.Len(t, rows, 1)
			assert.Equal(t, "Both are in the Farm tab.", rows[0].Text)
			assert.NotNil(t, storedRow(t, b, customer.ID, "Where is the candle farm?").AnsweredOn, "its reply answers both")
			assert.NotNil(t, storedRow(t, b, customer.ID, "And the mill?").AnsweredOn)
		})
	}
}

// A delivery that fails part of the way records the part that went out: the
// messages before the one that failed, of a long block split in segments,
// after a draft, or of a reply of several blocks. It answers the question:
// the user has a reply.
func TestDelivery_APartialFailureStoresWhatWasSent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	cases := []struct {
		name   string
		drafts bool
		blocks []string
		stored string
	}{
		{"a long block in segments", false, []string{longAnswer}, longAnswerPara},
		{"a long reply after a draft", true, []string{longAnswer}, longAnswerPara},
		{"a reply of two blocks", false, []string{"First, open the map.", "Then the Farm tab."}, "First, open the map."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t, answerStream(c.blocks...)))
			b.config.StreamDrafts = c.drafts
			installSends(b.tgBot.(*MockTelegramClient), func(call int, _ string) error {
				if call >= 2 {
					return errBlocked
				}
				return nil
			})

			b.handleUpdate(context.Background(), nil, directText(10, customer, "Where is the candle farm?"))
			waitAllIdle(t, b)

			rows := replyRows(t, b, customer.ID)
			require.Len(t, rows, 1)
			assert.Equal(t, c.stored, rows[0].Text, "what went out is recorded")
			assert.Equal(t, []int{2001}, rows[0].TelegramMessageIDs)
			assert.Equal(t, []string{"Where is the candle farm?", c.stored}, memoryIn(b, chatKey(customer.ID)))
			assert.NotNil(t, storedRow(t, b, customer.ID, "Where is the candle farm?").AnsweredOn)
		})
	}
}

// An error reply that cannot be sent records nothing either: the question
// stays unanswered, for the next turn.
func TestDelivery_AnUndeliveredErrorReplyStoresNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL("http://127.0.0.1:1"), option.WithAPIKey("test"), option.WithMaxRetries(0))
	sends := installSends(b.tgBot.(*MockTelegramClient), func(int, string) error { return errBlocked })

	b.handleUpdate(context.Background(), nil, directText(10, customer, "Where is the candle farm?"))
	waitAllIdle(t, b)

	calls, _ := sends.snapshot()
	require.Len(t, calls, 1, "the error reply was tried")
	assert.Empty(t, replyRows(t, b, customer.ID), "and is not recorded")
	assert.Nil(t, storedRow(t, b, customer.ID, "Where is the candle farm?").AnsweredOn)
	assert.Equal(t, []string{"Where is the candle farm?"}, memoryIn(b, chatKey(customer.ID)))
}

// A notice that cannot be sent leaves no row; one sent in part keeps the
// part that went out.
func TestDelivery_ANoticeStoresWhatWasSent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	installSends(b.tgBot.(*MockTelegramClient), func(_ int, text string) error {
		if text == "Rate limit exceeded. Please try again later." || text != longAnswerPara {
			return errBlocked
		}
		return nil
	})
	to := replyTarget{chatID: customer.ID}

	assert.Error(t, b.sendResponse(context.Background(), to, "Rate limit exceeded. Please try again later."))
	assert.Error(t, b.sendResponse(context.Background(), to, longAnswer))

	var notices []Message
	require.NoError(t, b.db.Where("chat_id = ? AND is_user = ?", customer.ID, false).Find(&notices).Error)
	require.Len(t, notices, 1, "the notice that never went out has no row")
	assert.Equal(t, longAnswerPara, notices[0].Text, "the one sent in part keeps the part that went out")
	assert.True(t, notices[0].Aside)
}

// The budget is the delivery's, not each message's: a reply of two
// messages, each flooded once for 20 s, waits for the first and gives up on
// the second, as 40 s is past the 30 s budget.
func TestDelivery_TheFloodBudgetIsTheDeliverys(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := setupBotForTest(t, 123)
	waits := recordFloodWaits(b)
	sends := installSends(tg, func(call int, _ string) error {
		if call == 1 || call == 3 {
			return flooded(20)
		}
		return nil
	})

	got, err := b.deliverTurnText(context.Background(), nil, nil, replyTarget{chatID: customer.ID}, longAnswerPara+"\n\n"+longAnswerPara, newFloodBudget())

	require.Error(t, err)
	calls, sent := sends.snapshot()
	assert.Len(t, calls, 3)
	assert.Equal(t, []string{longAnswerPara}, sent)
	assert.Equal(t, []time.Duration{20 * time.Second}, waits())
	assert.Equal(t, longAnswerPara, got.text, "what went out is the first message")
	assert.Equal(t, []int{2001}, got.ids)
}

// A wait for flood control ends with the delivery's context.
func TestDelivery_AFloodWaitEndsWithItsContext(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := setupBotForTest(t, 123)
	b.floodAfter = func(time.Duration) <-chan time.Time { return nil } // never ends by itself
	sends := installSends(tg, func(int, string) error { return flooded(1) })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	var got delivered
	go func() {
		var err error
		got, err = b.deliverTurnText(ctx, nil, nil, replyTarget{chatID: customer.ID}, "hello", newFloodBudget())
		done <- err
	}()
	require.Eventually(t, func() bool { calls, _ := sends.snapshot(); return len(calls) == 1 }, 5*time.Second, time.Millisecond)
	cancel()

	select {
	case err := <-done:
		assert.Error(t, err)
		assert.Empty(t, got.text, "a 429 is Telegram's refusal: nothing went out")
	case <-time.After(5 * time.Second):
		t.Fatal("the wait did not end with its context")
	}
}

// speakingTTS stands in for ElevenLabs' text to speech: every request gets
// audio back.
func speakingTTS(t *testing.T, b *Bot) {
	t.Helper()
	tts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "ID3-audio")
	}))
	t.Cleanup(tts.Close)
	b.ttsURL = tts.URL + "/"
}

// A voice note's answer is recorded only once it went out: as audio, with
// the audio's message; when the audio is refused, as the text it falls back
// to, with that message; and not at all when neither goes out, the note
// left unanswered.
func TestDelivery_AFailedVoiceSendIsNotStoredAsDelivered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	cases := []struct {
		name      string
		audioFail bool
		textFail  bool
		texts     []string
		ids       []int // the stored reply's messages; nil: no reply stored
	}{
		{"the audio goes out", false, false, nil, []int{3001}},
		{"the audio is refused, the text goes out", true, false, []string{"Open the Farm tab."}, []int{2001}},
		{"neither goes out", true, true, nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, tg := setupBotForTest(t, 123)
			useAnthropicStub(b, newAnthropicStub(t, candleFarmStream()))
			(&voiceStubs{text: transcript}).install(t, b, tg)
			speakingTTS(t, b)
			sends := installSends(tg, func(int, string) error {
				if c.textFail {
					return errBlocked
				}
				return nil
			})
			tg.SendAudioFunc = func(context.Context, *bot.SendAudioParams) (*models.Message, error) {
				if c.audioFail {
					return nil, errBlocked
				}
				return &models.Message{ID: 3001}, nil
			}
			const chatID = int64(123)

			b.handleUpdate(context.Background(), nil, &models.Update{Message: voiceMessage(chatID, 906)})
			waitAllIdle(t, b)

			_, sent := sends.snapshot()
			assert.Equal(t, c.texts, sent)
			rows := replyRows(t, b, chatID)
			if c.ids == nil {
				assert.Empty(t, rows, "nothing went out: nothing is recorded")
				assert.Nil(t, storedRow(t, b, chatID, transcript).AnsweredOn, "and the note is not answered")
				return
			}
			require.Len(t, rows, 1, "recorded once")
			assert.Equal(t, "Open the Farm tab.", rows[0].Text)
			assert.Equal(t, c.ids, rows[0].TelegramMessageIDs, "with the message it went out as")
			assert.NotNil(t, storedRow(t, b, chatID, transcript).AnsweredOn)
		})
	}
}

// Scoped H-A F3: nothing after a lost message is sent, in one delivery (M6:
// a send on after a lost chunk) and across a turn's segments alike, so no
// later part reads as if nothing were missing. What went out before the
// lost part is recorded, and answers the question.
func TestDelivery_NothingAfterALostMessageIsSent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("in one delivery", func(t *testing.T) {
		b, tg := setupBotForTest(t, 123)
		sends := installSends(tg, func(call int, _ string) error {
			if call == 2 {
				return errBlocked
			}
			return nil
		})
		three := strings.Join([]string{longAnswerPara, strings.ToUpper(longAnswerPara), longAnswerPara}, "\n\n")

		got, err := b.deliverTurnText(context.Background(), nil, nil, replyTarget{chatID: customer.ID}, three, newFloodBudget())

		require.ErrorIs(t, err, errBlocked)
		calls, sent := sends.snapshot()
		assert.Len(t, calls, 2, "the third message is never sent")
		assert.Equal(t, []string{longAnswerPara}, sent)
		assert.Equal(t, longAnswerPara, got.text, "what went out is the first message")
		assert.Equal(t, []int{2001}, got.ids)
		assert.True(t, got.lost, "and a part of it was lost")
	})
	t.Run("across segments", func(t *testing.T) {
		b, _ := historyTestBot(t, newAnthropicStub(t, answerStream("Step 1: open the map.", "Step 2: do NOT tap Sell.", "Step 3: tap Confirm.")))
		sends := installSends(b.tgBot.(*MockTelegramClient), func(call int, _ string) error {
			if call == 2 {
				return errBlocked
			}
			return nil
		})

		b.handleUpdate(context.Background(), nil, directText(10, customer, "How do I keep my item?"))
		waitAllIdle(t, b)

		calls, sent := sends.snapshot()
		assert.Equal(t, []string{"Step 1: open the map.", "Step 2: do NOT tap Sell."}, calls, "the third segment is never sent")
		assert.Equal(t, []string{"Step 1: open the map."}, sent)
		rows := replyRows(t, b, customer.ID)
		require.Len(t, rows, 1)
		assert.Equal(t, "Step 1: open the map.", rows[0].Text, "what went out is recorded")
		assert.NotNil(t, storedRow(t, b, customer.ID, "How do I keep my item?").AnsweredOn)
	})
}

// Ruling R-d (scoped H-A r2 F4, probe Q2 inverted): an error reply goes out
// after a lost part too, as it tells the user that something is missing;
// only the reply's content stops there. Here a segment of the turn's reply
// is refused, and the model call then fails: whether a part went out before
// it or none did, the error reply follows what went out, and is filed with
// it, answering the question.
func TestDelivery_AnErrorReplyGoesOutAfterALostPart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	overloaded := `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`
	for _, before := range []string{"", "Step 1: open the map."} {
		t.Run(fmt.Sprintf("after %q", before), func(t *testing.T) {
			blocks := [][]string{evTextBlock(0, "Step 2: tap Confirm.")}
			if before != "" {
				blocks = [][]string{evTextBlock(0, before), evPartBreak(1), evTextBlock(2, "Step 2: tap Confirm.")}
			}
			b, _ := historyTestBot(t, newAnthropicStub(t, append(evStream(blocks...), overloaded)))
			sends := installSends(b.tgBot.(*MockTelegramClient), func(_ int, text string) error {
				if text == "Step 2: tap Confirm." {
					return fmt.Errorf("%w, Bad Request: message can't be sent", bot.ErrorBadRequest)
				}
				return nil
			})

			b.handleUpdate(context.Background(), nil, directText(10, customer, "How do I keep my item?"))
			waitAllIdle(t, b)

			errorReply := genericReply(b) // its reference random (HC2-3): compared refless
			want := []string{errorReply}
			if before != "" {
				want = []string{before, errorReply}
			}
			_, sent := sends.snapshot()
			assert.Equal(t, want, refless(sent...), "the user is told that something went wrong")
			rows := replyRows(t, b, customer.ID)
			require.Len(t, rows, 1)
			assert.Equal(t, []string{strings.Join(want, "\n\n")}, refless(rows[0].Text), "what went out is filed")
			assert.Equal(t, strings.Join(sent, "\n\n"), rows[0].Text, "with the reference that went out")
			assert.True(t, answeredRow(t, b, "How do I keep my item?"))
		})
	}
}

// Scoped H-A F4 (probe PD2) inverted: a clear that stops the turn while its
// reply goes out in several messages stops the rest of them, before each
// message; here the final message after a draft, which goes out on the
// request's context that no clear cancels.
func TestDelivery_AClearStopsTheRestOfAReplyGoingOut(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, drafts := range []bool{false, true} {
		t.Run(fmt.Sprintf("drafts %v", drafts), func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t, answerStream(longAnswer)))
			b.config.StreamDrafts = drafts
			b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
			var cleared sync.Once
			sends := installSends(b.tgBot.(*MockTelegramClient), nil)
			inner := b.tgBot.(*MockTelegramClient).SendMessageFunc
			b.tgBot.(*MockTelegramClient).SendMessageFunc = func(ctx context.Context, p *bot.SendMessageParams) (*models.Message, error) {
				m, err := inner(ctx, p)
				if err == nil && p.Text == longAnswerPara {
					cleared.Do(func() { b.handleUpdate(context.Background(), nil, privateCommand(customer, 99, "/clear")) })
				}
				return m, err
			}

			b.handleUpdate(context.Background(), nil, directText(10, customer, "Where is the candle farm?"))
			waitAllIdle(t, b)

			_, sent := sends.snapshot()
			assert.Equal(t, []string{longAnswerPara, "Your chat history has been cleared."}, sent,
				"nothing of the stopped reply goes out after the clear")
			assert.Empty(t, replyRows(t, b, customer.ID), "and nothing of it is kept")
		})
	}
}

// A turn reply checks its turn before each message: once a clear stopped
// the turn, the next message does not go out, and what went out before is
// what the send reports.
func TestDelivery_EachMessageOfATurnReplyChecksForAClear(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := setupBotForTest(t, 123)
	b.turnsMu.Lock()
	turn, _ := b.registerTurnLocked(context.Background(), chatKey(customer.ID), 0, true)
	delete(b.turns, chatKey(customer.ID))
	b.turnsMu.Unlock()
	sends := installSends(tg, func(call int, _ string) error {
		if call == 1 {
			b.turnsMu.Lock()
			turn.reason = cancelClear // as a clear stopping it does, once the first message is out
			b.turnsMu.Unlock()
		}
		return nil
	})

	got, err := b.sendReply(context.Background(), turn, replyTarget{chatID: customer.ID}, longAnswer, replyWhole)

	require.ErrorIs(t, err, errStaleReply)
	_, sent := sends.snapshot()
	assert.Equal(t, []string{longAnswerPara}, sent)
	assert.Equal(t, longAnswerPara, got.text)
}

// Scoped H-A F7: a 429 is flood control doing its job, not an error of the
// bot's: the send it refused is logged as a warning, and the send again
// that went out leaves no error behind.
func TestDelivery_AFloodedSendIsNoError(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := setupBotForTest(t, 123)
	recordFloodWaits(b)
	installSends(tg, func(call int, _ string) error {
		if call == 1 {
			return flooded(2)
		}
		return nil
	})
	errs := captureErrorsLocked(t)
	warned := &lockedBuffer{}
	prev := WarnLogger
	WarnLogger = log.New(warned, "", 0)
	t.Cleanup(func() { WarnLogger = prev })

	_, err := b.deliverTurnText(context.Background(), nil, nil, replyTarget{chatID: customer.ID}, "Open the Farm tab.", newFloodBudget())

	require.NoError(t, err)
	assert.Empty(t, errs.String(), "no error is logged")
	assert.Contains(t, warned.String(), "retry_after 2", "the 429 is logged as a warning")
}
