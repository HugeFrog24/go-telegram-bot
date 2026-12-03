package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// H2 (EXT-9): the bot's media HTTP has budgets. A Telegram file download and
// every ElevenLabs call is bounded end to end and in what it may bring back,
// error bodies included; the text-to-speech body is closed on every path;
// and a reply longer than the speech model takes is spoken in pieces.

// stalledServer answers nothing until the request gives up (or the test
// ends), and counts its requests.
func stalledServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) }) // runs first: a handler left waiting lets the server close
	return srv, &hits
}

// servingServer answers every request with status and body, streamed
// without a length when chunked, and counts its requests.
func servingServer(t *testing.T, status int, body string, chunked bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(status)
		if chunked {
			if f, ok := w.(http.Flusher); ok {
				f.Flush() // the headers go out with no Content-Length
			}
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// downloadsFrom makes every Telegram file of b's come from url, getFile
// naming the file's size as size.
func downloadsFrom(tg *MockTelegramClient, url string, size int64) {
	tg.GetFileFunc = func(ctx context.Context, _ *bot.GetFileParams) (*models.File, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return &models.File{FilePath: "file", FileSize: size}, nil
	}
	tg.FileDownloadLinkFunc = func(*models.File) string { return url }
}

// mediaCall is one of the bot's media calls, run against the server at url.
type mediaCall struct {
	name string
	run  func(t *testing.T, b *Bot, tg *MockTelegramClient, url string) error
}

var mediaCalls = []mediaCall{
	{"a Telegram download", func(_ *testing.T, b *Bot, tg *MockTelegramClient, url string) error {
		downloadsFrom(tg, url, 0)
		_, err := b.downloadTelegramFile(context.Background(), "f1")
		return err
	}},
	{"speech to text", func(t *testing.T, b *Bot, tg *MockTelegramClient, url string) error {
		files, _ := servingServer(t, http.StatusOK, "OggS", false)
		downloadsFrom(tg, files.URL, 4)
		b.sttURL = url
		_, err := b.transcribeVoice(context.Background(), "f1", 0, func() error { return nil })
		return err
	}},
	{"text to speech", func(_ *testing.T, b *Bot, _ *MockTelegramClient, url string) error {
		b.ttsURL = url + "/"
		_, err := b.generateSpeech(context.Background(), "Table booked.")
		return err
	}},
}

func mediaBot(t *testing.T) (*Bot, *MockTelegramClient) {
	t.Helper()
	b, tg := setupBotForTest(t, 123)
	b.config.ElevenLabsAPIKey = "test"
	return b, tg
}

// A stalled server times out: every media call gives up within its budget.
func TestMedia_AStalledServerTimesOut(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, call := range mediaCalls {
		t.Run(call.name, func(t *testing.T) {
			b, tg := mediaBot(t)
			b.media.downloadTimeout, b.media.sttTimeout, b.media.ttsTimeout = 200*time.Millisecond, 200*time.Millisecond, 200*time.Millisecond
			srv, hits := stalledServer(t)
			done := make(chan error, 1)
			start := time.Now()

			go func() { done <- call.run(t, b, tg, srv.URL) }()

			select {
			case err := <-done:
				require.Error(t, err)
				assert.ErrorIs(t, err, context.DeadlineExceeded)
				assert.Less(t, time.Since(start), 3*time.Second)
				assert.Equal(t, int32(1), hits.Load())
			case <-time.After(5 * time.Second):
				t.Fatal("the call did not give up on a stalled server")
			}
		})
	}

	t.Run("a stalled getFile", func(t *testing.T) {
		b, tg := mediaBot(t)
		b.media.downloadTimeout = 200 * time.Millisecond
		tg.GetFileFunc = func(ctx context.Context, _ *bot.GetFileParams) (*models.File, error) {
			<-ctx.Done() // the library's call honours its context
			return nil, ctx.Err()
		}
		done := make(chan error, 1)
		go func() {
			_, err := b.downloadTelegramFile(context.Background(), "f1")
			done <- err
		}()
		select {
		case err := <-done:
			assert.ErrorIs(t, err, context.DeadlineExceeded)
		case <-time.After(5 * time.Second):
			t.Fatal("the download did not give up on a stalled getFile")
		}
	})
}

// An oversized body is refused, without reading it all: by its length when
// it names one, or once it ran past the cap; a download getFile names as
// too large is not even asked for.
func TestMedia_AnOversizedBodyIsRefused(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	big := strings.Repeat("x", 4096)
	for _, call := range mediaCalls {
		for _, chunked := range []bool{false, true} {
			t.Run(call.name+map[bool]string{false: ", with its length", true: ", streamed"}[chunked], func(t *testing.T) {
				b, tg := mediaBot(t)
				b.media.downloadBytes, b.media.sttBytes, b.media.ttsBytes = 1024, 1024, 1024
				body := big
				if call.name == "speech to text" {
					body = `{"text":"` + big + `"}`
				}
				srv, _ := servingServer(t, http.StatusOK, body, chunked)

				err := call.run(t, b, tg, srv.URL)

				assert.ErrorIs(t, err, errTooLarge)
			})
		}
	}

	t.Run("a download getFile names as too large", func(t *testing.T) {
		b, tg := mediaBot(t)
		srv, hits := servingServer(t, http.StatusOK, "OggS", false)
		downloadsFrom(tg, srv.URL, telegramDownloadLimit+1<<20+1)

		_, err := b.downloadTelegramFile(context.Background(), "f1")

		assert.ErrorIs(t, err, errTooLarge)
		assert.Zero(t, hits.Load(), "it is not downloaded")
	})
}

// An error body is capped too: the error says what the server said, up to
// a kilobyte of it.
//
// The error goes to the log, and a provider's error can quote what it was
// sent, the text to speak or the words it heard: so it holds the body only
// with debug_screening, and its size, of what errorBody kept, otherwise
// (errorBodyShown, HC2-3 round 2).
func TestMedia_AnErrorBodyIsCapped(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	body := `{"detail":[{"msg":"` + strings.Repeat("bad ", 10000) + `"}]}`
	kept := strings.TrimSpace(body[:defaultMediaBudgets.errorBytes])
	for _, call := range mediaCalls[1:] { // ElevenLabs
		for _, debug := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, debug_screening=%v", call.name, debug), func(t *testing.T) {
				b, tg := mediaBot(t)
				b.config.DebugScreening = debug
				srv, _ := servingServer(t, http.StatusUnprocessableEntity, body, true)

				err := call.run(t, b, tg, srv.URL)

				require.Error(t, err)
				if !debug {
					assert.Contains(t, err.Error(), fmt.Sprintf("status 422: (%d bytes, shown with debug_screening)", len(kept)))
					assert.NotContains(t, err.Error(), "detail")
					assert.NotContains(t, err.Error(), "bad")
					return
				}
				assert.Contains(t, err.Error(), "status 422: "+kept)
				assert.Less(t, len(err.Error()), int(defaultMediaBudgets.errorBytes)+200)
			})
		}
	}
}

// trackingBody is a response body that knows whether it was closed.
type trackingBody struct {
	io.Reader
	closed atomic.Bool
}

func (b *trackingBody) Close() error { b.closed.Store(true); return nil }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// countingBody is a response body that counts the bytes read from it.
type countingBody struct {
	io.Reader
	read atomic.Int64
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	b.read.Add(int64(n))
	return n, err
}

func (b *countingBody) Close() error { return nil }

// A body whose length is named over the cap is refused before any of it is
// read; one with no length is read one byte past the cap at most.
func TestMedia_AnOversizedBodyIsNotReadPastItsCap(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	named := &countingBody{Reader: strings.NewReader(strings.Repeat("x", 4096))}
	_, err := readCapped(&http.Response{Body: named, ContentLength: 4096}, 1024)
	assert.ErrorIs(t, err, errTooLarge)
	assert.Zero(t, named.read.Load(), "refused by its length, unread")

	streamed := &countingBody{Reader: strings.NewReader(strings.Repeat("x", 4096))}
	_, err = readCapped(&http.Response{Body: streamed, ContentLength: -1}, 1024)
	assert.ErrorIs(t, err, errTooLarge)
	assert.Equal(t, int64(1025), streamed.read.Load(), "read one byte past the cap, no more")

	fits := &countingBody{Reader: strings.NewReader("ID3-audio")}
	data, err := readCapped(&http.Response{Body: fits, ContentLength: -1}, 1024)
	require.NoError(t, err)
	assert.Equal(t, "ID3-audio", string(data))
}

// The text-to-speech body is closed on every path: audio, audio too large,
// and an error.
func TestMedia_TheTTSBodyIsClosed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	cases := []struct {
		name   string
		status int
		body   string
		ok     bool
	}{
		{"audio", http.StatusOK, "ID3-audio", true},
		{"audio too large", http.StatusOK, strings.Repeat("x", 2048), false},
		{"an error", http.StatusInternalServerError, `{"detail":"down"}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, _ := mediaBot(t)
			b.media.ttsBytes = 1024
			body := &trackingBody{Reader: strings.NewReader(c.body)}
			b.mediaHTTP = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				_, _ = io.Copy(io.Discard, r.Body)
				return &http.Response{StatusCode: c.status, Body: body, ContentLength: -1, Header: http.Header{}, Request: r}, nil
			})}

			audio, err := b.generateSpeech(context.Background(), "Table booked.")

			assert.True(t, body.closed.Load(), "the body is closed")
			if c.ok {
				require.NoError(t, err)
				assert.Equal(t, []byte(c.body), audio)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

// ttsRequests stands in for ElevenLabs' text to speech, speaking every
// request, and keeps the text of each.
func ttsRequests(t *testing.T, b *Bot) func() []string {
	t.Helper()
	var mu sync.Mutex
	var texts []string
	tts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		texts = append(texts, req.Text)
		mu.Unlock()
		_, _ = io.WriteString(w, "ID3-audio")
	}))
	t.Cleanup(tts.Close)
	b.ttsURL = tts.URL + "/"
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), texts...)
	}
}

// A reply longer than the speech model takes in one request is split, at
// paragraph, line and word boundaries, into pieces it takes, each spoken and
// sent in turn; the reply is recorded whole, with every audio message.
func TestMedia_TTSInputIsSplit(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	para := strings.TrimSpace(strings.Repeat("The table is booked for eight. ", 100)) // 3099 characters
	response := para + "\n\n" + para
	b, tg := setupBotForTest(t, 123)
	useAnthropicStub(b, newAnthropicStub(t, answerStream(response)))
	(&voiceStubs{text: transcript}).install(t, b, tg)
	b.config.ElevenLabsModel = "eleven_v3" // 5,000 characters a request
	spoken := ttsRequests(t, b)
	var audios atomic.Int32
	tg.SendAudioFunc = func(context.Context, *bot.SendAudioParams) (*models.Message, error) {
		return &models.Message{ID: int(3000 + audios.Add(1))}, nil
	}
	recordSends(tg)

	b.handleUpdate(context.Background(), nil, &models.Update{Message: voiceMessage(123, 906)})
	waitAllIdle(t, b)

	assert.Equal(t, []string{para, para}, spoken(), "two pieces, split at the paragraph")
	assert.Equal(t, int32(2), audios.Load())
	rows := replyRows(t, b, 123)
	require.Len(t, rows, 1)
	assert.Equal(t, response, rows[0].Text, "recorded whole")
	assert.Equal(t, []int{3001, 3002}, rows[0].TelegramMessageIDs)
}

// A spoken reply whose second piece's audio is refused goes on as text from
// that piece: what was spoken is not sent again, and the reply is recorded
// whole, with the audio's message and the text's.
func TestMedia_ASpokenReplyCutShortGoesOnAsText(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	para := strings.TrimSpace(strings.Repeat("The table is booked for eight. ", 100))
	response := para + "\n\n" + strings.ToUpper(para)
	b, tg := setupBotForTest(t, 123)
	useAnthropicStub(b, newAnthropicStub(t, answerStream(response)))
	(&voiceStubs{text: transcript}).install(t, b, tg)
	b.config.ElevenLabsModel = "eleven_v3"
	spoken := ttsRequests(t, b)
	var audios atomic.Int32
	tg.SendAudioFunc = func(context.Context, *bot.SendAudioParams) (*models.Message, error) {
		if audios.Add(1) == 2 {
			return nil, errBlocked
		}
		return &models.Message{ID: 3001}, nil
	}
	sends := installSends(tg, nil)

	b.handleUpdate(context.Background(), nil, &models.Update{Message: voiceMessage(123, 906)})
	waitAllIdle(t, b)

	assert.Equal(t, []string{para, strings.ToUpper(para)}, spoken())
	_, sent := sends.snapshot()
	assert.Equal(t, []string{strings.ToUpper(para)}, sent, "the rest goes out as text, and only the rest")
	rows := replyRows(t, b, 123)
	require.Len(t, rows, 1)
	assert.Equal(t, response, rows[0].Text, "recorded whole")
	assert.Equal(t, []int{3001, 2001}, rows[0].TelegramMessageIDs)
}

// Each model's limit is the one ElevenLabs documents; a model it does not
// list gets the smallest of them.
func TestMedia_TTSCharLimitIsTheModels(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	for model, want := range map[string]int{
		"":                       10000, // eleven_multilingual_v2, the default
		"eleven_multilingual_v2": 10000,
		"eleven_v3":              5000,
		"eleven_flash_v2_5":      40000,
		"eleven_flash_v2":        30000,
		"eleven_turbo_v2_5":      40000, // deprecated, functionally equivalent to eleven_flash_v2_5
		"eleven_turbo_v2":        30000, // and to eleven_flash_v2
		"eleven_some_new_model":  5000,
	} {
		b.config.ElevenLabsModel = model
		assert.Equal(t, want, b.ttsCharLimit(), "model %q", model)
	}
}

// A 429 on the audio is waited out and the audio sent again, once.
func TestMedia_AFloodedAudioIsSentAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := setupBotForTest(t, 123)
	useAnthropicStub(b, newAnthropicStub(t, answerStream("Table booked.")))
	(&voiceStubs{text: transcript}).install(t, b, tg)
	ttsRequests(t, b)
	waits := recordFloodWaits(b)
	var calls atomic.Int32
	var bodies []string
	var mu sync.Mutex
	tg.SendAudioFunc = func(_ context.Context, p *bot.SendAudioParams) (*models.Message, error) {
		data, _ := io.ReadAll(p.Audio.(*models.InputFileUpload).Data)
		mu.Lock()
		bodies = append(bodies, string(data))
		mu.Unlock()
		if calls.Add(1) == 1 {
			return nil, flooded(2)
		}
		return &models.Message{ID: 3001}, nil
	}
	sends := installSends(tg, nil)

	b.handleUpdate(context.Background(), nil, &models.Update{Message: voiceMessage(123, 906)})
	waitAllIdle(t, b)

	assert.Equal(t, int32(2), calls.Load())
	mu.Lock()
	assert.Equal(t, []string{"ID3-audio", "ID3-audio"}, bodies, "the same audio, whole, each time")
	mu.Unlock()
	assert.Equal(t, []time.Duration{2 * time.Second}, waits())
	_, sent := sends.snapshot()
	assert.Empty(t, sent, "no text fallback")
	rows := replyRows(t, b, 123)
	require.Len(t, rows, 1)
	assert.Equal(t, []int{3001}, rows[0].TelegramMessageIDs)
}

// The budgets every bot starts with.
func TestMedia_DefaultBudgets(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	assert.Equal(t, 60*time.Second, b.media.downloadTimeout)
	assert.Equal(t, int64(21<<20), b.media.downloadBytes, "getFile's 20 MB and a margin")
	assert.Equal(t, int64(50_000_000), b.media.ttsBytes, "what sendAudio takes")
	assert.Equal(t, 2*time.Minute, b.media.sttTimeout)
	assert.Equal(t, 30*time.Minute, b.media.sttMaxTimeout)
	assert.Equal(t, 2*time.Minute, b.media.ttsTimeout)
	assert.Equal(t, int64(16<<20), b.media.sttBytes)
	assert.Equal(t, int64(1<<10), b.media.errorBytes)
	assert.Equal(t, 10_000, b.media.voiceChars, "spoken per reply")
	assert.Equal(t, 5*time.Minute, b.media.voiceTimeout, "for a voice reply in all")
}

// A media turn waiting for its conversation behind a running turn gives up
// when its update's context ends: it does not wait for that turn, it owns
// nothing, and it leaves no waiter behind; its message is not answered.
func TestMedia_AWaitForTheConversationEndsWithItsContext(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, candleFarmStream(), 1)
	b, _ := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	go b.handleUpdate(context.Background(), nil, directText(10, customer, "Where is the candle farm?"))
	require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 5*time.Second, time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)
		b.handleUpdate(ctx, nil, &models.Update{Message: &models.Message{ID: 11,
			Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer,
			Sticker: &models.Sticker{FileID: "stk", Emoji: "😀"}}})
	}()
	require.Eventually(t, func() bool {
		b.turnsMu.Lock()
		defer b.turnsMu.Unlock()
		return len(b.mediaWaiters[chatKey(customer.ID)]) == 1
	}, 5*time.Second, time.Millisecond, "the sticker waits behind the running turn")
	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		open()
		t.Fatal("the wait did not end with its context")
	}
	b.turnsMu.Lock()
	waiting := len(b.mediaWaiters[chatKey(customer.ID)])
	b.turnsMu.Unlock()
	assert.Zero(t, waiting, "no waiter is left behind")
	open()
	waitAllIdle(t, b)
	assert.Len(t, stub.requestBetas(), 1, "the sticker is not answered")
	assert.Nil(t, storedRow(t, b, customer.ID, "Sent a sticker: 😀").AnsweredOn)
}
