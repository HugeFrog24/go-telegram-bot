package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// E6 (scoped H-B1 r2 F6, blind r2 #4): an upload made with an expiry
// stores it on its row (UploadsExpireAt); a request built from a row whose
// uploads have expired, or will within uploadExpiryMargin, sends it without
// its images, as a self-healed row is, and its file IDs leave the row and
// memory. Nothing is deleted: the Files API has dropped them, or will.

// expiringFiles is an Anthropic stand-in whose Files API no longer has any
// file named file_expired_*: a request naming one fails with the 404 the
// Files API gives for a file it no longer has; any other is answered with
// candleFarmStream.
type expiringFiles struct {
	mu     sync.Mutex
	bodies []string
}

var expiredFileID = regexp.MustCompile(`file_expired_[0-9]+`)

func (s *expiringFiles) serve(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.bodies = append(s.bodies, string(body))
		s.mu.Unlock()
		if gone := expiredFileID.FindString(string(body)); gone != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"not_found_error","message":"File not found: `+gone+`"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseFrames(candleFarmStream()))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func (s *expiringFiles) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.bodies...)
}

// storeAlbum puts a user's album of n photos into chat chatID's memory, its
// uploads named prefix_<i>, expiring at expires (nil: never).
func storeAlbum(t *testing.T, b *Bot, chatID int64, prefix string, n int, expires *time.Time) Message {
	t.Helper()
	b.getOrCreateChatMemory(chatKey(chatID))
	m := b.createMessage(chatKey(chatID), 555, "tester", "user", "my holiday", true)
	for i := range n {
		m.ImageFileIDs = append(m.ImageFileIDs, fmt.Sprintf("%s_%d", prefix, i))
		m.TelegramMessageIDs = append(m.TelegramMessageIDs, 100+i)
	}
	m.UploadsExpireAt = expires
	require.NoError(t, b.storeMessage(&m))
	joined, ok := b.joinConversation(m)
	require.True(t, ok)
	return joined
}

// captionedPhoto is photo message id in the owner's private chat, with
// caption.
func captionedPhoto(id int, caption string) *models.Update {
	return &models.Update{Message: &models.Message{ID: id, Chat: models.Chat{ID: ownerChat, Type: models.ChatTypePrivate}, From: owner,
		Caption: caption, Photo: []models.PhotoSize{{FileID: "p", Width: 1, Height: 1}}}}
}

// at is a pointer to b's clock's time in d.
func at(b *Bot, d time.Duration) *time.Time {
	t := wallUTC(b.clock.Now().Add(d))
	return &t
}

// An album whose uploads have expired (a raised retention_days, a D5 rejoin, sweeps
// skipped past a day) answers as any message does: its images are not
// sent, a note stands in for each, and nothing fails; its row and memory
// no longer name them.
func TestExpiry_AnExpiredAlbumAnswersNormally(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := &expiringFiles{}
	b, tg := historyTestBot(t, nil)
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL(stub.serve(t)), option.WithAPIKey("test"), option.WithMaxRetries(0))
	const chatID = int64(791)
	album := storeAlbum(t, b, chatID, "file_expired", 5, at(b, -time.Hour))
	storeUserText(t, b, chatID, "where was that?")

	b.respondToChat(textReq(chatID))

	requests := stub.requests()
	require.Len(t, requests, 1, "one request, which names no expired file")
	assert.NotContains(t, requests[0], "file_expired")
	assert.Equal(t, 5, strings.Count(requests[0], imageGoneText), "a note stands in for each image")
	texts := sentTexts(tg.sent)
	require.NotEmpty(t, texts)
	for _, text := range texts {
		assert.NotContains(t, text, "⚠️")
		assert.NotContains(t, text, "trouble")
	}
	var row Message
	require.NoError(t, b.db.First(&row, album.ID).Error)
	assert.Empty(t, row.ImageFileIDs, "its row no longer names them")
	assert.NotNil(t, row.FilesCleanedAt)
	for _, m := range b.getOrCreateChatMemory(chatKey(chatID)).Messages {
		assert.Empty(t, m.ImageFileIDs, "nor does memory")
	}
}

// An upload that will expire within uploadExpiryMargin is not sent either:
// it may expire before the request is read. One that expires later, and
// one with no expiry, are.
func TestExpiry_AnUploadWithinTheMarginIsNotSent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := &expiringFiles{}
	b, _ := historyTestBot(t, nil)
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL(stub.serve(t)), option.WithAPIKey("test"), option.WithMaxRetries(0))
	const chatID = int64(792)
	storeAlbum(t, b, chatID, "file_soon", 1, at(b, uploadExpiryMargin-time.Minute))
	storeAlbum(t, b, chatID, "file_later", 1, at(b, uploadExpiryMargin+time.Minute))
	storeAlbum(t, b, chatID, "file_never", 1, nil)
	storeUserText(t, b, chatID, "and these?")

	b.respondToChat(textReq(chatID))

	requests := stub.requests()
	require.Len(t, requests, 1)
	assert.NotContains(t, requests[0], "file_soon_0", "within the margin: not sent")
	assert.Contains(t, requests[0], "file_later_0")
	assert.Contains(t, requests[0], "file_never_0")
	assert.Equal(t, 1, strings.Count(requests[0], imageGoneText))
}

// An upload made with an expiry records it on its row, from the time the
// upload started: never later than the Files API's.
func TestExpiry_AnUploadRecordsItsExpiry(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		days   int
		expiry bool
		album  bool // an album's, written by the album's record write (albumOnto; scoped Task 6 F2a, SCA1)
	}{{30, true, false}, {89, true, false}, {90, false, false}, {0, false, false},
		{30, true, true}, {89, true, true}, {90, false, true}, {0, false, true}} {
		t.Run(fmt.Sprintf("%d album %v", c.days, c.album), func(t *testing.T) {
			files := &recordingFiles{}
			b, _ := photoFilesBot(t, files, func(context.Context, string) error { return nil })
			oneConnection(t, b) // an album's items are fetched side by side: one in-memory database for them all
			days := c.days
			b.config.RetentionDays = &days
			before := wallUTC(b.clock.Now())
			if c.album {
				for i, caption := range []string{"a receipt", ""} {
					u := captionedPhoto(9800+i, caption)
					u.Message.MediaGroupID = "g9800"
					b.handleUpdate(t.Context(), nil, u)
				}
				waitAlbumsDone(t, b)
			} else {
				b.handleUpdate(t.Context(), nil, captionedPhoto(9800, "a receipt"))
			}
			waitIdle(t, b, ownerChat)

			row := storedRow(t, b, ownerChat, "a receipt")
			require.NotEmpty(t, row.ImageFileIDs)
			if c.album {
				require.Len(t, row.ImageFileIDs, 2, "the album's row")
			}
			if !c.expiry {
				assert.Nil(t, row.UploadsExpireAt)
				return
			}
			require.NotNil(t, row.UploadsExpireAt)
			assert.WithinDuration(t, before.Add(time.Duration(days+1)*24*time.Hour), *row.UploadsExpireAt, time.Second)
		})
	}
}

// lateStrips are the clock skews under which the strip, which goes by the
// earlier of the host's clock and Telegram's time (earlierNow), runs late
// for uploads the Files API has dropped (scoped H-B1 r4 F1): a host clock a
// day behind, a Telegram time a day lagging, and an expiry stamped (by
// guardedNow) while the host clock ran two days ahead, the clock still
// there. stamped is how far past the Files API's true expiry the row's
// expiry was stamped.
var lateStrips = map[string]struct {
	stamped time.Duration
	skew    func(b *Bot)
}{
	"the host clock a day behind":            {0, func(b *Bot) { b.clock.(*MockClock).Jump(-day) }},
	"Telegram's time a day lagging":          {0, func(b *Bot) { noteDates(b, dateSamples, func() time.Time { return b.clock.Now().Add(-day) }) }},
	"stamped on a host clock two days ahead": {2 * day, func(b *Bot) { b.clock.(*MockClock).Jump(2 * day) }},
}

// J1 (scoped H-B1 r4 F1, TestRV4_ShowsALateStripFailsAnExpiredAlbumsTurn,
// inverted): under a clock skew the strip runs late, never early, and an
// album of five photos whose uploads the Files API dropped an hour ago is
// sent with them. The self-heal retries once for each distinct file the
// request names: each of its 404s takes one image out, and the turn
// answers as any turn does, a note standing in for each image.
func TestExpiry_ALateStripStillAnswersAnExpiredAlbum(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, c := range lateStrips {
		t.Run(name, func(t *testing.T) {
			stub := &expiringFiles{}
			b, tg := historyTestBot(t, nil)
			b.anthropicClient = anthropic.NewClient(option.WithBaseURL(stub.serve(t)), option.WithAPIKey("test"), option.WithMaxRetries(0))
			_ = captureErrors(t)
			_ = captureWarnings(t)
			_ = captureInfo(t)
			const chatID, photos = int64(7991), 5
			expired := wallUTC(b.clock.Now().Add(-time.Hour + c.stamped)) // the Files API dropped them an hour ago
			album := storeAlbum(t, b, chatID, "file_expired", photos, &expired)
			storeUserText(t, b, chatID, "where was that?")
			c.skew(b)

			b.respondToChat(textReq(chatID))

			requests := stub.requests()
			require.Equal(t, photos+1, len(requests), "sent with the expired images (the strip is late), healed once for each, then answered")
			assert.Contains(t, requests[0], "file_expired_0", "the strip ran late")
			assert.NotContains(t, requests[photos], "file_expired")
			assert.Equal(t, photos, strings.Count(requests[photos], imageGoneText), "a note stands in for each image")
			texts := sentTexts(tg.sent)
			require.NotEmpty(t, texts, "the turn answers")
			for _, text := range texts {
				assert.NotContains(t, text, "⚠️")
				assert.NotContains(t, text, "trouble")
			}
			var row Message
			require.NoError(t, b.db.First(&row, album.ID).Error)
			assert.Empty(t, row.ImageFileIDs, "its row no longer names them")
		})
	}
}

// J1: past the cap of the self-heal's retries (maxSelfHealRetries), the
// turn fails as before; the files it took out stay out, so the next turn
// heals the rest and answers.
func TestExpiry_PastTheSelfHealCapTheTurnFailsAndTheNextAnswers(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := &expiringFiles{}
	b, tg := historyTestBot(t, nil)
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL(stub.serve(t)), option.WithAPIKey("test"), option.WithMaxRetries(0))
	_ = captureErrors(t)
	_ = captureWarnings(t)
	_ = captureInfo(t)
	const chatID = int64(7992)
	photos := maxSelfHealRetries + 2
	expired := wallUTC(b.clock.Now().Add(-time.Hour))
	album := storeAlbum(t, b, chatID, "file_expired", photos, &expired)
	storeUserText(t, b, chatID, "where was that?")
	lateStrips["the host clock a day behind"].skew(b)

	b.respondToChat(textReq(chatID))

	require.Equal(t, maxSelfHealRetries+1, len(stub.requests()), "healed as often as the cap allows, then the turn fails")
	require.NotEmpty(t, sentTexts(tg.sent), "the user is told")
	var row Message
	require.NoError(t, b.db.First(&row, album.ID).Error)
	assert.Len(t, row.ImageFileIDs, photos-maxSelfHealRetries, "the files it took out stay out")

	sent := len(sentTexts(tg.sent))
	storeUserText(t, b, chatID, "are you there?")
	b.respondToChat(textReq(chatID))

	requests := stub.requests()
	require.Equal(t, maxSelfHealRetries+1+photos-maxSelfHealRetries+1, len(requests), "the next turn heals the rest and answers")
	assert.NotContains(t, requests[len(requests)-1], "file_expired")
	later := sentTexts(tg.sent)[sent:]
	require.NotEmpty(t, later)
	for _, text := range later {
		assert.NotContains(t, text, "⚠️")
		assert.NotContains(t, text, "trouble")
	}
	require.NoError(t, b.db.First(&row, album.ID).Error)
	assert.Empty(t, row.ImageFileIDs)
}

// K5 (scoped H-B1 r5 F2: J1's cap pinned at 20): a conversation holding 45
// expired files, the strip late by a host clock a day behind, recovers turn
// by turn: each failed turn heals 20 files (21 requests) and tells the
// user, and the third heals the last 5 and answers (6 requests).
func TestExpiry_FortyFiveExpiredFilesRecoverInThreeTurns(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := &expiringFiles{}
	b, tg := historyTestBot(t, nil)
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL(stub.serve(t)), option.WithAPIKey("test"), option.WithMaxRetries(0))
	_ = captureErrors(t)
	_ = captureWarnings(t)
	_ = captureInfo(t)
	const chatID = int64(7993)
	expired := wallUTC(b.clock.Now().Add(-time.Hour))
	album := storeAlbum(t, b, chatID, "file_expired", 45, &expired)
	storeUserText(t, b, chatID, "where was that?")
	lateStrips["the host clock a day behind"].skew(b)

	var perTurn []int
	sent := 0
	for turn := range 3 {
		before := len(stub.requests())
		if turn > 0 {
			storeUserText(t, b, chatID, fmt.Sprintf("hello again %d", turn))
		}
		sent = len(sentTexts(tg.sent))
		b.respondToChat(textReq(chatID))
		perTurn = append(perTurn, len(stub.requests())-before)
	}

	assert.Equal(t, []int{21, 21, 6}, perTurn, "20 heals a turn at most, then the turn fails; the third answers")
	last := stub.requests()[len(stub.requests())-1]
	assert.NotContains(t, last, "file_expired")
	answer := sentTexts(tg.sent)[sent:]
	require.NotEmpty(t, answer, "the third turn answers")
	for _, text := range answer {
		assert.NotContains(t, text, "⚠️")
		assert.NotContains(t, text, "trouble")
	}
	var row Message
	require.NoError(t, b.db.First(&row, album.ID).Error)
	assert.Empty(t, row.ImageFileIDs)
}
