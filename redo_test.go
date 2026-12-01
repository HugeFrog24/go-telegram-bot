package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Task B 5b carry (task-B-review-r5b.md): a reply the turn holds whole before
// any of it goes out (a sticker's answer, a voice note's text fallback or
// audio, an error reply) that a clear of the whole conversation catches
// first, having read what the clear deletes, is not sent: the turn writes it
// again from what the clear left (claimReply), and what it answers is
// answered once.

// secretQuestion is a question the customer sent as 5 and the bot answered
// as 6, both sent before the clear (10) the tests send in the conversation.
const secretQuestion = "SECRET-Q5: my PIN is 4242"

func askedAndAnswered(t *testing.T, b *Bot, from *models.User) {
	t.Helper()
	joinedQuestion(t, b, chatKey(from.ID), from, 5, secretQuestion)
	answeredAs(t, b, from, "R5: noted", 6)
}

// noSecretSent asserts that nothing the bot sent echoes the cleared question.
func noSecretSent(t *testing.T, sends *sendStub) {
	t.Helper()
	calls, _ := sends.snapshot()
	for _, c := range calls {
		assert.NotContains(t, c, "4242", "nothing written from the cleared question goes out")
	}
}

// A sticker sent after the clear (14) is being answered when the clear (10)
// lands, in place: its first answer, written from the cleared question, is
// never sent; it is written again without it, sent, and filed as any reply.
func TestRedo_AStickersAnswerAWholeClearCaughtIsWrittenAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	gate := make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(open)
	stub := serveAnthropicStub(t, &anthropicStub{gate: gate, split: 1, streams: [][]string{
		answerStream("😀 your PIN 4242 is safe"),
		answerStream("😀"),
	}})
	b, _ := historyTestBot(t, stub)
	sends := installSends(b.tgBot.(*MockTelegramClient), nil)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	askedAndAnswered(t, b, customer)
	done := make(chan struct{})

	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: 14,
			Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer,
			Sticker: &models.Sticker{FileID: "stk", Emoji: "😀"}}})
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, time.Millisecond)
	b.handleUpdate(context.Background(), nil, privateCommand(customer, 10, "/clear"))
	open()
	<-done
	waitAllIdle(t, b)

	noSecretSent(t, sends)
	require.Len(t, stub.requestBetas(), 2, "the answer is written again")
	assert.False(t, requestHas(t, stub, 1, "4242"), "from what the clear left")
	_, sent := sends.snapshot()
	assert.Equal(t, "😀", sent[len(sent)-1])
	assert.Equal(t, []string{"Sent a sticker: 😀", "😀"}, memoryIn(b, chatKey(customer.ID)))
	reply := rowByText(t, b, "😀")
	assert.False(t, reply.Aside, "filed as any reply")
	assert.True(t, answeredRow(t, b, "Sent a sticker: 😀"))
}

// A voice note sent after the clear (14) is being spoken when the clear (10)
// lands, in place: the answer, written from the cleared question, goes out
// neither as audio nor as its text fallback; it is written again and goes
// out once, the way it would have.
func TestRedo_AVoiceAnswerAWholeClearCaughtIsWrittenAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, speaks := range []bool{false, true} {
		t.Run(map[bool]string{false: "as its text fallback", true: "as audio"}[speaks], func(t *testing.T) {
			stub := newAnthropicStub(t, answerStream("Booked; your PIN 4242 is safe."), answerStream("Table booked."))
			b, _ := historyTestBot(t, stub)
			tg := b.tgBot.(*MockTelegramClient)
			owner := &models.User{ID: 123, Username: "owner"}
			voice := &voiceStubs{text: transcript, speaking: make(chan struct{}, 4), speak: make(chan struct{})}
			voice.install(t, b, tg)
			var spoken []string
			var spokenMu sync.Mutex
			if speaks {
				tts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					voice.speaking <- struct{}{}
					<-voice.speak
					spokenMu.Lock()
					spoken = append(spoken, string(body))
					spokenMu.Unlock()
					_, _ = io.WriteString(w, "ID3-audio")
				}))
				t.Cleanup(tts.Close)
				b.ttsURL = tts.URL + "/"
			}
			var audios atomic.Int32
			tg.SendAudioFunc = func(context.Context, *bot.SendAudioParams) (*models.Message, error) {
				audios.Add(1)
				return &models.Message{ID: 3001}, nil
			}
			sends := installSends(tg, nil)
			askedAndAnswered(t, b, owner)
			done := make(chan struct{})

			go func() {
				defer close(done)
				b.handleUpdate(context.Background(), nil, &models.Update{Message: voiceMessage(owner.ID, 14)})
			}()
			<-voice.speaking // the answer is being spoken
			b.handleUpdate(context.Background(), nil, privateCommand(owner, 10, "/clear"))
			close(voice.speak)
			<-done
			waitAllIdle(t, b)

			noSecretSent(t, sends)
			require.Len(t, stub.requestBetas(), 2, "the answer is written again")
			assert.False(t, requestHas(t, stub, 1, "4242"), "from what the clear left")
			_, sent := sends.snapshot()
			if speaks {
				assert.Equal(t, int32(1), audios.Load(), "its audio goes out once")
				spokenMu.Lock()
				require.Len(t, spoken, 2)
				assert.NotContains(t, spoken[1], "4242")
				spokenMu.Unlock()
			} else {
				assert.Equal(t, "Table booked.", sent[len(sent)-1], "its text goes out once")
			}
			assert.Equal(t, []string{transcript, "Table booked."}, memoryIn(b, chatKey(owner.ID)))
			assert.False(t, rowByText(t, b, "Table booked.").Aside)
		})
	}
}

// failingModel answers every Messages request with a server error, and
// keeps the requests.
type failingModel struct {
	mu     sync.Mutex
	bodies []string
}

func newFailingModel(t *testing.T, b *Bot) *failingModel {
	t.Helper()
	m := &failingModel{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		m.bodies = append(m.bodies, string(body))
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"down"}}`)
	}))
	t.Cleanup(srv.Close)
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
	return m
}

func (m *failingModel) requests() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.bodies...)
}

// A question sent after the clear (12) fails its model call; the clear (10)
// lands in place as the error reply is about to go out. The error reply,
// to a context the clear changed, is not sent: the turn asks the model again
// from what the clear left, and its error reply then goes out once, filed as
// any reply, the question answered by it.
func TestRedo_AnErrorReplyAWholeClearCaughtIsWrittenAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	model := newFailingModel(t, b)
	sends := installSends(b.tgBot.(*MockTelegramClient), nil)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	askedAndAnswered(t, b, customer)
	var claims atomic.Int32
	hook := func(*chatTurn) {
		if claims.Add(1) == 1 {
			b.handleUpdate(context.Background(), nil, privateCommand(customer, 10, "/clear"))
		}
	}
	b.beforeClaim.Store(&hook)

	b.handleUpdate(context.Background(), nil, directText(12, customer, "Q12: and tomorrow?"))
	waitAllIdle(t, b)

	requests := model.requests()
	require.Len(t, requests, 2, "the model is asked again")
	assert.Contains(t, requests[0], "4242", "the first ask read the question the clear deletes")
	assert.NotContains(t, requests[1], "4242", "the second reads what the clear left")
	_, sent := sends.snapshot()
	errorReply := b.anthropicErrorReply(nil, false)
	assert.Equal(t, 1, strings.Count(strings.Join(sent, "\n"), errorReply), "the error reply goes out once")
	assert.False(t, rowByText(t, b, errorReply).Aside, "filed as any reply")
	assert.True(t, answeredRow(t, b, "Q12: and tomorrow?"))
}

// The redo is bounded: a reply a clear catches before it goes out is written
// again at most maxReplyRedos times, then goes out (filed nowhere). Only a
// reply the turn holds whole is written again, and only while nothing of the
// turn's reply reached the user: a send claimed before (shown) that delivered
// nothing does not stop it (scoped H-A F1).
func TestRedo_IsBoundedAndOnlyForAReplyHeldWhole(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	caught := func(shown bool, sent string, ids []int) *chatTurn {
		b.turnsMu.Lock()
		defer b.turnsMu.Unlock()
		turn, _ := b.registerTurnLocked(context.Background(), chatKey(customer.ID), 0, true)
		turn.replyAside, turn.replyNowhere, turn.shown = true, true, shown
		turn.sentText, turn.sentIDs = sent, ids
		delete(b.turns, chatKey(customer.ID))
		return turn
	}

	turn := caught(false, "", nil)
	for i := 0; i < maxReplyRedos; i++ {
		require.ErrorIs(t, b.claimReply(turn, replyWhole), errReplyRedo, "redo %d", i+1)
	}
	assert.NoError(t, b.claimReply(turn, replyWhole), "past the bound the reply goes out")
	assert.True(t, turn.shown)

	assert.NoError(t, b.claimReply(caught(false, "", nil), replyPart), "a streamed reply is not written again")
	assert.NoError(t, b.claimReply(caught(true, "First, open the map.", []int{2001}), replyWhole), "nor one part of which reached the user")
	assert.NoError(t, b.claimReply(caught(true, "", []int{2001}), replyWhole), "nor one a message of which went out")
	assert.ErrorIs(t, b.claimReply(caught(true, "", nil), replyWhole), errReplyRedo, "but one claimed before that delivered nothing is")
}

// Scoped H-A F1 (probe PC) inverted: a voice note's answer is spoken, its
// audio refused for good (not a 429), and a clear of the whole conversation
// lands in place as it is. The text fallback, written from what the clear
// deleted, is no reply any of which reached the user: it is written again,
// not sent. The send that was claimed and delivered nothing leaves nothing
// shown.
func TestRedo_AVoiceFallbackAfterARefusedAudioIsWrittenAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, answerStream("Booked; your PIN 4242 is safe."), answerStream("Table booked."))
	b, _ := historyTestBot(t, stub)
	tg := b.tgBot.(*MockTelegramClient)
	owner := &models.User{ID: 123, Username: "owner"}
	(&voiceStubs{text: transcript}).install(t, b, tg)
	speakingTTS(t, b)
	var audios atomic.Int32
	tg.SendAudioFunc = func(context.Context, *bot.SendAudioParams) (*models.Message, error) {
		if audios.Add(1) == 1 {
			b.handleUpdate(context.Background(), nil, privateCommand(owner, 10, "/clear"))
			return nil, fmt.Errorf("%w, Bad Request: failed to get HTTP URL content", bot.ErrorBadRequest)
		}
		return &models.Message{ID: 3001}, nil
	}
	sends := installSends(tg, nil)
	askedAndAnswered(t, b, owner)

	b.handleUpdate(context.Background(), nil, &models.Update{Message: voiceMessage(owner.ID, 14)})
	waitAllIdle(t, b)

	noSecretSent(t, sends)
	require.Len(t, stub.requestBetas(), 2, "the answer is written again")
	assert.False(t, requestHas(t, stub, 1, "4242"), "from what the clear left")
	assert.Equal(t, int32(2), audios.Load(), "and spoken: its audio goes out")
	assert.Equal(t, []string{transcript, "Table booked."}, memoryIn(b, chatKey(owner.ID)))
	assert.False(t, rowByText(t, b, "Table booked.").Aside, "filed as any reply")
}

// Scoped H-A F1, the error reply: every segment of the turn's reply was
// refused, so none of it reached the user, and a clear of the whole
// conversation catches the error reply that follows: it is written again
// from what the clear left, not sent as it was.
func TestRedo_AnErrorReplyAfterSegmentsThatAllFailedIsWrittenAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	overloaded := `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`
	stub := newAnthropicStub(t,
		append(evStream(evTextBlock(0, "Noted: your PIN 4242.")), overloaded),
		append(evStream(), overloaded))
	b, _ := historyTestBot(t, stub)
	sends := installSends(b.tgBot.(*MockTelegramClient), func(_ int, text string) error {
		if strings.Contains(text, "4242") {
			return errBlocked
		}
		return nil
	})
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	askedAndAnswered(t, b, customer)
	var claims atomic.Int32
	hook := func(*chatTurn) {
		if claims.Add(1) == 2 { // the error reply's: the segment's was the first
			b.handleUpdate(context.Background(), nil, privateCommand(customer, 10, "/clear"))
		}
	}
	b.beforeClaim.Store(&hook)

	b.handleUpdate(context.Background(), nil, directText(12, customer, "Q12: and tomorrow?"))
	waitAllIdle(t, b)

	require.Len(t, stub.requestBetas(), 2, "the model is asked again")
	assert.False(t, requestHas(t, stub, 1, "4242"), "from what the clear left")
	_, sent := sends.snapshot()
	errorReply := b.anthropicErrorReply(nil, false)
	assert.Equal(t, []string{"Your chat history has been cleared.", errorReply}, sent, "the error reply goes out once, after the clear")
	assert.False(t, rowByText(t, b, errorReply).Aside, "filed as any reply")
	assert.True(t, answeredRow(t, b, "Q12: and tomorrow?"))
}

// Scoped H-A F5: a send of the turn's reply that delivered nothing leaves
// nothing of it shown, so a clear or the owner's hand reply treats the turn
// as one that showed nothing; one that delivered a part leaves it shown.
func TestRedo_ASendThatDeliveredNothingLeavesNothingShown(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	turn := func() *chatTurn {
		b.turnsMu.Lock()
		defer b.turnsMu.Unlock()
		t, _ := b.registerTurnLocked(context.Background(), chatKey(customer.ID), 0, true)
		delete(b.turns, chatKey(customer.ID))
		return t
	}
	shown := func(t *chatTurn) bool {
		b.turnsMu.Lock()
		defer b.turnsMu.Unlock()
		return t.shown
	}

	failed := turn()
	_, err := b.sendClaimed(failed, replyPart, func(*floodBudget) (delivered, error) {
		assert.True(t, shown(failed), "shown while its send is out")
		return delivered{}, errBlocked
	})
	require.ErrorIs(t, err, errBlocked)
	assert.False(t, shown(failed), "nothing reached the user: nothing is shown")

	part := turn()
	_, err = b.sendClaimed(part, replyPart, func(*floodBudget) (delivered, error) {
		return delivered{text: "First, open the map.", ids: []int{2001}}, errBlocked
	})
	require.ErrorIs(t, err, errBlocked)
	assert.True(t, shown(part), "a part reached the user")
	_, _ = b.sendClaimed(part, replyPart, func(*floodBudget) (delivered, error) { return delivered{}, errBlocked })
	assert.True(t, shown(part), "and stays shown when a later send fails")
}
