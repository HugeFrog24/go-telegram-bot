package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"sync"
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
		return nil, fmt.Errorf("elevenlabs TTS error: status %d: %s", resp.StatusCode, b.errorBodyShown(resp))
	}
	audio, err := readCapped(resp, b.media.ttsBytes)
	if err != nil {
		return nil, fmt.Errorf("elevenlabs TTS audio: %w", err)
	}
	return audio, nil
}

// transcribeVoice downloads the voice note fileID, duration long
// (downloadTelegramFile), and transcribes it. Once its audio is downloaded,
// before its request is built, it asks live, and again as each attempt of
// the request starts to send its body, once connected, before any byte of
// it goes out (liveBody, HC2-61; net/http sends the request again on a
// reused connection that failed before writing anything, and on HTTP/2's
// GOAWAY or REFUSED_STREAM, its GetBody): an error (the note cleared or
// deleted during its download, or while the request connects,
// mediaItemLive) sends none of its audio from then on, and is returned as
// it is, unless the server answered first (liveBody). At most three
// attempts send any of the audio (speechAttempts): the next is refused as
// it starts to, live not asked, and errSpeechResentTooOften is returned as
// such an error is. Audio already going out when the note is taken is not
// recalled.
// The call is bounded by media.sttTimeoutFor(duration), and its answer by
// media.sttBytes.
func (b *Bot) transcribeVoice(ctx context.Context, fileID string, duration time.Duration, live func() error) (string, error) {
	return b.transcribeVoiceUpTo(ctx, fileID, b.media.downloadBytes, duration, live)
}

// transcribeVoiceUpTo is transcribeVoice with the note's download bounded at
// limit bytes (downloadTelegramFileUpTo): a larger note is a voiceTooLarge,
// which wraps errTooLarge, and none of its audio is sent (a Business chat's
// cap, businessVoiceMaxBytes). A transcript larger than media.sttBytes is
// errTooLarge too, but no voiceTooLarge: the note was sent.
func (b *Bot) transcribeVoiceUpTo(ctx context.Context, fileID string, limit int64, duration time.Duration, live func() error) (string, error) {
	audioBytes, err := b.downloadTelegramFileUpTo(ctx, fileID, limit)
	if errors.Is(err, errTooLarge) {
		return "", voiceTooLarge{err}
	}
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
	audio, check := buf.Bytes(), &speechCheck{live: live, b: b}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.sttURL, check.body(audio))
	if err != nil {
		return "", fmt.Errorf("create STT request error: %w", err)
	}
	req.ContentLength = int64(len(audio)) // its length known, as for the buffer it reads: no chunked body
	// Sent again (net/http does so on a reused connection that failed
	// before writing anything, and on HTTP/2's GOAWAY or REFUSED_STREAM),
	// the request gets a fresh body over the same audio, as net/http gives
	// one whose body is a buffer: it asks the check again on its own first
	// Read, unless its attempt is past speechAttempts, which that Read
	// refuses, and shares this one's refusal (speechCheck).
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(check.body(audio)), nil }
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("xi-api-key", b.config.ElevenLabsAPIKey)

	sttResp, err := b.mediaHTTP.Do(req)
	if err != nil {
		if refused := check.refusal(); refused != nil {
			return "", refused // taken as an attempt began to send: none of that attempt's audio went out
		}
		return "", fmt.Errorf("elevenlabs STT request error: %w", err)
	}
	defer func() { _ = sttResp.Body.Close() }()

	if sttResp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("elevenlabs STT error: status %d: %s", sttResp.StatusCode, b.errorBodyShown(sttResp))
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

// voiceTooLarge is a voice note's own download past its limit
// (transcribeVoiceUpTo), told apart from ElevenLabs' transcript past
// media.sttBytes, which is errTooLarge as well. It reads as the download's
// error it wraps.
type voiceTooLarge struct{ err error }

func (e voiceTooLarge) Error() string { return e.err.Error() }
func (e voiceTooLarge) Unwrap() error { return e.err }

// speechCheck is the check a speech request's attempts share
// (transcribeVoice): live, asked on each attempt's body's first Read
// (liveBody), the attempts counted there, speechAttempts at most (attempt),
// and the first refusal, live's or the bound's, which every body's Read
// gives from then on, kept for transcribeVoice to return as it is,
// whichever attempt was refused (refusal).
type speechCheck struct {
	live func() error
	b    *Bot // its panic's log line (ask)

	mu       sync.Mutex
	attempts int   // the attempts counted, each on its body's first Read, speechAttempts at most (attempt)
	refused  error // live's refusal, or the bound's, nil while there was none
}

// speechAttempts is the most attempts of one speech request (transcribeVoice)
// that send any of its audio: the first, and two that net/http sends again
// (GetBody). An attempt is counted as its body's first Read comes, not as a
// body is made: net/http can call GetBody twice for one attempt (HTTP/2's own
// retry, then its Transport's rewindBody). A service that turns each attempt
// away once it has read the body (a GOAWAY on every new connection, after
// which net/http's Transport sends the request again at once, with no count,
// until the call's deadline; or REFUSED_STREAM on a connection it keeps,
// after which HTTP/2 sends it again up to seven times in about a minute)
// thus gets the audio three times at most: the next attempt's body is
// refused on its first Read (errSpeechResentTooOften), and the request fails
// with it.
//
// An attempt turned away before any of its body is read (HTTP/2: a
// connection that had a GOAWAY before the request's stream started on it)
// is not counted: it sends none of the audio, and asks no check. net/http's
// Transport then dials again, at once, with a body no attempt read: the
// same one (its rewindBody calls no GetBody for a body neither read nor
// closed), or a fresh one from GetBody, as HTTP/2 closes the body of a
// stream it never started (its own retry may call GetBody first, for a body
// it drops). Nor are two more counted: a connection whose SETTINGS allow no
// stream (MAX_CONCURRENT_STREAMS 0), which takes the same path as one with
// a GOAWAY and stays open, and a stream that started but was turned away
// before its body's first Read. A service that turned every connection away
// so can have the request dialed again until the call's deadline
// (media.sttTimeoutFor), at most, with no audio sent and no check asked: a
// pass of the Transport may end it sooner, with HTTP/2's error for a
// connection not established (errClientConnNotEstablished), but this bound
// does not end it.
const speechAttempts = 3

// errSpeechResentTooOften refuses a speech request's attempt past
// speechAttempts, on its body's first Read, before any of it is sent and
// without asking live: kept as a refusal is (speechCheck), it fails that
// attempt and the request, which transcribeVoice returns it for (unless the
// server answered first: liveBody). It is no clear's, deletion's or panic's
// refusal (it wraps neither errPhotoCleared nor errVoiceCheckPanicked): the
// voice handler meets it as any failed transcription.
var errSpeechResentTooOften = errors.New("the speech request was sent again too often")

// body is a fresh body over audio for one attempt of the request.
func (c *speechCheck) body(audio []byte) *liveBody {
	return &liveBody{audio: bytes.NewReader(audio), check: c}
}

// liveBody is the speech request's body (transcribeVoice), one for each
// attempt of it (the request's GetBody makes the next): audio, the
// multipart body built in memory, read only once the check passes, which
// it asks on its first Read, as it counts its attempt (attempt: one past
// speechAttempts is refused there, live not asked). The transport makes
// that Read once connected, after the request's headers (it is no reader
// the transport knows is in memory, so the headers are flushed first:
// net/http's transferWriter.FlushHeaders), before any byte of the body
// goes out. A refusal (live's, or the bound's) fails that Read and every
// later one, this body's and every later attempt's, so no attempt sends
// any of the body from then on. That Read
// runs on net/http's own goroutine (HTTP/1.1: persistConn.writeLoop;
// HTTP/2: the stream's writer), which no recoverPanic covers: a panic in
// live is recovered there and logged (logPanic), and refuses as
// errVoiceCheckPanicked (ask). net/http hands that Read's error back as
// the request's, inside its url.Error (HTTP/1.1: persistConn.writeLoop
// takes it out of requestBodyReadError; HTTP/2: the stream is aborted with
// it), unless the request was canceled meanwhile, which wins; the refusal
// is kept on the check too, for transcribeVoice to return as it is either
// way (refusal). A server that answers before it reads the body (a 401,
// say) can have its answer returned instead, with no error (when that
// answer reaches the transport before the Read's error does), and
// transcribeVoice then returns that status, not the refusal: no byte of
// the refused attempt's body was sent either way, and the voice handler
// asks the check again once the transcription is back, on the update's
// goroutine (recoverPanic), which finds a note a clear or a deletion took
// gone. It is no io.WriterTo, so the transport reads it through Read alone.
type liveBody struct {
	audio *bytes.Reader
	check *speechCheck
	asked bool // this body's first Read came: its attempt counted and the check asked, or, past the bound, refused (attempt); guarded by check.mu
}

// Read counts its attempt and asks the check on the first call (attempt),
// unless it refused already (an earlier attempt's); once it passed, it reads
// audio.
func (r *liveBody) Read(p []byte) (int, error) {
	c := r.check
	c.mu.Lock()
	defer c.mu.Unlock()
	if !r.asked && c.refused == nil {
		r.asked, c.refused = true, c.attempt()
	}
	if c.refused != nil {
		return 0, c.refused
	}
	return r.audio.Read(p)
}

// attempt is an attempt's first Read of its body: the attempt is counted,
// and the check asked for it (ask); one past speechAttempts is refused
// instead, with errSpeechResentTooOften, and live is not asked. The caller
// holds c.mu.
func (c *speechCheck) attempt() error {
	if c.attempts == speechAttempts {
		return errSpeechResentTooOften
	}
	c.attempts++
	return c.ask()
}

// ask asks live, on the transport's goroutine: a panic in it is recovered,
// logged as recoverPanic logs one ("voice note check"), and refuses as
// errVoiceCheckPanicked, so the process, and every other bot in it, goes
// on. The caller holds c.mu (liveBody.Read, through attempt), which Read's
// deferred Unlock releases.
func (c *speechCheck) ask() (err error) {
	defer func() {
		if p := recover(); p != nil { // the panic boundary, with the note refused
			c.b.logPanic("voice note check", p)
			err = errVoiceCheckPanicked
		}
	}()
	return c.live()
}

// refusal is the refusal on an attempt's body's first Read, live's or the
// bound's (errSpeechResentTooOften), nil when none was refused or none was
// read (the request failed before sending a body).
func (c *speechCheck) refusal() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.refused
}
