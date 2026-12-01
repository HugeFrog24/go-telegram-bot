package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A2: the sweeps of what the bot keeps in memory run on a minute ticker and
// a goroutine of their own: a Files API that hangs, holding the cleanup job
// up, never delays them; and they stop with the bot.

// hangingFiles is a Files API whose every call hangs until the test ends.
func hangingFiles(t *testing.T) string {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	return srv.URL
}

func TestTidy_AHungFilesAPIDelaysNoSweep(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL(hangingFiles(t)), option.WithAPIKey("test"), option.WithMaxRetries(0))
	liftFilesPace(b)
	require.NoError(t, b.queueFileCleanups([]FileCleanup{{FileID: "f-hung"}})) // the cleanup job's first delete hangs
	require.True(t, b.checkRateLimits(4242))
	storeUserText(t, b, 4343, "an idle conversation")
	advance(b, 3*time.Hour) // the sender's limits full again: lossless; the memory idle
	b.jobs = jobSchedule{cleanup: 10 * time.Millisecond, hourly: time.Hour, catchUp: time.Hour, reconcile: time.Hour, heartbeat: time.Hour, tidy: 30 * time.Millisecond}
	b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
	ctx, cancel := context.WithCancel(context.Background())
	b.Start(ctx)
	time.Sleep(50 * time.Millisecond) // the cleanup job is in its hung delete
	assert.Eventually(t, func() bool {
		users, _, _ := limiterSizes(b)
		return users == 0
	}, 2*time.Second, 10*time.Millisecond, "the sweep ran while the cleanup job hangs")
	assert.Eventually(t, func() bool { return !loaded(b, chatKey(4343)) }, 2*time.Second, 10*time.Millisecond, "and unloaded the idle memory")
	cancel()
	done := make(chan struct{})
	go func() { b.maintaining.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(filesCallTimeout + 5*time.Second):
		t.Fatal("the background jobs did not stop")
	}
}
