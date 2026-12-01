package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// G4 (blind H-B1 r3 #3): the heartbeat runs on a goroutine and a ticker of
// its own, so a slow run of the cleanup job or the reconcile (minutes,
// while the Files API is slow) never delays it, and it stops with the
// bot's other jobs, within the shutdown's deadline.

// slowFilesAPI has b's Files API answer each delete after 60ms.
func slowFilesAPI(t *testing.T, b *Bot) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(60 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		_, _ = fmt.Fprintf(w, `{"id":%q,"type":"file_deleted"}`, id)
	}))
	t.Cleanup(srv.Close)
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
	liftFilesPace(b)
}

// onHeartbeat runs f before each write of b's heartbeat.
func onHeartbeat(t *testing.T, b *Bot, f func()) {
	t.Helper()
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:heartbeat", func(db *gorm.DB) {
		if db.Statement.Table == "bot_models" {
			f()
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:heartbeat") })
}

// Blind r3 P4 (TestProbeR3_TheHeartbeatWaitsBehindASlowCleanupRun)
// inverted: a cleanup run of a whole batch against a slow Files API (3s
// here; up to 25 minutes in production) does not hold the heartbeat up.
func TestMaintenance_TheHeartbeatKeepsItsPaceBehindASlowCleanupRun(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	slowFilesAPI(t, b)
	var due []FileCleanup
	for i := range cleanupBatch {
		due = append(due, FileCleanup{FileID: fmt.Sprintf("f-%d", i), NextAttemptAt: wallUTC(b.clock.Now().Add(-time.Minute))})
	}
	require.NoError(t, b.queueFileCleanups(due))
	var mu sync.Mutex
	var beats []time.Time
	onHeartbeat(t, b, func() {
		mu.Lock()
		beats = append(beats, time.Now())
		mu.Unlock()
	})
	b.jobs = jobSchedule{cleanup: 20 * time.Millisecond, hourly: time.Hour, catchUp: time.Hour, reconcile: time.Hour, heartbeat: 100 * time.Millisecond}
	b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); b.maintaining.Wait() })

	b.Start(ctx)
	time.Sleep(2 * time.Second) // well within the cleanup run
	end := time.Now()

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, beats)
	gap := end.Sub(beats[len(beats)-1])
	for i := 1; i < len(beats); i++ {
		gap = max(gap, beats[i].Sub(beats[i-1]))
	}
	t.Logf("%d heartbeats; the longest gap %v at a 100ms interval", len(beats), gap.Round(time.Millisecond))
	assert.Less(t, gap, time.Second, "the heartbeat kept its pace")
}

// The heartbeat stops with the bot's other jobs: once Start's context has
// ended, stop waits for a heartbeat being written, within the shutdown's
// deadline.
func TestMaintenance_TheHeartbeatStopsWithTheJobs(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	var writing, started atomic.Bool
	onHeartbeat(t, b, func() {
		writing.Store(true)
		started.Store(true)
		time.Sleep(100 * time.Millisecond)
		writing.Store(false)
	})
	b.jobs = jobSchedule{cleanup: time.Hour, hourly: time.Hour, catchUp: time.Hour, reconcile: time.Hour, heartbeat: 20 * time.Millisecond}
	b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	b.Start(ctx)
	require.Eventually(t, writing.Load, 5*time.Second, time.Millisecond, "a heartbeat is being written")

	cancel()
	require.True(t, b.stop(time.Now().Add(shutdownGrace)), "the jobs stopped within the deadline")

	assert.False(t, writing.Load(), "stop waited for the heartbeat being written")
	started.Store(false)
	time.Sleep(100 * time.Millisecond)
	assert.False(t, started.Load(), "and no heartbeat runs after")
}

// J7 (scoped H-B1 r4 F5, TestRV4_ShowsTheHeartbeatWaitsAFullIntervalOnce-
// TelegramTimeArrives, inverted): a heartbeat skipped while Telegram's time
// is not known, or whose write failed, is tried again at the catch-up
// pace (a minute in production), not a whole heartbeat interval on; once a
// heartbeat is written, the next waits the interval.
func TestMaintenance_ASkippedHeartbeatIsTriedAgainAtTheCatchUpPace(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, wait := range map[string]func(t *testing.T, b *Bot) (arrive func()){
		"Telegram's time not known yet": func(_ *testing.T, b *Bot) func() {
			b.serverTime = &serverTime{}                      // no Date yet as the bot starts
			return func() { b.noteServerTime(b.clock.Now()) } // the first Date arrives
		},
		"the first write failed": func(t *testing.T, b *Bot) func() {
			var failing atomic.Bool
			failing.Store(true)
			require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:fail_heartbeat", func(db *gorm.DB) {
				if db.Statement.Table == "bot_models" && failing.Load() {
					_ = db.AddError(fmt.Errorf("disk full"))
				}
			}))
			t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:fail_heartbeat") })
			return func() { failing.Store(false) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureInfo(t)
			_ = captureErrors(t)
			arrive := wait(t, b)
			var writes atomic.Int32
			onHeartbeat(t, b, func() { writes.Add(1) })
			b.jobs = jobSchedule{cleanup: time.Hour, hourly: time.Hour, catchUp: 50 * time.Millisecond, reconcile: time.Hour, heartbeat: time.Hour}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { b.beat(ctx); close(done) }()
			t.Cleanup(func() { cancel(); <-done })
			time.Sleep(100 * time.Millisecond)
			arrive()

			require.Eventually(t, func() bool { return lastSeenOf(t, b, b.botID) != nil }, 2*time.Second, 10*time.Millisecond,
				"recorded at the catch-up pace, not a heartbeat interval on")
			written := writes.Load()
			time.Sleep(300 * time.Millisecond)
			assert.Equal(t, written, writes.Load(), "once written, the next heartbeat waits its interval")
			assert.Equal(t, time.Minute, sweepCatchUp, "a minute in production")
		})
	}
}

// J7: once a heartbeat is recorded, the heartbeat keeps its interval, a
// later failed write included: only the first is tried again at the
// catch-up pace.
func TestMaintenance_ARecordedHeartbeatKeepsItsInterval(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	_ = captureErrors(t)
	var failing atomic.Bool
	var writes atomic.Int32
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:fail_later_heartbeats", func(db *gorm.DB) {
		if db.Statement.Table == "bot_models" {
			writes.Add(1)
			if failing.Load() {
				_ = db.AddError(fmt.Errorf("disk full"))
			}
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:fail_later_heartbeats") })
	b.jobs = jobSchedule{cleanup: time.Hour, hourly: time.Hour, catchUp: 10 * time.Millisecond, reconcile: time.Hour, heartbeat: 200 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { b.beat(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	require.Eventually(t, func() bool { return lastSeenOf(t, b, b.botID) != nil }, 2*time.Second, 5*time.Millisecond)
	failing.Store(true) // every later write fails

	time.Sleep(700 * time.Millisecond)

	assert.LessOrEqual(t, writes.Load(), int32(6), "at the heartbeat's interval (about 4), not the catch-up pace (about 70)")
}
