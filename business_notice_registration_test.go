package main

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// H-C2 batch G2 round 2, R2-1 (the controller's F-C1, the blind review's F1
// and F5): a Business notice stays registered as one whose send is out
// (noticeSending) until what of it went out is written onto its row
// (deliverNotice), and its registration ends on every path, a panic in its
// send included. A deletion of a message no row stands for, handled as the
// mark is written, is then noted on it (before the write) or finds the row
// marked (after it); one handled in between does both.

// noticesOutIn is how many of conversation k's notices are registered as
// out (noticesOut), and whether k has an entry there at all.
func noticesOutIn(b *Bot, k convKey) (int, bool) {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	n, ok := b.noticesOut[k]
	return len(n), ok
}

// onTheMark runs during, once, as the update that writes onto a notice's row
// that it was possibly delivered (deliverNotice) reaches where: a gorm update
// callback placed before the update's transaction begins, or after it is
// committed.
func onTheMark(t *testing.T, b *Bot, before bool, during func()) *atomic.Bool {
	t.Helper()
	var fired atomic.Bool
	hook := func(db *gorm.DB) {
		dest, ok := db.Statement.Dest.(map[string]any)
		if !ok || dest["possibly_delivered"] != true || !fired.CompareAndSwap(false, true) {
			return
		}
		during()
	}
	cb := b.db.Callback().Update()
	if before {
		require.NoError(t, cb.Before("gorm:begin_transaction").Register("test:on_the_mark", hook))
	} else {
		require.NoError(t, cb.After("gorm:commit_or_rollback_transaction").Register("test:on_the_mark", hook))
	}
	return &fired
}

// The blind review's P1 (red at 72efa3e) and its order the other way: a
// notice whose send times out once its request is out, and a deletion of a
// message no row stands for (4300) handled as its possibly delivered mark is
// written. Before the write the deletion finds the notice registered, and
// is noted on it: the notice goes. At 72efa3e the registration had ended
// before the write, the row was not marked yet, and the notice stayed.
// After the write, the registration not over yet, the deletion is both
// noted on it and finds its row marked: it is taken twice, the second take
// finding nothing left, and nothing fails.
func TestBusiness_ADeletionAsANoticesMarkIsWrittenTakesIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, before := range map[string]bool{"before the write": true, "after the write, still registered": false} {
		t.Run(name, func(t *testing.T) {
			b, _ := setupBotForTest(t, 123)
			_ = captureInfo(t)
			errs := captureErrors(t)
			fired := onTheMark(t, b, before, func() {
				b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4300))
			})
			err := sendShopNotice(b, func(ctx context.Context) (*models.Message, error) {
				return nil, wroteThenFailed(ctx, context.DeadlineExceeded)
			})
			require.Error(t, err)
			require.True(t, fired.Load(), "the deletion was handled as the mark was written")
			assert.False(t, storedAnywhere(t, b, shopNotice), "the deletion may be of the notice: it goes")
			for _, line := range strings.Split(strings.TrimSpace(errs.String()), "\n") {
				assert.Contains(t, line, "Error sending segment", "nothing fails but the send")
			}
		})
	}
}

// The blind review's P1c, a pin: the same deletion handled once the notice's
// send is over, its row marked, takes it (possiblyDeliveredRows).
func TestBusiness_ADeletionOnceANoticeIsMarkedTakesIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	err := sendShopNotice(b, func(ctx context.Context) (*models.Message, error) {
		return nil, wroteThenFailed(ctx, context.DeadlineExceeded)
	})
	require.Error(t, err)
	require.True(t, rowByText(t, b, shopNotice).PossiblyDelivered)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4300))
	assert.False(t, storedAnywhere(t, b, shopNotice))
}

// The blind review's P5 (red at 72efa3e): a notice whose send panics (a
// Telegram client's bug; recoverPanic catches it at the update's top, the
// test here) leaves no registration behind. At 72efa3e it stayed for the
// process's life.
func TestBusiness_APanickingNoticeSendEndsItsRegistration(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	func() {
		defer func() { _ = recover() }()
		_ = sendShopNotice(b, func(context.Context) (*models.Message, error) { panic("send panicked") })
		t.Fatal("the send panicked")
	}()
	left, entry := noticesOutIn(b, shopChat)
	assert.Zero(t, left, "the notice's registration ends with its send")
	assert.False(t, entry, "and its conversation's entry with it")
}

// A pin (the controller's surviving mutant c2_sent_keeps_registration): once
// a notice's send is done, whatever became of it, its conversation holds no
// notice registered as out: nothing went out, it went out under an id, it
// may have gone out with none, or it may have and a deletion during its send
// took it.
func TestBusiness_ANoticesRegistrationEndsOnEveryOutcome(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, tc := range map[string]struct {
		send   func(b *Bot) func(ctx context.Context) (*models.Message, error)
		stored bool
	}{
		"nothing went out": {send: func(*Bot) func(context.Context) (*models.Message, error) {
			return func(context.Context) (*models.Message, error) {
				return nil, errors.New("refused before it was written")
			}
		}},
		"it went out under an id": {stored: true, send: func(*Bot) func(context.Context) (*models.Message, error) {
			return func(context.Context) (*models.Message, error) { return &models.Message{ID: 4400}, nil }
		}},
		"it may have gone out with none": {stored: true, send: func(*Bot) func(context.Context) (*models.Message, error) {
			return func(ctx context.Context) (*models.Message, error) {
				return nil, wroteThenFailed(ctx, context.DeadlineExceeded)
			}
		}},
		"a deletion during its send took it": {send: func(b *Bot) func(context.Context) (*models.Message, error) {
			return func(ctx context.Context) (*models.Message, error) {
				b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4300))
				return nil, wroteThenFailed(ctx, context.DeadlineExceeded)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := setupBotForTest(t, 123)
			_ = captureInfo(t)
			_ = captureErrors(t)
			_ = sendShopNotice(b, tc.send(b))
			assert.Equal(t, tc.stored, storedAnywhere(t, b, shopNotice))
			left, entry := noticesOutIn(b, shopChat)
			assert.Zero(t, left, "no notice of the conversation is registered as out")
			assert.False(t, entry)
		})
	}
}
