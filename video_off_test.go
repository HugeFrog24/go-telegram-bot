package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/require"
)

// videoOffCalls counts the Telegram calls a test bot makes, by method.
type videoOffCalls struct {
	mu    sync.Mutex
	calls map[string]int
}

func (c *videoOffCalls) count(method string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls[method]++
}

// snapshot is the counts so far, as one line.
func (c *videoOffCalls) snapshot() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	raw, _ := json.Marshal(c.calls)
	return string(raw)
}

// countTelegram makes tg count every call the bot makes of it, besides
// what it does already.
func countTelegram(tg *MockTelegramClient) *videoOffCalls {
	c := &videoOffCalls{calls: map[string]int{}}
	send, action, get, link, conn := tg.SendMessageFunc, tg.SendChatActionFunc, tg.GetFileFunc, tg.FileDownloadLinkFunc, tg.GetBusinessConnectionFunc
	tg.SendMessageFunc = func(ctx context.Context, p *bot.SendMessageParams) (*models.Message, error) {
		c.count("sendMessage")
		return send(ctx, p)
	}
	tg.SendChatActionFunc = func(ctx context.Context, p *bot.SendChatActionParams) (bool, error) {
		c.count("sendChatAction")
		return action(ctx, p)
	}
	tg.GetFileFunc = func(ctx context.Context, p *bot.GetFileParams) (*models.File, error) {
		c.count("getFile")
		if get != nil {
			return get(ctx, p)
		}
		return &models.File{}, nil
	}
	tg.FileDownloadLinkFunc = func(f *models.File) string {
		c.count("fileDownloadLink")
		if link != nil {
			return link(f)
		}
		return ""
	}
	tg.GetBusinessConnectionFunc = func(ctx context.Context, p *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		c.count("getBusinessConnection")
		return conn(ctx, p)
	}
	return c
}

// videoOffUpdates are the videos a bot with video off is sent: a video, a
// GIF (an animation, its document too), a round video and a video file in
// the owner's private chat, and a video, one over 20 MB and a video
// sticker in the customer's Business chat, each with a caption where
// Telegram allows one.
func videoOffUpdates() []*models.Update {
	private := func(m models.Message) *models.Update {
		m.Chat, m.From = models.Chat{ID: ownerChat, Type: models.ChatTypePrivate}, owner
		return &models.Update{Message: &m}
	}
	shop := func(m models.Message) *models.Update {
		m.Chat, m.From, m.BusinessConnectionID = models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, customer, "bc1"
		return &models.Update{BusinessMessage: &m}
	}
	return []*models.Update{
		private(models.Message{ID: 50, Caption: "my clip", Video: &models.Video{FileID: "v50", Width: 320, Height: 240, Duration: 5, FileSize: 1000}}),
		private(models.Message{ID: 51, Caption: "a gif", Animation: &models.Animation{FileID: "a51", Duration: 2, FileSize: 500},
			Document: &models.Document{FileID: "a51", MimeType: "video/mp4", FileSize: 500}}),
		private(models.Message{ID: 52, VideoNote: &models.VideoNote{FileID: "n52", Length: 240, Duration: 3, FileSize: 400}}),
		private(models.Message{ID: 53, Caption: "a file", Document: &models.Document{FileID: "d53", MimeType: "video/mp4", FileSize: 700}}),
		shop(models.Message{ID: 54, Caption: "the shop's clip", Video: &models.Video{FileID: "v54", Duration: 7, FileSize: 900}}),
		shop(models.Message{ID: 55, Caption: "a big one", Video: &models.Video{FileID: "v55", Duration: 133, FileSize: 25 << 20}}),
		shop(models.Message{ID: 56, Sticker: &models.Sticker{FileID: "s56", IsVideo: true, Emoji: "🙂"}}),
	}
}

// videoOffRun sends a bot with video off videoOffUpdates, then a text in
// each chat, and prints what it stored and did: every row (its columns but
// ids and times), the Telegram calls after each video, and the messages of
// each request the model was asked.
func videoOffRun(t *testing.T) string {
	t.Helper()
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	require.False(t, b.videoOn())
	calls := countTelegram(b.tgBot.(*MockTelegramClient))
	var out strings.Builder
	for _, u := range videoOffUpdates() {
		b.handleUpdate(context.Background(), nil, u)
		waitAllIdle(t, b)
		fmt.Fprintf(&out, "calls after a video: %s\n", calls.snapshot())
	}
	b.handleUpdate(context.Background(), nil, directText(57, owner, "hello"))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 58, customer, "hello from the shop"))
	waitAllIdle(t, b)
	fmt.Fprintf(&out, "calls after the texts: %s\n", calls.snapshot())

	var rows []map[string]any
	require.NoError(t, b.db.Raw(`SELECT bot_id, chat_id, COALESCE(business_connection_id, 'NULL') AS business_connection_id, user_id,
		username, user_role, text, is_user, sticker_file_id, sticker_png_file, sticker_emoji, answered_on IS NOT NULL AS answered,
		COALESCE(image_file_ids, 'NULL') AS image_file_ids, COALESCE(image_labels, 'NULL') AS image_labels,
		COALESCE(media_notes, 'NULL') AS media_notes, files_cleaned_at IS NOT NULL AS files_cleaned,
		uploads_expire_at IS NOT NULL AS uploads_expire, telegram_message_id, COALESCE(telegram_message_ids, 'NULL') AS telegram_message_ids,
		answers_telegram_id, thread_id, stood_down_by, hand_reply, aside, possibly_delivered, deleted_at IS NOT NULL AS deleted
		FROM messages ORDER BY id`).Scan(&rows).Error)
	for _, r := range rows {
		raw, err := json.Marshal(r)
		require.NoError(t, err)
		fmt.Fprintf(&out, "row: %s\n", raw)
	}
	for i := range stub.requestBetas() {
		var req struct {
			Messages json.RawMessage `json:"messages"`
		}
		require.NoError(t, json.Unmarshal(stub.body(t, i), &req))
		fmt.Fprintf(&out, "request %d messages: %s\n", i, req.Messages)
	}
	return out.String()
}

// V1, the plan's TestHandleUpdate_VideoOffUnchanged ("off means
// unchanged"): with video off, each kind of video stores the row it stored
// at a40a5e6 (aside, its caption lost, nothing of its media), makes the
// Telegram calls it made then (none but the Business connection's lookup)
// and starts no turn; the texts after them are answered from the same
// requests. The golden is what this test printed at a40a5e6, unedited:
// never regenerate it from a later build. (VIDEOOFF_PRINT=1 prints it.)
func TestHandleUpdate_VideoOffUnchanged(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	got := videoOffRun(t)
	if os.Getenv("VIDEOOFF_PRINT") != "" {
		t.Logf("GOLDEN-BEGIN\n%sGOLDEN-END", got)
	}
	require.Equal(t, videoOffGolden, got)
}

const videoOffGolden = `calls after a video: {}
calls after a video: {}
calls after a video: {}
calls after a video: {}
calls after a video: {"getBusinessConnection":1}
calls after a video: {"getBusinessConnection":1}
calls after a video: {"getBusinessConnection":1,"sendChatAction":1,"sendMessage":1}
calls after the texts: {"getBusinessConnection":1,"sendChatAction":3,"sendMessage":3}
row: {"answered":0,"answers_telegram_id":0,"aside":1,"bot_id":1,"business_connection_id":"","chat_id":123,"deleted":0,"files_cleaned":0,"hand_reply":0,"image_file_ids":"NULL","image_labels":"NULL","is_user":1,"media_notes":"NULL","possibly_delivered":0,"sticker_emoji":"","sticker_file_id":"","sticker_png_file":"","stood_down_by":0,"telegram_message_id":50,"telegram_message_ids":"NULL","text":"","thread_id":0,"uploads_expire":0,"user_id":123,"user_role":"user","username":"owner"}
row: {"answered":0,"answers_telegram_id":0,"aside":1,"bot_id":1,"business_connection_id":"","chat_id":123,"deleted":0,"files_cleaned":0,"hand_reply":0,"image_file_ids":"NULL","image_labels":"NULL","is_user":1,"media_notes":"NULL","possibly_delivered":0,"sticker_emoji":"","sticker_file_id":"","sticker_png_file":"","stood_down_by":0,"telegram_message_id":51,"telegram_message_ids":"NULL","text":"","thread_id":0,"uploads_expire":0,"user_id":123,"user_role":"user","username":"owner"}
row: {"answered":0,"answers_telegram_id":0,"aside":1,"bot_id":1,"business_connection_id":"","chat_id":123,"deleted":0,"files_cleaned":0,"hand_reply":0,"image_file_ids":"NULL","image_labels":"NULL","is_user":1,"media_notes":"NULL","possibly_delivered":0,"sticker_emoji":"","sticker_file_id":"","sticker_png_file":"","stood_down_by":0,"telegram_message_id":52,"telegram_message_ids":"NULL","text":"","thread_id":0,"uploads_expire":0,"user_id":123,"user_role":"user","username":"owner"}
row: {"answered":0,"answers_telegram_id":0,"aside":1,"bot_id":1,"business_connection_id":"","chat_id":123,"deleted":0,"files_cleaned":0,"hand_reply":0,"image_file_ids":"NULL","image_labels":"NULL","is_user":1,"media_notes":"NULL","possibly_delivered":0,"sticker_emoji":"","sticker_file_id":"","sticker_png_file":"","stood_down_by":0,"telegram_message_id":53,"telegram_message_ids":"NULL","text":"","thread_id":0,"uploads_expire":0,"user_id":123,"user_role":"user","username":"owner"}
row: {"answered":0,"answers_telegram_id":0,"aside":1,"bot_id":1,"business_connection_id":"bc1","chat_id":8001,"deleted":0,"files_cleaned":0,"hand_reply":0,"image_file_ids":"NULL","image_labels":"NULL","is_user":1,"media_notes":"NULL","possibly_delivered":0,"sticker_emoji":"","sticker_file_id":"","sticker_png_file":"","stood_down_by":0,"telegram_message_id":54,"telegram_message_ids":"NULL","text":"","thread_id":0,"uploads_expire":0,"user_id":8001,"user_role":"user","username":"customer"}
row: {"answered":0,"answers_telegram_id":0,"aside":1,"bot_id":1,"business_connection_id":"bc1","chat_id":8001,"deleted":0,"files_cleaned":0,"hand_reply":0,"image_file_ids":"NULL","image_labels":"NULL","is_user":1,"media_notes":"NULL","possibly_delivered":0,"sticker_emoji":"","sticker_file_id":"","sticker_png_file":"","stood_down_by":0,"telegram_message_id":55,"telegram_message_ids":"NULL","text":"","thread_id":0,"uploads_expire":0,"user_id":8001,"user_role":"user","username":"customer"}
row: {"answered":1,"answers_telegram_id":0,"aside":0,"bot_id":1,"business_connection_id":"bc1","chat_id":8001,"deleted":0,"files_cleaned":0,"hand_reply":0,"image_file_ids":"NULL","image_labels":"NULL","is_user":1,"media_notes":"NULL","possibly_delivered":0,"sticker_emoji":"🙂","sticker_file_id":"s56","sticker_png_file":"","stood_down_by":0,"telegram_message_id":56,"telegram_message_ids":"NULL","text":"Sent a sticker: 🙂","thread_id":0,"uploads_expire":0,"user_id":8001,"user_role":"user","username":"customer"}
row: {"answered":0,"answers_telegram_id":56,"aside":0,"bot_id":1,"business_connection_id":"bc1","chat_id":8001,"deleted":0,"files_cleaned":0,"hand_reply":0,"image_file_ids":"NULL","image_labels":"NULL","is_user":0,"media_notes":"NULL","possibly_delivered":0,"sticker_emoji":"","sticker_file_id":"","sticker_png_file":"","stood_down_by":0,"telegram_message_id":0,"telegram_message_ids":"NULL","text":"Open the Farm tab.","thread_id":0,"uploads_expire":0,"user_id":0,"user_role":"assistant","username":"AI Assistant"}
row: {"answered":1,"answers_telegram_id":0,"aside":0,"bot_id":1,"business_connection_id":"","chat_id":123,"deleted":0,"files_cleaned":0,"hand_reply":0,"image_file_ids":"NULL","image_labels":"NULL","is_user":1,"media_notes":"NULL","possibly_delivered":0,"sticker_emoji":"","sticker_file_id":"","sticker_png_file":"","stood_down_by":0,"telegram_message_id":57,"telegram_message_ids":"NULL","text":"hello","thread_id":0,"uploads_expire":0,"user_id":123,"user_role":"user","username":"owner"}
row: {"answered":0,"answers_telegram_id":57,"aside":0,"bot_id":1,"business_connection_id":"","chat_id":123,"deleted":0,"files_cleaned":0,"hand_reply":0,"image_file_ids":"NULL","image_labels":"NULL","is_user":0,"media_notes":"NULL","possibly_delivered":0,"sticker_emoji":"","sticker_file_id":"","sticker_png_file":"","stood_down_by":0,"telegram_message_id":0,"telegram_message_ids":"NULL","text":"Open the Farm tab.","thread_id":0,"uploads_expire":0,"user_id":0,"user_role":"assistant","username":"AI Assistant"}
row: {"answered":1,"answers_telegram_id":0,"aside":0,"bot_id":1,"business_connection_id":"bc1","chat_id":8001,"deleted":0,"files_cleaned":0,"hand_reply":0,"image_file_ids":"NULL","image_labels":"NULL","is_user":1,"media_notes":"NULL","possibly_delivered":0,"sticker_emoji":"","sticker_file_id":"","sticker_png_file":"","stood_down_by":0,"telegram_message_id":58,"telegram_message_ids":"NULL","text":"hello from the shop","thread_id":0,"uploads_expire":0,"user_id":8001,"user_role":"user","username":"customer"}
row: {"answered":0,"answers_telegram_id":58,"aside":0,"bot_id":1,"business_connection_id":"bc1","chat_id":8001,"deleted":0,"files_cleaned":0,"hand_reply":0,"image_file_ids":"NULL","image_labels":"NULL","is_user":0,"media_notes":"NULL","possibly_delivered":0,"sticker_emoji":"","sticker_file_id":"","sticker_png_file":"","stood_down_by":0,"telegram_message_id":0,"telegram_message_ids":"NULL","text":"Open the Farm tab.","thread_id":0,"uploads_expire":0,"user_id":0,"user_role":"assistant","username":"AI Assistant"}
request 0 messages: [{"content":[{"text":"Sent a sticker: 🙂","cache_control":{"type":"ephemeral"},"type":"text"}],"role":"user"}]
request 1 messages: [{"content":[{"text":"hello","cache_control":{"type":"ephemeral"},"type":"text"}],"role":"user"}]
request 2 messages: [{"content":[{"text":"Sent a sticker: 🙂","type":"text"}],"role":"user"},{"content":[{"text":"Open the Farm tab.","type":"text"}],"role":"assistant"},{"content":[{"text":"hello from the shop","cache_control":{"type":"ephemeral"},"type":"text"}],"role":"user"}]
`
