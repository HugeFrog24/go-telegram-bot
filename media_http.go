package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// The bot's media HTTP: the downloads of the files users send (Telegram) and
// the calls to ElevenLabs. Each call is bounded end to end, and so is what it
// may bring back (H2, EXT-9): a stalled or flooding server can hold neither
// a turn nor the bot's memory.

const (
	// telegramDownloadLimit is getFile's limit: "For the moment, bots can
	// download files of up to 20MB in size." Read as 20 MiB, the larger of
	// the two readings.
	telegramDownloadLimit = 20 << 20
	// telegramAudioLimit is sendAudio's: "Bots can currently send audio
	// files of up to 50 MB in size." Read as 50,000,000 bytes, the smaller of
	// the two readings: audio over it could not be sent anyway.
	telegramAudioLimit = 50_000_000
)

// mediaBudgets bounds the bot's media HTTP: how long one call may take, from
// its first byte out to its last byte in, and how many bytes a response may
// bring.
type mediaBudgets struct {
	// downloadTimeout and downloadBytes bound a Telegram file download, the
	// getFile call included: 60 s, and getFile's limit with a margin of 1 MiB,
	// so a file at the limit is never cut off by the cap.
	downloadTimeout time.Duration
	downloadBytes   int64
	// sttTimeout, sttMaxTimeout and sttBytes bound one speech-to-text call:
	// the note's upload, its transcription, and the transcript, which
	// carries timing for every word. The call may take a quarter of the
	// note's length (sttTimeoutFor), at least 2 minutes and at most 30: an
	// hour-long note gets 15 minutes, where speech-to-text runs many times
	// faster than the note plays, and the ceiling still covers the quarter
	// of a two-hour note (the download cap holds some three hours of Opus at
	// 16 kb/s). 16 MiB holds the transcript of the longest note the
	// download cap lets in (some 20 MiB of Opus at 16 kb/s, nearly three
	// hours, about 25,000 words at some 300 bytes of JSON each, spacing
	// included), with room to spare.
	sttTimeout    time.Duration
	sttMaxTimeout time.Duration
	sttBytes      int64
	// ttsTimeout and ttsBytes bound one text-to-speech call, and the audio
	// it comes back as: at most what sendAudio takes. At the default output
	// (MP3, 128 kb/s) the most text any model takes in one request, 40,000
	// characters (about 40 minutes), is some 38 MB.
	ttsTimeout time.Duration
	ttsBytes   int64
	// errorBytes is how much of an error response's body is kept, for the
	// log: ElevenLabs' validation errors are a short JSON list.
	errorBytes int64
	// voiceChars and voiceTimeout bound one voice reply as a whole (blind
	// H-A #4): what of it is spoken, and how long its speech and audio sends
	// may take in all, a redo's being a reply of its own. Past either, the
	// rest goes out as text (speakReply).
	//
	// 10,000 characters is one request of the default model
	// (eleven_multilingual_v2) and at most two of any model ElevenLabs lists
	// (5,000 at the least): some ten minutes of speech, some 10 MB of MP3 at
	// the default 128 kb/s, well past any reply a voice note calls for (the
	// default max_tokens, 1,000 tokens, is some 4,000 characters), while it
	// caps what one reply costs in ElevenLabs characters, which a group
	// member could otherwise inflate through an admin's reply.
	//
	// 5 minutes lets two pieces each take their full ttsTimeout and still
	// send their audio, where speech of 10,000 characters takes well under
	// a minute; without it, each piece could hold the conversation for its
	// speech, three audio sends and the flood wait, with no bound on the
	// number of pieces.
	voiceChars   int
	voiceTimeout time.Duration
}

// defaultMediaBudgets is every bot's (NewBot); tests shrink them.
var defaultMediaBudgets = mediaBudgets{
	downloadTimeout: 60 * time.Second,
	downloadBytes:   telegramDownloadLimit + 1<<20,
	sttTimeout:      2 * time.Minute,
	sttMaxTimeout:   30 * time.Minute,
	sttBytes:        16 << 20,
	ttsTimeout:      2 * time.Minute,
	ttsBytes:        telegramAudioLimit,
	errorBytes:      1 << 10,
	voiceChars:      10_000,
	voiceTimeout:    5 * time.Minute,
}

// errTooLarge is a response body over the bytes its call may bring.
var errTooLarge = errors.New("the response is over its size limit")

// readCapped reads resp's body whole, but refuses one of more than limit
// bytes (errTooLarge): by its Content-Length before reading anything, or
// once it read past limit, never more than one byte past it. A body whose
// length is known is read into one buffer of that size, not grown as it
// comes, so a large one (an audio reply) is held once.
func readCapped(resp *http.Response, limit int64) ([]byte, error) {
	if resp.ContentLength > limit {
		return nil, fmt.Errorf("%w: %d bytes, over %d", errTooLarge, resp.ContentLength, limit)
	}
	if resp.ContentLength >= 0 {
		data := make([]byte, resp.ContentLength)
		if _, err := io.ReadFull(resp.Body, data); err != nil {
			return nil, err
		}
		return data, nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: over %d bytes", errTooLarge, limit)
	}
	return data, nil
}

// errorBody is at most limit bytes of the body of a failed call, trimmed,
// for its error: a server can make it as long as it likes.
func errorBody(resp *http.Response, limit int64) string {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, limit))
	return strings.TrimSpace(string(data))
}

// errorBodyShown is what the error of a failed ElevenLabs call (speech or
// transcription) says of its body, errorBody's media.errorBytes of it: the
// body only with debug_screening, its size otherwise (shown), since a
// provider's error can quote what it was sent, the text to speak or the
// words it heard, and the error goes to the log (HC2-3, round 2).
func (b *Bot) errorBodyShown(resp *http.Response) string {
	return shown(b.config.DebugScreening, errorBody(resp, b.media.errorBytes), 0)
}

// sttTimeoutFor is how long the transcription of a voice note of duration
// may take: a quarter of the note's length, at least sttTimeout and at most
// sttMaxTimeout, so a long note is not cut off at the two minutes a short
// one gets. The duration is what the sender's client told Telegram: one
// that lies holds the call, which holds no conversation, to the ceiling at
// most.
func (m mediaBudgets) sttTimeoutFor(duration time.Duration) time.Duration {
	return min(max(m.sttTimeout, duration/4), m.sttMaxTimeout)
}
