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
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// H-C2 batch G2 round 2, R2-6: pins for two of the scoped review's surviving
// mutants of batch G2 (probes/hc2-G2-scoped/tools/mut_scoped_g2.py), each
// passing at 72efa3e.

// S4, a pin (s2_download_cap_everywhere): outside a Business chat a voice
// note has no cap: an admin's note in their own chat whose download is over
// 1 MiB (a Business chat's cap) and under media.downloadBytes is downloaded
// whole, sent whole to ElevenLabs, transcribed and answered.
func TestVoice_OutsideABusinessChatANoteOverOneMiBIsTranscribed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, tg, fetched, _ := voiceNoteBot(t, false)
	audio := "OggS" + strings.Repeat("x", businessVoiceMaxBytes+100)
	require.Greater(t, b.media.downloadBytes, int64(len(audio)), "under the media budget's bound")
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, audio)
	}))
	t.Cleanup(files.Close)
	b.tgBot.(*MockTelegramClient).FileDownloadLinkFunc = func(*models.File) string { return files.URL }
	var heardBytes atomic.Int64
	stt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		heardBytes.Store(n)
		_, _ = io.WriteString(w, `{"text":`+jsonString(transcript)+`}`)
	}))
	t.Cleanup(stt.Close)
	b.sttURL = stt.URL
	var spoken atomic.Int32
	b.tgBot.(*MockTelegramClient).SendAudioFunc = func(context.Context, *bot.SendAudioParams) (*models.Message, error) {
		return &models.Message{ID: 900 + int(spoken.Add(1))}, nil
	}

	b.handleUpdate(context.Background(), nil, &models.Update{Message: voiceMessage(123, 40)})
	waitAllIdle(t, b)

	assert.Equal(t, int32(1), fetched.Load())
	assert.Greater(t, heardBytes.Load(), int64(len(audio)), "its whole audio went to ElevenLabs")
	require.Len(t, stub.requestBetas(), 1, "answered")
	assert.Equal(t, int32(1), spoken.Load(), "spoken")
	assert.Empty(t, sentTexts(tg.sent), "no notice")
}

// S7, a pin (s4_transcribe_unhooked; it answers the scoped review's I5 too):
// a disable of a customer's Business connection while ElevenLabs
// transcribes their voice note, driven through the voice handler, cancels
// the transcription's request (connectionWork): it does not run to its end.
// Nothing is answered or said.
func TestBusiness_ADisableDuringATranscriptionCancelsItsRequest(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, tg, _, _ := voiceNoteBot(t, true)
	_ = captureInfo(t)
	_ = captureErrors(t)
	arrived, cancelled := make(chan struct{}), make(chan bool, 1)
	var once sync.Once
	stt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		first := false
		once.Do(func() { first = true; close(arrived) })
		if !first {
			return
		}
		select {
		case <-r.Context().Done():
			cancelled <- true
		case <-time.After(3 * time.Second):
			cancelled <- false
			_, _ = io.WriteString(w, `{"text":"too late"}`)
		}
	}))
	t.Cleanup(stt.Close)
	b.sttURL = stt.URL
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handleUpdate(context.Background(), nil, customerVoiceNote(5, 3, 0))
	}()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("the note's transcription never reached ElevenLabs")
	}

	b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))
	assert.True(t, <-cancelled, "the disable cancels the transcription's request")
	<-done
	waitAllIdle(t, b)
	assert.Empty(t, stub.requestBetas(), "no turn")
	assert.Empty(t, sentTexts(tg.sent), "nothing is said")
}
