package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// R11: a connection lookup is made once for concurrent callers, retried a
// bounded number of times, and still fails closed.

// RV1-3 inverted: 20 concurrent first updates of one connection make one
// getBusinessConnection call.
func TestBusiness_ConcurrentFirstUpdatesShareOneLookup(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := setupBotForTest(t, 123)
	gate := make(chan struct{})
	var calls atomic.Int32
	tg.GetBusinessConnectionFunc = func(_ context.Context, p *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		calls.Add(1)
		<-gate
		id, _ := p.BusinessConnectionID.(string)
		return &models.BusinessConnection{ID: id, User: models.User{ID: testShopID}, IsEnabled: true, Rights: fullBusinessRights()}, nil
	}
	var wg sync.WaitGroup
	var served atomic.Int32
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok := b.businessServed(context.Background(), "bc-burst", customer.ID, i); ok {
				served.Add(1)
			}
		}()
	}
	require.Eventually(t, func() bool { return calls.Load() >= 1 }, 5*time.Second, time.Millisecond)
	time.Sleep(50 * time.Millisecond) // the others reach the lookup
	close(gate)
	wg.Wait()

	assert.Equal(t, int32(1), calls.Load(), "one lookup for all of them")
	assert.Equal(t, int32(20), served.Load(), "and each is served by it")
}

// R11: a lookup that fails for a passing reason is tried again, and the
// update it was for is served.
func TestBusiness_ALookupIsRetried(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := setupBotForTest(t, 123)
	var calls atomic.Int32
	tg.GetBusinessConnectionFunc = func(_ context.Context, p *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		if calls.Add(1) == 1 {
			return nil, errors.New("error do request for method getBusinessConnection, connection reset")
		}
		id, _ := p.BusinessConnectionID.(string)
		return &models.BusinessConnection{ID: id, User: models.User{ID: testShopID}, IsEnabled: true, Rights: fullBusinessRights()}, nil
	}

	_, served := b.businessServed(context.Background(), "bc1", customer.ID, 1)

	assert.True(t, served)
	assert.Equal(t, int32(2), calls.Load())
}

// R11: a 429 is retried after its retry_after.
func TestBusiness_ALookupWaitsOutA429(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := setupBotForTest(t, 123)
	var calls atomic.Int32
	var first time.Time
	var waited time.Duration
	tg.GetBusinessConnectionFunc = func(_ context.Context, p *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		if calls.Add(1) == 1 {
			first = time.Now()
			return nil, &bot.TooManyRequestsError{Message: "too many requests", RetryAfter: 1}
		}
		waited = time.Since(first)
		id, _ := p.BusinessConnectionID.(string)
		return &models.BusinessConnection{ID: id, User: models.User{ID: testShopID}, IsEnabled: true, Rights: fullBusinessRights()}, nil
	}

	_, served := b.businessServed(context.Background(), "bc1", customer.ID, 1)

	assert.True(t, served)
	assert.Equal(t, int32(2), calls.Load())
	assert.GreaterOrEqual(t, waited, 900*time.Millisecond, "it waited the retry_after Telegram asked for")
}

// R11: the retries are bounded. A lookup that keeps failing gives up after
// three calls and refuses the update, which is logged by its IDs only; a
// definite refusal (a 400) is not retried, nor a 429 that asks for longer
// than the lookup may take.
func TestBusiness_ALookupGivesUpBounded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, tc := range []struct {
		name  string
		err   error
		calls int32
	}{
		{"a passing failure", errors.New("error do request for method getBusinessConnection, timeout"), 3},
		{"a bad request", fmt.Errorf("%w, %s", bot.ErrorBadRequest, "Bad Request: business connection not found"), 1},
		{"a long 429", &bot.TooManyRequestsError{Message: "too many requests", RetryAfter: 3600}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, tg := setupBotForTest(t, 123)
			errs := captureErrors(t)
			var calls atomic.Int32
			tg.GetBusinessConnectionFunc = func(context.Context, *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
				calls.Add(1)
				return nil, tc.err
			}
			start := time.Now()

			b.handleUpdate(context.Background(), nil, businessText("bc-down", 77, customer, "SECRET-TEXT: my card"))

			assert.Equal(t, tc.calls, calls.Load())
			assert.Less(t, time.Since(start), 5*time.Second, "bounded in time")
			var n int64
			require.NoError(t, b.db.Model(&Message{}).Count(&n).Error)
			assert.Zero(t, n, "nothing is stored: it fails closed")
			logged := errs.String()
			assert.Contains(t, logged, "bc-down")
			assert.Contains(t, logged, fmt.Sprintf("chat %d", customer.ID))
			assert.Contains(t, logged, "message 77")
			assert.False(t, strings.Contains(logged, "SECRET-TEXT"), "no content is logged")
		})
	}
}

// S13 (blind r2 #7): the one lookup concurrent callers share runs on a
// context of its own, bounded by its budget: the caller that started it
// leaving (its update's context ended) fails only that caller, not every
// caller that joined the lookup.
func TestBusiness_ASharedLookupOutlivesTheCallerThatStartedIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, mtg := setupBotForTest(t, 123)
	release := make(chan struct{})
	var calls atomic.Int32
	mtg.GetBusinessConnectionFunc = func(ctx context.Context, p *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		calls.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &models.BusinessConnection{ID: "bc7", User: models.User{ID: testShopID}, IsEnabled: true, Rights: fullBusinessRights()}, nil
	}
	first, cancel := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() { _, err := b.businessConnection(first, "bc7", time.Minute); firstDone <- err }()
	require.Eventually(t, func() bool { return calls.Load() == 1 }, 5*time.Second, time.Millisecond)
	type result struct {
		conn businessConn
		err  error
	}
	secondDone := make(chan result, 1)
	go func() { c, err := b.businessConnection(context.Background(), "bc7", 0); secondDone <- result{c, err} }()
	time.Sleep(20 * time.Millisecond) // the second caller joins the flight
	cancel()
	assert.ErrorIs(t, <-firstDone, context.Canceled, "the caller that left gets its own cancellation")
	close(release)

	second := <-secondDone
	require.NoError(t, second.err, "the caller still waiting is served by the shared lookup")
	assert.Equal(t, testShopID, second.conn.userID)
	assert.Equal(t, int32(1), calls.Load(), "one lookup")
}

// S13: a lookup that panics fails the update it was for, as a failed lookup
// does; it does not take down the process (singleflight's DoChan runs it on
// a goroutine no recoverPanic covers).
func TestBusiness_APanickingLookupFailsClosed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, mtg := setupBotForTest(t, 123)
	errs := captureErrors(t)
	mtg.GetBusinessConnectionFunc = func(context.Context, *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		panic("lookup bug")
	}

	_, err := b.businessConnection(context.Background(), "bc-panic", 0)
	require.Error(t, err)
	b.handleUpdate(context.Background(), nil, businessText("bc-panic", 78, customer, "hello"))

	var n int64
	require.NoError(t, b.db.Model(&Message{}).Count(&n).Error)
	assert.Zero(t, n, "nothing is stored: it fails closed")
	assert.Contains(t, errs.String(), "PANIC recovered in business connection lookup")
	assert.NotContains(t, errs.String(), "lookup bug", "the panic's value is not logged")
}
