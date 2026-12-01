package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// R15: the bot asks getUpdates for every update type it handles, Business
// ones included, by name. Left out, allowed_updates keeps whatever an
// earlier deployment set, and a narrower list from then would hide
// business_connection and deleted_business_messages from the bot.
func TestTelegram_GetUpdatesNamesEveryTypeTheBotHandles(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var mu sync.Mutex
	var asked []string
	seen := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "/getUpdates") {
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
			return
		}
		assert.NoError(t, r.ParseMultipartForm(1<<20))
		mu.Lock()
		if raw := r.FormValue("allowed_updates"); raw != "" {
			asked = nil
			assert.NoError(t, json.Unmarshal([]byte(raw), &asked))
		}
		mu.Unlock()
		once.Do(func() { close(seen) })
		time.Sleep(20 * time.Millisecond)
		_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
	}))
	t.Cleanup(srv.Close)
	b, _ := setupBotForTest(t, 123)

	tg, err := bot.New("123:test", append(b.telegramOptions(), bot.WithServerURL(srv.URL))...)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); tg.Start(ctx) }()
	select {
	case <-seen:
	case <-time.After(5 * time.Second):
		t.Fatal("no getUpdates call")
	}
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	for _, kind := range []string{
		models.AllowedUpdateMessage, models.AllowedUpdateEditedMessage,
		models.AllowedUpdateBusinessConnection, models.AllowedUpdateBusinessMessage,
		models.AllowedUpdateEditedBusinessMessage, models.AllowedUpdateDeletedBusinessMessages,
		models.AllowedUpdateStoppedMessageGeneration,
	} {
		assert.Contains(t, asked, kind)
	}
	assert.ElementsMatch(t, allowedUpdates, asked, "exactly the types handleUpdate reads")
}
