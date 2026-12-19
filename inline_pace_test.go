package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

// L7: the inline Files API deletes (a /clear_hard's, a Business deletion's,
// an album trim's, a compensation's) go at the process's inline pace, each
// batch waiting a bounded time for its turns: the rest are handed to the
// cleanup job, which makes them later, and /clear_hard says so.

// testInlinePace has b's inline deletes wait at most wait on a pace of
// every apart, burst at once.
func testInlinePace(b *Bot, every time.Duration, burst int, wait time.Duration) {
	b.inlinePace, b.inlineWait = rate.NewLimiter(rate.Every(every), burst), wait
}

// burstIDs is n file ids of uploads files holds.
func burstIDs(b *Bot, files *filesListing, n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("f-burst-%03d", i)
		files.add(ids[i], upload(b, shopChat.chatID, i+1), 2*time.Hour, time.Now())
	}
	return ids
}

func TestInlinePace_ABurstOfDeletesKeepsThePaceAndQueuesTheRest(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b := reconcileBot(t, files)
	logs := captureInfo(t)
	_ = captureErrors(t)
	const every, burst, wait = 20 * time.Millisecond, 5, 100 * time.Millisecond
	testInlinePace(b, every, burst, wait)
	ids := burstIDs(b, files, 200)

	start := time.Now()
	b.compensatingDelete(context.Background(), 0, ids)
	took := time.Since(start)

	files.mu.Lock()
	inline, at := len(files.deleted), append([]time.Time(nil), files.deletedAt...)
	files.mu.Unlock()
	assert.Less(t, took, wait+time.Second, "the batch waited its bound, not the pace of 200")
	assert.LessOrEqual(t, inline, burst+int(wait/every)+1, "no more inline than the pace allows in the wait")
	assert.GreaterOrEqual(t, inline, burst, "the burst went at once")
	// The pace holds at the pacer, whose turns the stub's times bound (I-12):
	// the batch's deletes go one after another, so delete j's turn came no
	// earlier than delete j-1 reached the stub (the batch's start, for the
	// first) and no later than delete j itself did. From delete j to delete
	// i, at most the burst and one more for every 20 ms from that earliest
	// turn of j to i's arrival (1 ms for the pacer's rounding).
	for i := range at {
		for j := 0; j < i; j++ {
			from := start
			if j > 0 {
				from = at[j-1]
			}
			allowed := burst + int((at[i].Sub(from)+time.Millisecond)/every)
			assert.LessOrEqual(t, i-j+1, allowed, "deletes %d to %d keep the pace", j, i)
		}
	}
	var queued []FileCleanup
	require.NoError(t, b.db.Where("bot_id = ?", b.botID).Find(&queued).Error)
	assert.Len(t, queued, 200-inline, "the rest are queued for the cleanup job")
	for _, c := range queued {
		assert.Zero(t, c.Attempts, "queued untried")
	}
	assert.Contains(t, logs.String(), fmt.Sprintf("%d Files API delete(s) handed to the cleanup job", 200-inline))

	// The cleanup job makes them later, at its own pace.
	for run := 0; run < 5; run++ {
		b.runFileCleanup(context.Background())
	}
	var left int64
	require.NoError(t, b.db.Model(&FileCleanup{}).Count(&left).Error)
	assert.Zero(t, left, "all done")
	files.mu.Lock()
	defer files.mu.Unlock()
	assert.Empty(t, files.files, "every upload deleted")
	assert.Len(t, files.deleted, 200, "each once")
}

// The pace is the process's: two bots' batches share it, so together they
// keep it.
func TestInlinePace_TheBotsOfAProcessShareThePace(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	a, b := reconcileBot(t, files), reconcileBot(t, files)
	_ = captureInfo(t)
	_ = captureErrors(t)
	a.inlinePace, b.inlinePace = nil, nil // the process's
	assert.Same(t, a.inlineBatch().pace, b.inlineBatch().pace)
	assert.Same(t, inlineFilesPace, a.inlineBatch().pace)
	assert.Equal(t, rate.Every(250*time.Millisecond), inlineFilesPace.Limit())
	assert.Equal(t, 8, inlineFilesPace.Burst())
	assert.Equal(t, 5*time.Second, time.Until(a.inlineBatch().deadline).Round(time.Second))
}

// A /clear_hard of more uploads than its batch's wait allows reports the
// queued ones truthfully, and their rows are kept for the cleanup job.
func TestInlinePace_ClearHardReportsTheQueuedDeletes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b := reconcileBot(t, files)
	_ = captureInfo(t)
	_ = captureErrors(t)
	testInlinePace(b, time.Hour, 3, 50*time.Millisecond) // three at once, then nothing within the wait
	ids := burstIDs(b, files, 10)
	for i, fid := range ids {
		rowAged(t, b, chatKey(ownerChat), owner.ID, fmt.Sprintf("photo %d", i), time.Hour, nil, fid)
	}
	sent := recordSends(b.tgBot.(*MockTelegramClient))
	b.handleUpdate(context.Background(), nil, commandUpdate(ownerChat, 900, owner, "/clear_hard"))
	waitAllIdle(t, b)

	var confirmation string
	for _, s := range sent() {
		if strings.Contains(s.Text, "cleared") {
			confirmation = s.Text
		}
	}
	assert.Contains(t, confirmation, " 7 uploaded files are not deleted yet: their deletion is queued.")
	var kept int64
	require.NoError(t, b.db.Model(&FileCleanup{}).Where("kept_row").Count(&kept).Error)
	assert.EqualValues(t, 7, kept, "their rows kept for the cleanup job")
}
