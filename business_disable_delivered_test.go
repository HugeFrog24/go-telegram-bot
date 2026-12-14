package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Ruling R-a (scoped H-A F2): a disable stops new work and new sends, but it
// never erases a reply the customer already read. What of a turn's reply
// reached the customer before its connection was disabled is filed as an
// ordinary reply, in memory and in the database, and what it covered is
// answered; nothing that did not go out is filed.

// disableAfterFirstSend disables bc1 once the first message through it went
// out, before the turn files it.
func disableAfterFirstSend(b *Bot) *sendStub {
	sends := installSends(b.tgBot.(*MockTelegramClient), nil)
	inner := b.tgBot.(*MockTelegramClient).SendMessageFunc
	var once sync.Once
	b.tgBot.(*MockTelegramClient).SendMessageFunc = func(ctx context.Context, p *bot.SendMessageParams) (*models.Message, error) {
		m, err := inner(ctx, p)
		if err == nil {
			once.Do(func() { disableBC1(b) })
		}
		return m, err
	}
	return sends
}

// Probe PB inverted: the reply, as a segment or as an error reply, reached
// the customer; the disable that lands before it is filed does not erase it.
func TestBusiness_AReplyDeliveredBeforeADisableIsFiled(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, path := range []string{"segment", "error reply"} {
		t.Run(path, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t, answerStream("Your order 77 ships Monday.")))
			if path == "error reply" {
				newFailingModel(t, b)
			}
			b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
			sends := disableAfterFirstSend(b)

			b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "When does order 77 ship?"))
			waitAllIdle(t, b)

			require.True(t, b.connectionStopped("bc1"))
			_, sent := sends.snapshot()
			require.Len(t, sent, 1, "the reply reached the customer")
			assert.Equal(t, sent, filedReplies(t, b, shopChat), "and is filed as it went out")
			assert.Contains(t, memoryIn(b, shopChat), sent[0], "in memory too")
			assert.NotNil(t, storedRow(t, b, customer.ID, "When does order 77 ship?").AnsweredOn, "its question is answered")
		})
	}
}

// A reply the disable stopped part of the way is filed as far as it went
// out; what it never sent is not.
func TestBusiness_ADisableFilesOnlyWhatWentOut(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t, answerStream("PART ONE", "PART TWO")))
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	sends := disableAfterFirstSend(b)

	b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "FIRST"))
	waitAllIdle(t, b)

	_, sent := sends.snapshot()
	assert.Equal(t, []string{"PART ONE"}, sent, "nothing goes out after the disable")
	assert.Equal(t, []string{"PART ONE"}, filedReplies(t, b, shopChat))
	assert.False(t, storedAnywhere(t, b, "PART TWO"))
}

// Probe PB2 inverted: enabled again, the customer writes again; the request
// holds the answer they already read with the question it answered, and asks
// only the new question.
func TestBusiness_AfterAReEnableTheAnsweredQuestionIsNotAskedAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, answerStream("Your order 77 ships Monday."), answerStream("Order 78 ships Tuesday."))
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	disableAfterFirstSend(b)

	b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "When does order 77 ship?"))
	waitAllIdle(t, b)
	b.handleBusinessConnection(&models.BusinessConnection{ID: "bc1", User: models.User{ID: testShopID}, IsEnabled: true,
		Rights: fullBusinessRights()}, 0)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 3, customer, "And order 78?"))
	waitAllIdle(t, b)

	require.Len(t, stub.requestBetas(), 2)
	body := string(stub.body(t, 1))
	assert.True(t, strings.Contains(body, "When does order 77 ship?") && strings.Contains(body, "Your order 77 ships Monday."),
		"the request holds the question with the answer the customer read")
	_, last := stub.lastMessage(t, 1)
	assert.Equal(t, "And order 78?", last)
}

// A deletion of what a disabled turn answered, handled before the turn
// files the reply it delivered, takes that reply as it would a running
// turn's: one that answered only the deleted message files nothing; one
// that also answered another files it aside, out of the conversation.
func TestBusiness_ADeletionAfterADisableTakesTheDeliveredReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, alsoOther := range []bool{false, true} {
		name := map[bool]string{false: "it answered only the deleted message", true: "it also answered another"}[alsoOther]
		t.Run(name, func(t *testing.T) {
			b, _ := setupBotForTest(t, 123)
			joinedQuestion(t, b, shopChat, customer, 1, "SECRET: my address is 1 Main St")
			if alsoOther {
				joinedQuestion(t, b, shopChat, customer, 2, "And my order?")
			}
			req := turnRequest{ctx: context.Background(), chatID: customer.ID, businessConnectionID: "bc1", userID: customer.ID}
			turn, _, ok := b.beginTextTurn(req, b.newestAnswerableSeqInChat(shopChat))
			require.True(t, ok)
			b.snapshotForTurn(turn, b.getOrCreateChatMemory(shopChat))
			require.NoError(t, b.claimReply(turn, replyPart))
			b.noteSent(turn, delivered{text: "REPLY: noted, 1 Main St", ids: []int{2001}})
			disableBC1(b)

			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 1))
			b.recordDelivered(turn, shopChat)
			b.finishTurn(turn)

			assert.NotContains(t, memoryIn(b, shopChat), "REPLY: noted, 1 Main St", "never in the conversation")
			assert.Empty(t, filedReplies(t, b, shopChat))
			assert.Equal(t, alsoOther, storedAnywhere(t, b, "REPLY: noted, 1 Main St"), "kept aside only when it answered another")
		})
	}
}

// The controller's G1 round 2 c23: the same with the question the window
// trimmed out of memory after the turn read it (scoped G1 F1): the deletion
// takes it by what the turn recorded of it (trimmedOf), and the disabled
// turn, which answered only it, files nothing.
func TestBusiness_ADeletionAfterADisableTakesTheDeliveredReplyToATrimmedQuestion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const reply = "REPLY: noted, 1 Main St"
	b, _ := setupBotForTest(t, 123)
	b.memorySize = 1 // a window of two messages
	joinedQuestion(t, b, shopChat, customer, 1, "SECRET: my address is 1 Main St")
	req := turnRequest{ctx: context.Background(), chatID: customer.ID, businessConnectionID: "bc1", userID: customer.ID}
	turn, _, ok := b.beginTextTurn(req, b.newestAnswerableSeqInChat(shopChat))
	require.True(t, ok)
	b.snapshotForTurn(turn, b.getOrCreateChatMemory(shopChat))
	joinedQuestion(t, b, shopChat, customer, 60, "C60: later")
	joinedQuestion(t, b, shopChat, customer, 61, "C61: later still")
	require.NotContains(t, memoryIn(b, shopChat), "SECRET: my address is 1 Main St", "trimmed from the window")
	require.NoError(t, b.claimReply(turn, replyPart))
	b.noteSent(turn, delivered{text: reply, ids: []int{2001}})
	disableBC1(b)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 1))
	b.recordDelivered(turn, shopChat)
	b.finishTurn(turn)

	assert.False(t, storedAnywhere(t, b, reply), "it answered only the deleted message: filed nowhere")
	assert.NotContains(t, memoryIn(b, shopChat), reply)
}

// A voice answer in a Business chat whose first piece's audio went out
// before the disable, which lands while the next piece is spoken, is filed
// as far as it went out: that piece, not the rest.
func TestBusiness_ASpokenPieceThatWentOutBeforeADisableIsFiled(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	para := strings.TrimSpace(strings.Repeat("The table is booked for eight. ", 100)) // 3099 characters
	response := para + "\n\n" + strings.ToUpper(para)
	stub := newAnthropicStub(t, answerStream(response))
	b, _ := historyTestBot(t, stub)
	mock := b.tgBot.(*MockTelegramClient)
	b.config.Business.VoiceNotes = true // customers' voice notes are answered here (business.voice_notes, HC2-66)
	(&voiceStubs{text: transcript}).install(t, b, mock)
	b.config.ElevenLabsModel = "eleven_v3" // 5,000 characters a request: two pieces
	var spoken atomic.Int32
	tts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if spoken.Add(1) == 2 {
			disableBC1(b) // the first piece is out; the second is being spoken
		}
		_, _ = io.WriteString(w, "ID3-audio")
	}))
	t.Cleanup(tts.Close)
	b.ttsURL = tts.URL + "/"
	var audios atomic.Int32
	mock.SendAudioFunc = func(context.Context, *bot.SendAudioParams) (*models.Message, error) {
		return &models.Message{ID: int(3000 + audios.Add(1))}, nil
	}
	sends := installSends(mock, nil)

	b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 5,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
		Voice: &models.Voice{FileID: "voice-file"}}})
	waitAllIdle(t, b)

	require.True(t, b.connectionStopped("bc1"))
	assert.Equal(t, int32(1), audios.Load(), "nothing more goes out after the disable")
	calls, _ := sends.snapshot()
	assert.Empty(t, calls, "not even as text")
	assert.Equal(t, []string{para}, filedReplies(t, b, shopChat), "the piece that went out is filed")
}

// An error reply caught by the disable just before it goes out does not go
// out, and what the turn sent before it is filed all the same.
func TestBusiness_ADisableBeforeTheErrorReplyFilesWhatWentOut(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	overloaded := `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`
	b, _ := historyTestBot(t, newAnthropicStub(t, append(evStream(evTextBlock(0, "Order 77 ships Monday.")), overloaded)))
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	sends := installSends(b.tgBot.(*MockTelegramClient), nil)
	var claims atomic.Int32
	hook := func(*chatTurn) {
		if claims.Add(1) == 2 { // the error reply's: the segment's was the first
			disableBC1(b)
		}
	}
	b.beforeClaim.Store(&hook)

	b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "When does order 77 ship?"))
	waitAllIdle(t, b)

	_, sent := sends.snapshot()
	assert.Equal(t, []string{"Order 77 ships Monday."}, sent, "the error reply does not go out")
	assert.Equal(t, sent, filedReplies(t, b, shopChat), "what went out before it is filed")
	assert.NotNil(t, storedRow(t, b, customer.ID, "When does order 77 ship?").AnsweredOn)
}
