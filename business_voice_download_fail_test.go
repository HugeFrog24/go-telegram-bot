package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
)

// H-C2 batch G2 round 3, R3-3 (the controller's F-C2), a pin (passes at
// 759be1b): with business.voice_notes on, a customer's voice note whose
// download fails for another reason than its size (getFile fails, or the
// file's server answers other than 200) is one the bot could not
// understand, as before G2: its sender is told so, and it is not logged as
// a download over the cap. Only the note's own download past its limit is
// a voiceTooLarge (transcribeVoiceUpTo).
func TestBusiness_AVoiceNoteWhoseDownloadFailsIsNotUnderstood(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, fail := range map[string]func(t *testing.T, mock *MockTelegramClient){
		"getFile fails": func(_ *testing.T, mock *MockTelegramClient) {
			mock.GetFileFunc = func(context.Context, *bot.GetFileParams) (*models.File, error) {
				return nil, errors.New("getFile: bad gateway")
			}
		},
		"its server answers 500": func(t *testing.T, mock *MockTelegramClient) {
			files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "down", http.StatusInternalServerError)
			}))
			t.Cleanup(files.Close)
			mock.FileDownloadLinkFunc = func(*models.File) string { return files.URL }
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, stub, tg, _, heard := voiceNoteBot(t, true)
			info := captureInfo(t)
			_ = captureErrors(t)
			fail(t, b.tgBot.(*MockTelegramClient))

			b.handleUpdate(context.Background(), nil, customerVoiceNote(5, 30, 0))
			waitAllIdle(t, b)

			assert.Zero(t, heard.Load(), "nothing of it goes to ElevenLabs")
			assert.Empty(t, stub.requestBetas(), "no turn")
			assert.Equal(t, []string{"Sorry, I couldn't understand your voice message."}, sentTexts(tg.sent))
			assert.NotContains(t, info.String(), "its download is over the cap")
		})
	}
}
