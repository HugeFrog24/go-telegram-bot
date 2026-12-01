package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// R6 (scoped F2, blind #6, RM-8, RM-24): a disabled connection, or one that
// lost its right to reply, stops everything the bot was doing through it:
// running turns, media turns waiting for the chat, albums being buffered,
// reruns collected behind a turn, texts on their way to a batch, voice notes
// being transcribed and photos being uploaded. Nothing of it calls the model
// or is filed, and no new batch opens for the connection until it is enabled
// again.

// sendsThrough counts the sends that went out through connection conn.
func sendsThrough(tg telegramRecord, conn string) int {
	n := 0
	for _, s := range tg.sent() {
		if s.BusinessConnectionID == conn {
			n++
		}
	}
	return n
}

// filedReplies is the text of the bot's replies filed into conversation k.
func filedReplies(t *testing.T, b *Bot, k convKey) []string {
	t.Helper()
	var replies []string
	for _, m := range liveRows(t, b, k) {
		if !m.IsUser && !m.Aside && !ownerSide(m) {
			replies = append(replies, m.Text)
		}
	}
	return replies
}

// liveRows is conversation k's rows that are not deleted, oldest first.
func liveRows(t *testing.T, b *Bot, k convKey) []Message {
	t.Helper()
	var rows []Message
	scope, args := b.convScope(k)
	require.NoError(t, b.db.Where(scope, args...).Order("id").Find(&rows).Error)
	return rows
}

// RV1-1 and blind #6 inverted: a sticker turn waiting behind the running
// turn is dropped by the disable: it never calls the model, files nothing
// and its message is not marked answered.
func TestBusiness_ADisableDropsAWaitingMediaTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	b, tg := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 1000, 10000
	done := make(chan struct{}, 2)
	go func() {
		b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "TEXT first"))
		done <- struct{}{}
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, time.Millisecond)
	go func() {
		b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 2,
			Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
			Sticker: &models.Sticker{FileID: "stk", Emoji: "😀"}}})
		done <- struct{}{}
	}()
	waitForMediaWaiter(t, b, customer.ID)

	b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))
	open()
	<-done
	<-done
	waitAllIdle(t, b)

	assert.Len(t, stub.requestBetas(), 1, "the waiting sticker never called the model")
	assert.Empty(t, filedReplies(t, b, shopChat), "and nothing was filed")
	for _, m := range liveRows(t, b, shopChat) {
		assert.Nil(t, m.AnsweredOn, "message %d is not marked answered", m.TelegramMessageID)
	}
	assert.Zero(t, sendsThrough(tg, "bc1"))
	assert.NotContains(t, memoryIn(b, shopChat), "Sent a sticker: 😀", "the sticker never took the chat")
	b.turnsMu.Lock()
	assert.Empty(t, b.mediaWaiters[shopChat])
	b.turnsMu.Unlock()
}

// R6: a waiting media turn gives up as soon as its connection is disabled,
// not once the running turn is done: here that turn is held up in a send.
func TestBusiness_AWaitingMediaTurnGivesUpAtOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, evStream(evTextBlock(0, "PART ONE"), evMessageEnd("end_turn")))
	b, _ := historyTestBot(t, stub)
	mock := b.tgBot.(*MockTelegramClient)
	sending, release := make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	mock.SendMessageFunc = func(ctx context.Context, _ *bot.SendMessageParams) (*models.Message, error) {
		if once.CompareAndSwap(false, true) {
			close(sending)
			<-release
		}
		return &models.Message{ID: 500}, nil
	}
	textDone, stickerDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(textDone)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "TEXT first"))
	}()
	<-sending
	go func() {
		defer close(stickerDone)
		b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 2,
			Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
			Sticker: &models.Sticker{FileID: "stk", Emoji: "😀"}}})
	}()
	waitForMediaWaiter(t, b, customer.ID)

	b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))

	select {
	case <-stickerDone:
	case <-time.After(2 * time.Second):
		t.Error("the waiting sticker did not give up while the running turn was held up")
	}
	close(release)
	<-textDone
	<-stickerDone
	waitAllIdle(t, b)
	assert.Len(t, stub.requestBetas(), 1)
}

// onStoreOf runs f, once, as the row of the message with Telegram id msgID
// is stored: after its update passed the connection check.
func onStoreOf(t *testing.T, b *Bot, msgID int, f func()) {
	t.Helper()
	var once atomic.Bool
	require.NoError(t, b.db.Callback().Create().Before("gorm:begin_transaction").Register("test:on_store", func(db *gorm.DB) {
		if row, ok := db.Statement.Dest.(*Message); ok && row.TelegramMessageID == msgID && once.CompareAndSwap(false, true) {
			f()
		}
	}))
}

// disableBC1 is the business_connection update that disables bc1.
func disableBC1(b *Bot) {
	b.handleBusinessConnection(&models.BusinessConnection{ID: "bc1", User: models.User{ID: testShopID}, IsEnabled: false,
		Rights: fullBusinessRights()}, 0)
}

// R6: a sticker let in just before the disable does not take the chat
// afterwards: it never joins its conversation, nor calls the model.
func TestBusiness_AStickerLetInBeforeADisableDoesNotTakeTheChat(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	onStoreOf(t, b, 2, func() { disableBC1(b) })

	b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 2,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
		Sticker: &models.Sticker{FileID: "stk", Emoji: "😀"}}})
	waitAllIdle(t, b)

	assert.Empty(t, stub.requestBetas())
	assert.NotContains(t, memoryIn(b, shopChat), "Sent a sticker: 😀")
}

// R6: a photo let in just before the disable is not even downloaded.
func TestBusiness_APhotoLetInBeforeADisableIsNotDownloaded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	mock := b.tgBot.(*MockTelegramClient)
	serveTelegramFiles(t, mock, nil)
	var downloads atomic.Int32
	inner := mock.GetFileFunc
	mock.GetFileFunc = func(ctx context.Context, p *bot.GetFileParams) (*models.File, error) {
		downloads.Add(1)
		return inner(ctx, p)
	}
	onStoreOf(t, b, 6, func() { disableBC1(b) })

	b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 6,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
		Photo: []models.PhotoSize{{FileID: "p6", Width: 1, Height: 1}}, Caption: "PHOTO"}})
	waitAllIdle(t, b)

	assert.Zero(t, downloads.Load())
	assert.Zero(t, stub.uploadCount())
	assert.Empty(t, stub.requestBetas())
}

// R6: an album still being buffered when its connection is disabled is
// dropped: nothing of it is downloaded, uploaded or answered.
func TestBusiness_ADisableDropsABufferedAlbum(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	for _, id := range []int{20, 21} {
		b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{
			ID: id, Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
			MediaGroupID: "alb", Photo: []models.PhotoSize{{FileID: "p" + strconv.Itoa(id), Width: 1, Height: 1}}, Caption: "ALBUM"}})
	}

	b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))
	b.albumBuffersMu.Lock()
	assert.Empty(t, b.albumBuffers, "dropped at once")
	b.albumBuffersMu.Unlock()
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAllIdle(t, b)

	assert.Zero(t, stub.uploadCount(), "nothing uploaded")
	assert.Empty(t, stub.requestBetas(), "nor answered")
	assert.Zero(t, sendsThrough(tg, "bc1"))
	b.albumBuffersMu.Lock()
	assert.Empty(t, b.albumBuffers)
	b.albumBuffersMu.Unlock()
}

// RM-8: work collected behind the connection's running turn is dropped
// with it: the collected text never calls the model.
func TestBusiness_ADisableDropsACollectedRerun(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	// The first answer block goes out before the stream holds, so the turn
	// is committed and later text is collected behind it.
	stub, open := newGatedAnthropicStub(t, evStream(evTextBlock(0, "PART ONE"), evTextBlock(1, "PART TWO"), evMessageEnd("end_turn")), 4)
	b, tg := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 1000, 10000
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "FIRST"))
	}()
	require.Eventually(t, func() bool { return sendsThrough(tg, "bc1") == 1 }, 5*time.Second, time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 3, customer, "COLLECTED"))
	require.NotNil(t, collectedBehind(b, shopChat), "collected behind the turn")

	b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))
	open()
	<-done
	waitAllIdle(t, b)

	assert.Len(t, stub.requestBetas(), 1, "the collected text never called the model")
	assert.Equal(t, []string{"PART ONE"}, filedReplies(t, b, shopChat), "what went out before the disable is filed (R-a), nothing else")
}

// RM-8: a disable drops the work collected behind a turn a clear already
// stopped too (a flush that came in while it ended): that rerun would
// otherwise run as a turn of its own once the stopped turn is gone.
func TestBusiness_ADisableDropsARerunBehindAClearedTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	storeTextIn(t, b, shopChat, customer, "QUESTION")
	req := turnRequest{ctx: context.Background(), chatID: customer.ID, businessConnectionID: "bc1", userID: customer.ID}
	turn, _, ok := b.beginTextTurn(req, b.newestAnswerableSeqInChat(shopChat))
	require.True(t, ok)
	func() {
		b.turnsMu.Lock()
		defer b.turnsMu.Unlock()
		turn.reason = cancelClear // as a clear stopping it does
	}()
	next := storeTextIn(t, b, shopChat, customer, "AFTER THE CLEAR")
	_, _, ok = b.beginTextTurn(req, next.Seq)
	require.False(t, ok)
	require.NotNil(t, collectedBehind(b, shopChat), "collected behind the stopped turn")

	b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))

	assert.Nil(t, collectedBehind(b, shopChat), "dropped by the disable")
	assert.Nil(t, b.finishTurn(turn), "nothing runs after the stopped turn")
}

// collectedBehind is the work collected behind conversation k's running
// turn, or nil.
func collectedBehind(b *Bot, k convKey) *turnRequest {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	if running := b.turns[k]; running != nil {
		return running.rerun
	}
	return nil
}

// R6: a text that passed the connection check just before the disable, and
// is still on its way to its batch or turn, opens no batch and no turn.
func TestBusiness_ATextOnItsWayAcrossADisableOpensNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, debounced := range []bool{true, false} {
		name := "into a batch"
		if !debounced {
			name = "into a turn"
		}
		t.Run(name, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			b, tg := historyTestBot(t, stub)
			if debounced {
				b.config.DebounceMs = int(bufferOnly / time.Millisecond)
			}
			var once atomic.Bool
			// The disable lands while the text joins memory (its row leaving
			// aside), after its connection check.
			require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:disable_mid_join", func(db *gorm.DB) {
				if db.Statement.Table == "messages" && once.CompareAndSwap(false, true) {
					b.handleBusinessConnection(&models.BusinessConnection{ID: "bc1", User: models.User{ID: testShopID}, IsEnabled: false,
						Rights: fullBusinessRights()}, 0)
				}
			}))

			b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "ON ITS WAY"))
			waitAllIdle(t, b)

			assert.True(t, once.Load())
			assert.False(t, b.hasPendingIntake(shopChat), "no batch opened")
			assert.Empty(t, stub.requestBetas(), "no turn ran")
			assert.Zero(t, sendsThrough(tg, "bc1"))
		})
	}
}

// R6: a voice note whose download (or transcription) is in flight when the
// connection is disabled is never answered.
func TestBusiness_ADisableDropsAVoiceNoteBeingTranscribed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	mock := b.tgBot.(*MockTelegramClient)
	grantUserScope(t, b, ScopeTTSUse) // customers may use voice here (T8: in a Business chat everyone is an ordinary user)
	release := make(chan struct{})
	(&voiceStubs{text: transcript, release: release}).install(t, b, mock)
	var asked atomic.Bool
	inner := mock.GetFileFunc
	mock.GetFileFunc = func(ctx context.Context, p *bot.GetFileParams) (*models.File, error) {
		asked.Store(true)
		return inner(ctx, p)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 5,
			Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
			Voice: &models.Voice{FileID: "voice-file"}}})
	}()
	require.Eventually(t, asked.Load, 5*time.Second, time.Millisecond, "the note is being downloaded")

	b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))
	close(release)
	<-done
	waitAllIdle(t, b)

	assert.Empty(t, stub.requestBetas(), "the note never reached the model")
	assert.Zero(t, sendsThrough(tg, "bc1"))
	assert.Empty(t, filedReplies(t, b, shopChat))
	for _, m := range liveRows(t, b, shopChat) {
		assert.NotEqual(t, transcript, m.Text, "its transcript is not kept either")
	}
}

// R6: a photo whose download is in flight when the connection is disabled
// is not uploaded, and not answered.
func TestBusiness_ADisableDropsAPhotoBeingUploaded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	mock := b.tgBot.(*MockTelegramClient)
	release := make(chan struct{})
	serveTelegramFiles(t, mock, release)
	var asked atomic.Bool
	inner := mock.GetFileFunc
	mock.GetFileFunc = func(ctx context.Context, p *bot.GetFileParams) (*models.File, error) {
		asked.Store(true)
		return inner(ctx, p)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 6,
			Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
			Photo: []models.PhotoSize{{FileID: "p6", Width: 1, Height: 1}}, Caption: "PHOTO"}})
	}()
	require.Eventually(t, asked.Load, 5*time.Second, time.Millisecond, "the photo is being downloaded")

	b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))
	close(release)
	<-done
	waitAllIdle(t, b)

	assert.Zero(t, stub.uploadCount(), "not uploaded")
	assert.Empty(t, stub.requestBetas(), "nor answered")
	assert.Zero(t, sendsThrough(tg, "bc1"))
}

// RM-24: a voice note's audio reply is not sent through a connection
// disabled while it was spoken (the answer is filed only once its audio is
// out, H1): the disable stops the turn, and the audio send checks too.
// Speech is synthesized by a stand-in, so the send is reached.
func TestBusiness_NoAudioThroughAStoppedConnection(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, evStream(evTextBlock(0, "Table booked."), evMessageEnd("end_turn")))
	b, tg := historyTestBot(t, stub)
	mock := b.tgBot.(*MockTelegramClient)
	grantUserScope(t, b, ScopeTTSUse) // customers may use voice here (T8: in a Business chat everyone is an ordinary user)
	(&voiceStubs{text: transcript}).install(t, b, mock)
	var once atomic.Bool
	tts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		// The disable lands while the answer is spoken.
		if once.CompareAndSwap(false, true) {
			b.handleBusinessConnection(&models.BusinessConnection{ID: "bc1", User: models.User{ID: testShopID}, IsEnabled: false,
				Rights: fullBusinessRights()}, 0)
		}
		_, _ = io.WriteString(w, "ID3-audio")
	}))
	t.Cleanup(tts.Close)
	b.ttsURL = tts.URL + "/"
	var audio atomic.Int32
	mock.SendAudioFunc = func(context.Context, *bot.SendAudioParams) (*models.Message, error) {
		audio.Add(1)
		return &models.Message{ID: 900}, nil
	}

	b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 5,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
		Voice: &models.Voice{FileID: "voice-file"}}})
	waitAllIdle(t, b)

	require.True(t, once.Load(), "the disable landed while the answer was spoken")
	require.Len(t, stub.requestBetas(), 1)
	assert.Zero(t, audio.Load(), "no audio through the stopped connection")
	assert.Zero(t, sendsThrough(tg, "bc1"), "nor its text")
	assert.Empty(t, filedReplies(t, b, convKey{chatID: customer.ID, businessConnectionID: "bc1"}), "and nothing is filed")

	// The audio send itself checks the connection, whatever the turn says.
	err := b.sendVoiceReply(context.Background(), nil, replyTarget{chatID: customer.ID, businessConnectionID: "bc1"},
		"Table booked.", []byte("ID3-audio"))
	assert.ErrorIs(t, err, errConnectionStopped)
	assert.Zero(t, audio.Load(), "no audio through the stopped connection")
}

// R6: a reply is never filed into a conversation of a stopped connection,
// whatever turn it comes from.
func TestBusiness_NoReplyIsFiledForAStoppedConnection(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	storeTextIn(t, b, shopChat, customer, "QUESTION")
	req := turnRequest{ctx: context.Background(), chatID: customer.ID, businessConnectionID: "bc1", userID: customer.ID}
	turn, _, ok := b.beginTextTurn(req, b.newestAnswerableSeqInChat(shopChat))
	require.True(t, ok)
	b.snapshotForTurn(turn, b.getOrCreateChatMemory(shopChat))
	// What the bot knows of the connection changes without stopping the
	// turn, as no update path does: the filing still refuses it.
	b.applyConnectionUpdate("bc1", businessConn{userID: testShopID, enabled: false}, 0)

	_, err := b.recordTurnReply(turn, shopChat, "LATE REPLY")
	b.finishTurn(turn)

	assert.ErrorIs(t, err, errStaleReply)
	assert.NotContains(t, memoryIn(b, shopChat), "LATE REPLY")
	assert.NotContains(t, liveIn(t, b, shopChat), "LATE REPLY")
}

// R6: a photo turn that a disable stops keeps the photo in its conversation:
// its row stays, and so do its uploads, which the row holds.
func TestBusiness_ADisableKeepsARunningPhotoTurnsUploads(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	b, _ := historyTestBot(t, stub)
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 6,
			Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
			Photo: []models.PhotoSize{{FileID: "p6", Width: 1, Height: 1}}, Caption: "PHOTO"}})
	}()
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, time.Millisecond)

	b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))
	open()
	<-done
	waitAllIdle(t, b)

	assert.Empty(t, stub.deletedFiles(), "the uploads stay")
	row := storedRow(t, b, customer.ID, "PHOTO")
	assert.Equal(t, []string{"file_stub"}, row.ImageFileIDs)
	assert.Empty(t, filedReplies(t, b, shopChat))
}

// S13: a disable that lands after the voice note's own check, before its
// transcription is hooked to the connection's stop, stops it all the same.
func TestBusiness_ADisableJustBeforeATranscriptionStopsIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	mock := b.tgBot.(*MockTelegramClient)
	grantUserScope(t, b, ScopeTTSUse) // customers may use voice here (T8: in a Business chat everyone is an ordinary user)
	(&voiceStubs{text: transcript}).install(t, b, mock)
	var heard atomic.Int32
	stt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heard.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"text":`+jsonString(transcript)+`}`)
	}))
	t.Cleanup(stt.Close)
	b.sttURL = stt.URL
	var once atomic.Bool
	// The voice permission check reads the user's scopes, after the note's
	// own check of its connection: the disable lands there.
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:disable_at_scopes", func(db *gorm.DB) {
		if db.Statement.Table == "scopes" && once.CompareAndSwap(false, true) {
			b.handleBusinessConnection(&models.BusinessConnection{ID: "bc1", User: models.User{ID: testShopID}, IsEnabled: false,
				Rights: fullBusinessRights()}, 0)
		}
	}))

	b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 5,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
		Voice: &models.Voice{FileID: "voice-file"}}})
	waitAllIdle(t, b)

	require.True(t, once.Load(), "the disable landed at the permission check")
	assert.Zero(t, heard.Load(), "no audio went to ElevenLabs")
	assert.Empty(t, stub.requestBetas())
}

// S14 (scoped r2 mutation S8): a batch a media turn took over but did not
// fold goes back to its quiet window, unless its connection was disabled
// meanwhile: then it is dropped, as the disable dropped the others.
func TestBusiness_ARebufferedBatchOfAStoppedConnectionIsDropped(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	_ = captureInfo(t)
	req := turnRequest{ctx: context.Background(), userID: customer.ID}.to(replyTarget{chatID: customer.ID, businessConnectionID: "bc1", shared: true})
	taken := &pendingIntake{turnRequest: req, count: 1, firstSeq: 1, lastSeq: 1, from: req.sender()}
	b.rebuffer(taken)
	require.True(t, b.hasPendingIntake(shopChat), "back in its window")
	b.cancelIntake(shopChat)

	b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))
	b.rebuffer(taken)

	assert.False(t, b.hasPendingIntake(shopChat), "dropped: its connection was disabled")
}

// S13 (blind r2 #7): a media waiter that a disable gave up, and that queued
// itself again for its chat after the connection was enabled, before it saw
// it was given up, is given up once more by the next disable without a
// second close of its signal: the disable's work goes on to the end, the
// connection's waiting batch dropped.
func TestBusiness_AWaiterQueuedAgainAcrossTwoDisablesIsGivenUpOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	errs := captureErrors(t)
	w := &mediaWaiter{ticket: 1, from: sender{userID: customer.ID, conn: "bc1"}, to: replyTarget{chatID: customer.ID, businessConnectionID: "bc1", shared: true},
		parent: context.Background(), granted: make(chan mediaTurn, 1), gone: make(chan struct{})}
	queue := func() {
		b.turnsMu.Lock()
		defer b.turnsMu.Unlock()
		b.waitForChatLocked(shopChat, w)
	}
	queue()
	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(10, "bc1", testShopID, false))
	select {
	case <-w.gone:
	default:
		t.Fatal("the disable gives the waiter up")
	}
	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(11, "bc1", testShopID, true))
	queue() // its loop queued it again before it saw the signal
	b.handleUpdate(context.Background(), nil, businessText("bc1", 5, customer, "waiting in the window"))
	require.True(t, b.hasPendingIntake(shopChat))

	b.handleUpdate(context.Background(), nil, connectionUpdateNumbered(12, "bc1", testShopID, false))

	assert.NotContains(t, errs.String(), "PANIC", "the signal is not closed twice")
	assert.False(t, b.hasPendingIntake(shopChat), "the second disable drops the waiting batch too")
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	assert.Empty(t, b.mediaWaiters[shopChat])
}

// S13 (blind r2 #7): a voice note whose download is in flight when its
// connection is disabled never reaches ElevenLabs: the disable cancels the
// transcription, so no audio is sent after it.
func TestBusiness_ADisableCancelsAVoiceNotesTranscription(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	mock := b.tgBot.(*MockTelegramClient)
	grantUserScope(t, b, ScopeTTSUse) // customers may use voice here (T8: in a Business chat everyone is an ordinary user)
	release := make(chan struct{})
	(&voiceStubs{text: transcript, release: release}).install(t, b, mock)
	var heard atomic.Int32
	stt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heard.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"text":`+jsonString(transcript)+`}`)
	}))
	t.Cleanup(stt.Close)
	b.sttURL = stt.URL
	var asked atomic.Bool
	inner := mock.GetFileFunc
	mock.GetFileFunc = func(ctx context.Context, p *bot.GetFileParams) (*models.File, error) {
		asked.Store(true)
		return inner(ctx, p)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: &models.Message{ID: 5,
			Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
			Voice: &models.Voice{FileID: "voice-file"}}})
	}()
	require.Eventually(t, asked.Load, 5*time.Second, time.Millisecond, "the note is being downloaded")

	b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))
	close(release)
	<-done
	waitAllIdle(t, b)

	assert.Zero(t, heard.Load(), "no audio went to ElevenLabs after the disable")
	assert.Empty(t, stub.requestBetas())
}
