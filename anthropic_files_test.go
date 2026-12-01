package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An upload is named tg-<install>-<bot>-<chat>-<message>: the install's
// marker first (R-g), then what was there before it.
// J4: tg-<install>-<bot>-<chat>-<message>-<nonce>.<ext>, the prefix
// tg-<install>-<bot>- as before (uploadPrefix).
func TestFormatUploadFilename(t *testing.T) {
	cases := []struct {
		install     string
		botID       uint
		chatID      int64
		tgMessageID int
		nonce       string
		ext         string
		want        string
	}{
		{"9f86d081884c7d65", 1, 12345, 42, "0123456789abcdef", "jpg", "tg-9f86d081884c7d65-1-12345-42-0123456789abcdef.jpg"},
		{"9f86d081884c7d65", 7, -1001234567890, 1, "ffffffffffffffff", "png", "tg-9f86d081884c7d65-7--1001234567890-1-ffffffffffffffff.png"},
		{"0000000000000000", 0, 0, 0, "0000000000000000", "webp", "tg-0000000000000000-0-0-0-0000000000000000.webp"},
	}
	for _, tc := range cases {
		got := formatUploadFilename(tc.install, tc.botID, tc.chatID, tc.tgMessageID, tc.nonce, tc.ext)
		assert.Equal(t, tc.want, got)
		assert.True(t, strings.HasPrefix(got, uploadPrefix(tc.install, tc.botID)), "the prefix stays")
		chat, ok := uploadChat(got, uploadPrefix(tc.install, tc.botID))
		assert.True(t, ok)
		assert.Equal(t, tc.chatID, chat)
	}
	a, err := newUploadNonce()
	require.NoError(t, err)
	b, err := newUploadNonce()
	require.NoError(t, err)
	assert.True(t, isUploadNonce(a), a)
	assert.True(t, isUploadNonce(b), b)
	assert.NotEqual(t, a, b, "a nonce of its own for each upload")
}

// The 404 the self-heal reads is the Anthropic API's error JSON (its docs'
// "Error shapes"): only a not_found_error whose message names a file heals,
// the request's own first, a whole ID, whatever the sentence (J2, blind
// H-B1 r4 #4); an ID anywhere else in the body, another type, or a body
// that is not that JSON names none.
func TestParseMissingFileIDFromBody(t *testing.T) {
	notFound := func(message string) string {
		return `{"type":"error","error":{"type":"not_found_error","message":` + jsonString(message) + `},"request_id":"req_011CQFYcrRp7mCHLDsAYT8Qt"}`
	}
	cases := []struct {
		name      string
		body      string
		requested []string
		want      string
	}{
		{
			name:      "the docs' file-not-found body, a file of the request's",
			body:      "{\"type\":\"error\",\"error\":{\"type\":\"not_found_error\",\"message\":\"File `file_011CNha8iCJcU1wXNR6q4V8w` not found.\"},\"request_id\":\"req_011CQFYcrRp7mCHLDsAYT8Qt\"}",
			requested: []string{"file_other", "file_011CNha8iCJcU1wXNR6q4V8w"},
			want:      "file_011CNha8iCJcU1wXNR6q4V8w",
		},
		{
			name:      "any sentence naming a file of the request's",
			body:      notFound("no such file: 'file_abc' (expired)"),
			requested: []string{"file_abc"},
			want:      "file_abc",
		},
		{
			name:      "a whole ID only: a file whose ID starts another's is not it",
			body:      notFound("File not found: file_abcd"),
			requested: []string{"file_abc", "file_abcd"},
			want:      "file_abcd",
		},
		{
			name: "the docs' form naming a file the request does not hold",
			body: notFound("File `file_elsewhere` not found."),
			want: "file_elsewhere",
		},
		{
			name: "today's form naming a file the request does not hold",
			body: notFound("File not found: file_011CNha8iCJcU1wXNR6q4V8w"),
			want: "file_011CNha8iCJcU1wXNR6q4V8w",
		},
		{
			name: "trailing punctuation after the id is excluded",
			body: notFound("something File not found: file_abc123! more text"),
			want: "file_abc123",
		},
		{
			name: "a message without either sentence or a file of the request's",
			body: notFound("Model not found: claude-foo"),
			want: "",
		},
		{
			name: "id at the very end of the message",
			body: notFound("File not found: file_xyz789"),
			want: "file_xyz789",
		},
		{
			name:      "another error type naming the file",
			body:      `{"type":"error","error":{"type":"invalid_request_error","message":"File not found: file_abc"}}`,
			requested: []string{"file_abc"},
			want:      "",
		},
		{
			name:      "the file named outside error.message",
			body:      `{"type":"error","error":{"type":"not_found_error","message":"Not found."},"echo":"File not found: file_abc"}`,
			requested: []string{"file_abc"},
			want:      "",
		},
		{
			name:      "a body that is not JSON",
			body:      "File not found: file_abc",
			requested: []string{"file_abc"},
			want:      "",
		},
		{
			name: "empty body",
			body: "",
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, parseMissingFileIDFromBody(tc.body, tc.requested))
		})
	}
}

func TestMarkFilesPendingCleanup(t *testing.T) {
	b, _ := setupBotForTest(t, 123)
	chatID := int64(555)

	row1 := Message{
		BotID:        b.botID,
		ChatID:       chatID,
		UserID:       777,
		Username:     "u",
		UserRole:     "user",
		Text:         "look at these",
		Timestamp:    time.Now(),
		IsUser:       true,
		ImageFileIDs: []string{"file_a", "file_x"},
	}
	assert.NoError(t, b.db.Create(&row1).Error)

	row2 := Message{
		BotID:        b.botID,
		ChatID:       chatID,
		UserID:       777,
		Username:     "u",
		UserRole:     "user",
		Text:         "screenshot",
		Timestamp:    time.Now(),
		IsUser:       true,
		ImageFileIDs: []string{"file_a", "file_b"},
	}
	assert.NoError(t, b.db.Create(&row2).Error)

	row3 := Message{
		BotID:        b.botID,
		ChatID:       chatID,
		UserID:       777,
		Username:     "u",
		UserRole:     "user",
		Text:         "another",
		Timestamp:    time.Now(),
		IsUser:       true,
		ImageFileIDs: []string{"file_x", "file_y"},
	}
	assert.NoError(t, b.db.Create(&row3).Error)

	row4 := Message{
		BotID:        b.botID,
		ChatID:       999,
		UserID:       777,
		Username:     "u",
		UserRole:     "user",
		Text:         "other chat",
		Timestamp:    time.Now(),
		IsUser:       true,
		ImageFileIDs: []string{"file_a"},
	}
	assert.NoError(t, b.db.Create(&row4).Error)

	// The same chat ID through a Business connection is another conversation.
	row5 := Message{BotID: b.botID, ChatID: chatID, BusinessConnectionID: "conn-A1", UserID: 777, IsUser: true,
		Text: "business chat", Timestamp: time.Now(), ImageFileIDs: []string{"file_a"}}
	assert.NoError(t, b.db.Create(&row5).Error)

	updated, err := b.markFilesPendingCleanup(t.Context(), chatKey(chatID), []string{"file_a", "file_b"})
	assert.NoError(t, err)
	assert.Equal(t, 2, updated, "rows 1 and 2 should have been updated")

	var r1 Message
	assert.NoError(t, b.db.First(&r1, row1.ID).Error)
	assert.Equal(t, []string{"file_x"}, r1.ImageFileIDs)
	assert.Nil(t, r1.FilesCleanedAt)

	var r2 Message
	assert.NoError(t, b.db.First(&r2, row2.ID).Error)
	assert.Empty(t, r2.ImageFileIDs)
	assert.NotNil(t, r2.FilesCleanedAt)

	var r3 Message
	assert.NoError(t, b.db.First(&r3, row3.ID).Error)
	assert.Equal(t, []string{"file_x", "file_y"}, r3.ImageFileIDs)
	assert.Nil(t, r3.FilesCleanedAt)

	var r4 Message
	assert.NoError(t, b.db.First(&r4, row4.ID).Error)
	assert.Equal(t, []string{"file_a"}, r4.ImageFileIDs)
	assert.Nil(t, r4.FilesCleanedAt)

	var r5 Message
	assert.NoError(t, b.db.First(&r5, row5.ID).Error)
	assert.Equal(t, []string{"file_a"}, r5.ImageFileIDs, "another conversation's row is left alone")
}

// Ruling R-h: an upload expires a day after the retention sweep would take
// the message holding it, as a backstop for an upload no row records and
// the reconcile cannot take (one named before installs had a marker, or in
// a workspace the bot's key no longer reaches). Only while retention_days
// is 1 to 89: the Files API's expiry is 90 days at most, and an upload
// expiring before its message is swept would leave the conversation it is
// in without the image.
func TestUploads_ExpireADayAfterRetention(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var mu sync.Mutex
	var expires []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseMultipartForm(1<<20))
		mu.Lock()
		expires = append(expires, r.FormValue("expires_in_seconds"))
		_, sent := r.MultipartForm.Value["expires_in_seconds"]
		if !sent {
			expires[len(expires)-1] = "<none>"
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"file_x","type":"file","filename":"x.jpg","mime_type":"image/jpeg","size_bytes":4,"created_at":"2026-11-18T00:00:00Z"}`))
	}))
	t.Cleanup(srv.Close)
	b, _ := setupBotForTest(t, 123)
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
	days := func(n int) *int { return &n }
	cases := []struct {
		retention *int
		want      string
	}{
		{nil, "<none>"}, // the default, 90 days
		{days(0), "<none>"},
		{days(1), "172800"},
		{days(30), "2678400"},
		{days(89), "7776000"}, // 90 days, the Files API's most
		{days(90), "<none>"},
		{days(3650), "<none>"},
	}
	for _, c := range cases {
		b.config.RetentionDays = c.retention
		_, err := b.uploadImageToAnthropic(context.Background(), []byte("jpeg"), "x.jpg", "image/jpeg")
		require.NoError(t, err)
	}
	want := make([]string, 0, len(cases))
	for _, c := range cases {
		want = append(want, c.want)
	}
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, want, expires)
}
