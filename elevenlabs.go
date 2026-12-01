package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"time"
)

const elevenLabsDefaultModel = "eleven_multilingual_v2"

// The ElevenLabs endpoints every new bot starts with; variables so the test
// binary can point them at this machine before any bot exists.
var (
	elevenLabsTTSURL = "https://api.elevenlabs.io/v1/text-to-speech/"
	elevenLabsSTTURL = "https://api.elevenlabs.io/v1/speech-to-text"
)

// ttsCharLimits is the most characters one text-to-speech request takes, by
// model, as ElevenLabs documents it (elevenlabs.io/docs/models, "Character
// limits", read 2026-11-17 and 2026-11-18). The deprecated turbo models are
// not in that table, but the page calls them "functionally equivalent" to
// the flash models, which are: they take the flash models' limits.
var ttsCharLimits = map[string]int{
	"eleven_v4":              10_000,
	"eleven_v3":              5_000,
	"eleven_multilingual_v2": 10_000,
	"eleven_multilingual_v1": 10_000,
	"eleven_flash_v2_5":      40_000,
	"eleven_flash_v2":        30_000,
	"eleven_turbo_v2_5":      40_000,
	"eleven_turbo_v2":        30_000,
}

// ttsSmallestCharLimit is the limit of a model ElevenLabs lists no limit for
// (one newer than this table, or one it no longer documents): the smallest it lists, so
// a request never goes over the limit unknowingly; at worst a reply is spoken
// in a few more pieces than it needs.
const ttsSmallestCharLimit = 5_000

// ttsModel is the speech model the bot's replies are spoken with.
func (b *Bot) ttsModel() string {
	if b.config.ElevenLabsModel == "" {
		return elevenLabsDefaultModel
	}
	return b.config.ElevenLabsModel
}

// ttsCharLimit is the most characters one of the bot's text-to-speech
// requests may carry (ttsCharLimits): a longer reply is spoken in pieces
// (speakReply).
func (b *Bot) ttsCharLimit() int {
	if limit, ok := ttsCharLimits[b.ttsModel()]; ok {
		return limit
	}
	return ttsSmallestCharLimit
}

// generateSpeech speaks text, which must be within ttsCharLimit, and returns
// the audio whole, at most media.ttsBytes of it, so it can be sent again
// after a 429. The call is bounded by media.ttsTimeout, and its body is
// closed on every path.
func (b *Bot) generateSpeech(ctx context.Context, text string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, b.media.ttsTimeout)
	defer cancel()
	body, err := json.Marshal(map[string]string{
		"text":     text,
		"model_id": b.ttsModel(),
	})
	if err != nil {
		return nil, fmt.Errorf("elevenlabs TTS marshal error: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		b.ttsURL+b.config.ElevenLabsVoiceID, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("elevenlabs TTS request error: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("xi-api-key", b.config.ElevenLabsAPIKey)

	resp, err := b.mediaHTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("elevenlabs TTS error: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("elevenlabs TTS error: status %d: %s", resp.StatusCode, errorBody(resp, b.media.errorBytes))
	}
	audio, err := readCapped(resp, b.media.ttsBytes)
	if err != nil {
		return nil, fmt.Errorf("elevenlabs TTS audio: %w", err)
	}
	return audio, nil
}

// transcribeVoice downloads the voice note fileID, duration long
// (downloadTelegramFile), and transcribes it. Once its audio is downloaded,
// before any of it goes to the speech service, it asks live: an error (the
// note cleared or deleted during its download, mediaItemLive) sends
// nothing, and is returned as it is. The call is bounded by
// media.sttTimeoutFor(duration), and its answer by media.sttBytes.
func (b *Bot) transcribeVoice(ctx context.Context, fileID string, duration time.Duration, live func() error) (string, error) {
	audioBytes, err := b.downloadTelegramFile(ctx, fileID)
	if err != nil {
		return "", err
	}
	if err := live(); err != nil {
		return "", err // gone while its audio downloaded: none of it is sent
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("model_id", "scribe_v2"); err != nil {
		return "", fmt.Errorf("multipart write error: %w", err)
	}
	part, err := mw.CreateFormFile("file", "audio.ogg")
	if err != nil {
		return "", fmt.Errorf("multipart create file error: %w", err)
	}
	if _, err := part.Write(audioBytes); err != nil {
		return "", fmt.Errorf("multipart copy error: %w", err)
	}
	if err := mw.Close(); err != nil {
		return "", fmt.Errorf("multipart close error: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, b.media.sttTimeoutFor(duration))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.sttURL, &buf)
	if err != nil {
		return "", fmt.Errorf("create STT request error: %w", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("xi-api-key", b.config.ElevenLabsAPIKey)

	sttResp, err := b.mediaHTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("elevenlabs STT request error: %w", err)
	}
	defer func() { _ = sttResp.Body.Close() }()

	if sttResp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("elevenlabs STT error: status %d: %s", sttResp.StatusCode, errorBody(sttResp, b.media.errorBytes))
	}
	data, err := readCapped(sttResp, b.media.sttBytes)
	if err != nil {
		return "", fmt.Errorf("elevenlabs STT response: %w", err)
	}
	var result struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return "", fmt.Errorf("elevenlabs STT decode error: %w", err)
	}
	return result.Text, nil
}
