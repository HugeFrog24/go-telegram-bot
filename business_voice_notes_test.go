package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The texts HC2-66 gives a customer's voice note in a Business chat: one
// with business.voice_notes off, and one over the cap with it on.
const (
	customerVoiceOff     = "I can't listen to voice messages here. Please type your message."
	customerVoiceTooLong = "That voice message is too long for me. Please keep it under 2 minutes, or type your message."
)

// voiceNoteBot is a bot whose model answers once with "Table booked.", whose
// Telegram downloads, speech to text (transcript) and text to speech all
// succeed, with business.voice_notes as on says. It returns how many of
// the note's downloads were asked for (getFile) and how many requests went
// to ElevenLabs' speech to text.
func voiceNoteBot(t *testing.T, on bool) (b *Bot, stub *anthropicStub, tg telegramRecord, fetched, heard *atomic.Int32) {
	t.Helper()
	stub = newAnthropicStub(t, answerStream("Table booked."))
	b, tg = historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	// The key as a config file sets it (its field is read as JSON is).
	require.NoError(t, json.Unmarshal([]byte(`{"voice_notes":`+strconv.FormatBool(on)+`}`), b.config.Business))
	mock := b.tgBot.(*MockTelegramClient)
	(&voiceStubs{text: transcript}).install(t, b, mock)
	heard, fetched = new(atomic.Int32), new(atomic.Int32)
	stt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heard.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"text":`+jsonString(transcript)+`}`)
	}))
	t.Cleanup(stt.Close)
	tts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "ID3-audio")
	}))
	t.Cleanup(tts.Close)
	b.sttURL, b.ttsURL = stt.URL, tts.URL+"/"
	inner := mock.GetFileFunc
	mock.GetFileFunc = func(ctx context.Context, p *bot.GetFileParams) (*models.File, error) {
		fetched.Add(1)
		return inner(ctx, p)
	}
	return b, stub, tg, fetched, heard
}

// customerVoiceNote is a voice note from the customer in the shop's Business
// chat, of the length and size its sender states.
func customerVoiceNote(id, seconds int, size int64) *models.Update {
	return &models.Update{BusinessMessage: &models.Message{ID: id,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, BusinessConnectionID: "bc1",
		Voice: &models.Voice{FileID: "voice-file", Duration: seconds, FileSize: size}}}
}

// HC2-66: with business.voice_notes on, a customer's voice note is
// transcribed and answered through the connection, spoken, as an admin's
// note is in their own chat with the bot; one at the cap (2 minutes, 1 MiB
// as its sender states them) is too.
func TestBusiness_ACustomersVoiceNoteIsAnsweredWhenVoiceNotesAreOn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, note := range map[string]*models.Update{
		"no length or size stated":  customerVoiceNote(5, 0, 0),
		"at the cap (2 min, 1 MiB)": customerVoiceNote(5, 120, businessVoiceMaxBytes),
	} {
		t.Run(name, func(t *testing.T) {
			b, stub, tg, fetched, heard := voiceNoteBot(t, true)
			var spoken atomic.Int32
			b.tgBot.(*MockTelegramClient).SendAudioFunc = func(_ context.Context, p *bot.SendAudioParams) (*models.Message, error) {
				assert.Equal(t, "bc1", p.BusinessConnectionID, "through the connection")
				return &models.Message{ID: 900 + int(spoken.Add(1))}, nil
			}

			b.handleUpdate(context.Background(), nil, note)
			waitAllIdle(t, b)

			assert.Equal(t, int32(1), fetched.Load(), "its audio is downloaded")
			assert.Equal(t, int32(1), heard.Load(), "and transcribed")
			require.Len(t, stub.requestBetas(), 1, "the transcript is answered")
			assert.True(t, requestHas(t, stub, 0, transcript))
			assert.Equal(t, int32(1), spoken.Load(), "spoken")
			assert.Empty(t, sentTexts(tg.sent), "no text: the answer went out as audio")
			assert.Equal(t, []string{transcript, "Table booked."}, memoryIn(b, shopChat))
		})
	}
}

// HC2-66: with business.voice_notes on, a customer's note longer than the
// bot takes in a Business chat gets a short notice and nothing else: its
// sender's stated length over 2 minutes, or its stated size over 1 MiB, and
// its audio is not even downloaded; a note that states neither but whose
// download runs past 1 MiB (a sender's client can state any length) is cut
// off there, and none of it goes to ElevenLabs. No turn starts for any.
func TestBusiness_AVoiceNoteOverTheCapGetsANoticeAndNoTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, tc := range map[string]struct {
		note     *models.Update
		big      bool // its download runs past the cap
		download int32
	}{
		"its stated length":  {note: customerVoiceNote(5, 121, 0)},
		"its stated size":    {note: customerVoiceNote(5, 30, businessVoiceMaxBytes+1)},
		"its download":       {note: customerVoiceNote(5, 30, 0), big: true, download: 1},
		"a short length too": {note: customerVoiceNote(5, 1, 0), big: true, download: 1},
	} {
		t.Run(name, func(t *testing.T) {
			b, stub, tg, fetched, heard := voiceNoteBot(t, true)
			if tc.big {
				files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = io.WriteString(w, "OggS"+strings.Repeat("x", businessVoiceMaxBytes))
				}))
				t.Cleanup(files.Close)
				b.tgBot.(*MockTelegramClient).FileDownloadLinkFunc = func(*models.File) string { return files.URL }
			}

			b.handleUpdate(context.Background(), nil, tc.note)
			waitAllIdle(t, b)

			assert.Equal(t, tc.download, fetched.Load(), "downloaded only when nothing it states is over the cap")
			assert.Zero(t, heard.Load(), "nothing of it goes to ElevenLabs")
			assert.Empty(t, stub.requestBetas(), "no turn")
			assert.Equal(t, []string{customerVoiceTooLong}, sentTexts(tg.sent))
			assert.Empty(t, memoryIn(b, shopChat), "the note stays aside")
		})
	}
}

// HC2-66: with business.voice_notes off (its default), a customer's voice
// note is refused in words that fit a customer, whatever the scopes of the
// user role: in a Business chat the key alone decides.
func TestBusiness_AVoiceNoteIsRefusedWhileVoiceNotesAreOff(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, tg, fetched, heard := voiceNoteBot(t, false)
	grantUserScope(t, b, ScopeTTSUse) // which opens no Business chat

	b.handleUpdate(context.Background(), nil, customerVoiceNote(5, 3, 0))
	waitAllIdle(t, b)

	assert.Zero(t, fetched.Load())
	assert.Zero(t, heard.Load())
	assert.Empty(t, stub.requestBetas())
	assert.Equal(t, []string{customerVoiceOff}, sentTexts(tg.sent))
}

// R2-2 (the controller's R-C2; the blind review's P7 inverted, red at
// 72efa3e): with no elevenlabs_api_key at all (business.voice_notes then
// off: on, the config does not load), a customer's voice note in a Business
// chat still gets the customer's refusal, business.voice_notes deciding
// before the key, where 72efa3e told them "I don't understand voice
// messages.". Outside a Business chat the key is checked first as before: a
// user without the tts:use scope is told the bot understands no voice note
// (a pin).
func TestVoice_WithNoElevenLabsKeyBusinessVoiceNotesDecidesFirst(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("a customer's note in a Business chat", func(t *testing.T) {
		b, stub, tg, fetched, heard := voiceNoteBot(t, false)
		b.config.ElevenLabsAPIKey = ""
		b.handleUpdate(context.Background(), nil, customerVoiceNote(5, 3, 0))
		waitAllIdle(t, b)
		assert.Zero(t, fetched.Load())
		assert.Zero(t, heard.Load())
		assert.Empty(t, stub.requestBetas())
		assert.Equal(t, []string{customerVoiceOff}, sentTexts(tg.sent))
	})
	t.Run("a user's note in their own chat", func(t *testing.T) {
		b, stub, tg, fetched, heard := voiceNoteBot(t, false)
		b.config.ElevenLabsAPIKey = ""
		member := createUserWithRole(t, b, 4242, "member4242", "user")
		b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: 7,
			Chat: models.Chat{ID: member.ID, Type: models.ChatTypePrivate}, From: member,
			Voice: &models.Voice{FileID: "voice-file", Duration: 3}}})
		waitAllIdle(t, b)
		assert.Zero(t, fetched.Load())
		assert.Zero(t, heard.Load())
		assert.Empty(t, stub.requestBetas())
		assert.Equal(t, []string{"I don't understand voice messages."}, sentTexts(tg.sent))
	})
}

// HC2-66: outside a Business chat nothing changes. A user without the
// tts:use scope is refused as before, in their own chat with the bot and in
// a group, and business.voice_notes opens neither; the cap is a Business
// chat's alone: an admin's note in their own chat, ten minutes long and 5
// MiB as stated, is transcribed and answered.
func TestVoice_OutsideABusinessChatTheScopeDecidesAndThereIsNoCap(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const refused = "You don't have permission to use voice features."
	t.Run("a user's note in their own chat", func(t *testing.T) {
		b, stub, tg, fetched, _ := voiceNoteBot(t, true)
		member := createUserWithRole(t, b, 4242, "member4242", "user")
		b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: 7,
			Chat: models.Chat{ID: member.ID, Type: models.ChatTypePrivate}, From: member,
			Voice: &models.Voice{FileID: "voice-file", Duration: 3}}})
		waitAllIdle(t, b)
		assert.Zero(t, fetched.Load())
		assert.Empty(t, stub.requestBetas())
		assert.Equal(t, []string{refused}, sentTexts(tg.sent))
	})
	t.Run("a user's note in a group", func(t *testing.T) {
		b, stub, tg, fetched, _ := voiceNoteBot(t, true)
		member := createUserWithRole(t, b, 4242, "member4242", "user")
		note := &models.Message{ID: 8, Chat: models.Chat{ID: groupChatID, Type: models.ChatTypeSupergroup}, From: member,
			Voice: &models.Voice{FileID: "voice-file", Duration: 3}}
		to := targetFor(note, "")
		userMsg, err := b.screenIncomingMessage(note, to) // the voice handler's intake
		require.NoError(t, err)
		b.handleVoiceMessage(context.Background(), note, userMsg, to, member.ID, member.Username, "", "", false, "en", 0)
		waitAllIdle(t, b)
		assert.Zero(t, fetched.Load())
		assert.Empty(t, stub.requestBetas())
		assert.Equal(t, []string{refused}, sentTexts(tg.sent))
	})
	t.Run("an admin's long note in their own chat", func(t *testing.T) {
		b, stub, tg, fetched, heard := voiceNoteBot(t, false)
		var spoken atomic.Int32
		b.tgBot.(*MockTelegramClient).SendAudioFunc = func(context.Context, *bot.SendAudioParams) (*models.Message, error) {
			return &models.Message{ID: 900 + int(spoken.Add(1))}, nil
		}
		note := voiceMessage(123, 40)
		note.Voice.Duration, note.Voice.FileSize = 600, 5<<20
		b.handleUpdate(context.Background(), nil, &models.Update{Message: note})
		waitAllIdle(t, b)
		assert.Equal(t, int32(1), fetched.Load())
		assert.Equal(t, int32(1), heard.Load())
		require.Len(t, stub.requestBetas(), 1, "answered")
		assert.Equal(t, int32(1), spoken.Load(), "spoken")
		assert.Empty(t, sentTexts(tg.sent))
	})
}

// HC2-66: business.voice_notes is read from a bot's config, off when
// omitted (and then not written), and on with no elevenlabs_api_key it is a
// load error.
func TestConfig_BusinessVoiceNotes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	dir := t.TempDir()
	write := func(name, business, key string) BotConfig {
		t.Helper()
		path := dir + "/" + name + ".json"
		require.NoError(t, os.WriteFile(path, []byte(`{"id":"`+name+`","telegram_token":"t-`+name+`","model":"m","active":true,`+
			`"messages_per_hour":1,"messages_per_day":1,"elevenlabs_api_key":"`+key+`","business":`+business+`}`), 0o600))
		cfg, err := loadConfig(path)
		require.NoError(t, err)
		require.NotNil(t, cfg.Business)
		return cfg
	}
	none := map[string]bool{}

	// What the config holds of the key, as written back.
	voiceNotes := func(cfg BotConfig) string {
		t.Helper()
		encoded, err := json.Marshal(cfg.Business)
		require.NoError(t, err)
		return string(encoded)
	}
	off := write("off", `{}`, "")
	assert.NotContains(t, voiceNotes(off), "voice_notes", "off by default, and omitted while off")
	assert.NoError(t, validateConfig(&off, none, none))

	on := write("on", `{"voice_notes":true}`, "el-key")
	assert.Contains(t, voiceNotes(on), `"voice_notes":true`)
	assert.NoError(t, validateConfig(&on, none, none))

	keyless := write("keyless", `{"voice_notes":true}`, "")
	err := validateConfig(&keyless, none, none)
	require.Error(t, err)
	assert.Equal(t, "'business.voice_notes' needs 'elevenlabs_api_key'", err.Error())
}
