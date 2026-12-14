package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// H-C2 batch G2 round 2, R2-3 (the blind review's F2, the scoped review's
// S1): only a voice note's own download past its limit is "too long"
// (voiceTooLarge); ElevenLabs' transcript past media.sttBytes, errTooLarge
// as well, is a transcription that failed, as before G2.

// The blind review's P3 (red at 72efa3e): with business.voice_notes on, a
// 3-second note within every cap, downloaded whole and sent to ElevenLabs,
// whose transcript's answer runs past media.sttBytes (a misbehaving server
// or proxy; the bound is shrunk here to make one), is not understood: its
// customer is told so, and the error is logged as a failed transcription.
// At 72efa3e the answer's errTooLarge took the download's branch: the
// customer was told the note was too long, and the log said its download
// was over the cap.
func TestBusiness_AnOversizedTranscriptIsNotATooLongNote(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, tg, fetched, heard := voiceNoteBot(t, true)
	logs := captureInfo(t)
	errs := captureErrors(t)
	b.media.sttBytes = 8 // the transcript's answer is over its bound

	b.handleUpdate(context.Background(), nil, customerVoiceNote(5, 3, 0))
	waitAllIdle(t, b)

	require.Equal(t, int32(1), fetched.Load(), "downloaded")
	require.Equal(t, int32(1), heard.Load(), "its audio went to ElevenLabs")
	assert.Empty(t, stub.requestBetas(), "no turn")
	assert.Equal(t, []string{"Sorry, I couldn't understand your voice message."}, sentTexts(tg.sent))
	assert.NotContains(t, logs.String(), "its download is over the cap")
	assert.Contains(t, errs.String(), "Error transcribing voice message")
}

// A pin (the controller's surviving mutant c8_too_large_everywhere): outside
// a Business chat a voice note whose download runs past media.downloadBytes
// (shrunk here) is not understood, as before G2, and gets no Business
// notice: the cap's notice is a Business chat's alone.
func TestVoice_ADownloadOverTheBudgetOutsideABusinessChatIsNotUnderstood(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, tg, fetched, heard := voiceNoteBot(t, false)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.media.downloadBytes = 16
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "OggS"+strings.Repeat("x", 64))
	}))
	t.Cleanup(files.Close)
	b.tgBot.(*MockTelegramClient).FileDownloadLinkFunc = func(*models.File) string { return files.URL }

	b.handleUpdate(context.Background(), nil, &models.Update{Message: voiceMessage(123, 40)})
	waitAllIdle(t, b)

	require.Equal(t, int32(1), fetched.Load(), "its download began")
	assert.Zero(t, heard.Load(), "nothing of it goes to ElevenLabs")
	assert.Empty(t, stub.requestBetas(), "no turn")
	assert.Equal(t, []string{"Sorry, I couldn't understand your voice message."}, sentTexts(tg.sent))
}
