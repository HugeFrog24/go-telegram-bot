package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Blind H-A #4: a voice reply has an overall budget. It speaks at most
// media.voiceChars characters, the rest going out as text through the
// honest path, and all of its speech and audio sends end within
// media.voiceTimeout, after which what is left goes out as text too.

// A reply over the cap is spoken up to it, cut at a paragraph, line or word,
// and the rest goes out as text; the reply is filed whole, with the audio's
// message and the text's.
func TestMedia_AVoiceReplyIsSpokenUpToItsCap(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	first := strings.TrimSpace(strings.Repeat("The table is booked. ", 2)) // 41 characters
	rest := "Bring the voucher.\n\nParking is free."
	response := first + "\n\n" + rest
	b, tg := setupBotForTest(t, 123)
	useAnthropicStub(b, newAnthropicStub(t, answerStream(response)))
	(&voiceStubs{text: transcript}).install(t, b, tg)
	b.media.voiceChars = 60
	spoken := ttsRequests(t, b)
	var audios atomic.Int32
	tg.SendAudioFunc = func(context.Context, *bot.SendAudioParams) (*models.Message, error) {
		return &models.Message{ID: int(3000 + audios.Add(1))}, nil
	}
	sends := installSends(tg, nil)

	b.handleUpdate(context.Background(), nil, &models.Update{Message: voiceMessage(123, 906)})
	waitAllIdle(t, b)

	assert.Equal(t, []string{first}, spoken(), "spoken up to the cap, at the paragraph")
	_, sent := sends.snapshot()
	assert.Equal(t, []string{rest}, sent, "the rest goes out as text")
	rows := replyRows(t, b, 123)
	require.Len(t, rows, 1)
	assert.Equal(t, response, rows[0].Text, "filed whole")
	assert.Equal(t, []int{3001, 2001}, rows[0].TelegramMessageIDs)
}

// Speech, or an audio send, that outlasts the reply's deadline is given up,
// however long each call may take on its own, and the reply goes out as
// text.
func TestMedia_AVoiceReplyHasADeadline(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, stalls := range []string{"speech", "the audio send"} {
		t.Run(stalls, func(t *testing.T) {
			b, tg := setupBotForTest(t, 123)
			useAnthropicStub(b, newAnthropicStub(t, answerStream("Table booked.")))
			(&voiceStubs{text: transcript}).install(t, b, tg)
			b.media.voiceTimeout = 300 * time.Millisecond // each call's own budget stays as long as it was
			if stalls == "speech" {
				srv, _ := stalledServer(t)
				b.ttsURL = srv.URL + "/"
			} else {
				speakingTTS(t, b)
				tg.SendAudioFunc = func(ctx context.Context, _ *bot.SendAudioParams) (*models.Message, error) {
					select {
					case <-ctx.Done(): // the library's call ends with its context
						return nil, ctx.Err()
					case <-time.After(5 * time.Second):
						return nil, context.DeadlineExceeded
					}
				}
			}
			sends := installSends(tg, nil)
			start := time.Now()

			b.handleUpdate(context.Background(), nil, &models.Update{Message: voiceMessage(123, 906)})
			waitAllIdle(t, b)

			assert.Less(t, time.Since(start), 3*time.Second, "the reply's deadline ends it")
			_, sent := sends.snapshot()
			assert.Equal(t, []string{"Table booked."}, sent, "and the reply goes out as text")
			rows := replyRows(t, b, 123)
			require.Len(t, rows, 1)
			assert.Equal(t, []int{2001}, rows[0].TelegramMessageIDs)
		})
	}
}

// An audio body whose length is known is read into one buffer of exactly
// that size, never grown as it comes in; one shorter than it said fails.
func TestMedia_ABodyOfKnownLengthIsHeldOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	audio := strings.Repeat("A", 3000)
	data, err := readCapped(&http.Response{Body: io.NopCloser(strings.NewReader(audio)), ContentLength: 3000}, 1<<20)
	require.NoError(t, err)
	assert.Equal(t, audio, string(data))
	assert.Equal(t, len(data), cap(data), "one buffer, of the body's size")

	_, err = readCapped(&http.Response{Body: io.NopCloser(strings.NewReader("short")), ContentLength: 3000}, 1<<20)
	assert.Error(t, err, "a body shorter than its length")
}

// The transcription of a voice note may take a quarter of the note's length,
// at least media.sttTimeout and at most media.sttMaxTimeout, so a long note
// is not cut off at the two minutes a short one gets.
func TestMedia_TheTranscriptionBudgetGrowsWithTheNote(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	m := defaultMediaBudgets
	for duration, want := range map[time.Duration]time.Duration{
		0:                2 * time.Minute,
		20 * time.Second: 2 * time.Minute,
		10 * time.Minute: 150 * time.Second,
		time.Hour:        15 * time.Minute,
		3 * time.Hour:    30 * time.Minute,
	} {
		assert.Equal(t, want, m.sttTimeoutFor(duration), "a note of %v", duration)
	}

	b, tg := setupBotForTest(t, 123)
	useAnthropicStub(b, newAnthropicStub(t, answerStream("Table booked.")))
	(&voiceStubs{text: transcript}).install(t, b, tg)
	stt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(400 * time.Millisecond) // a long note takes a while
		_, _ = io.WriteString(w, `{"text":`+jsonString(transcript)+`}`)
	}))
	t.Cleanup(stt.Close)
	b.sttURL = stt.URL
	b.media.sttTimeout, b.media.sttMaxTimeout = 100*time.Millisecond, 10*time.Second
	sends := installSends(tg, nil)
	note := voiceMessage(123, 906)
	note.Voice.Duration = 4 // seconds: a budget of one second

	b.handleUpdate(context.Background(), nil, &models.Update{Message: note})
	waitAllIdle(t, b)

	_, sent := sends.snapshot()
	assert.Equal(t, []string{"Table booked."}, sent, "transcribed within its budget, and answered")
}
