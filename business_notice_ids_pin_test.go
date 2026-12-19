package main

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// I-7: a notice's registration of what it went out as holds each message
// from the moment its send returns, and ends as sendResponse returns, on
// every outcome: its ids recorded, nothing out, a send that failed, a
// panic. None is left behind (noticeIDsOut empty).
func TestBusiness_ANoticesIDsAreHeldFromEachSendUntilItsRowRecordsThem(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = captureErrors(t)
	mock := b.tgBot.(*MockTelegramClient)
	installSends(mock, nil)
	var calls atomic.Int32
	var during []int
	mock.SendMessageFunc = func(_ context.Context, _ *bot.SendMessageParams) (*models.Message, error) {
		n := calls.Add(1)
		if n == 2 {
			during = b.noticeSentIDs(shopChat, 0)
		}
		return &models.Message{ID: 4399 + int(n)}, nil
	}
	require.NoError(t, sendLongNotice(b))
	assert.Equal(t, []int{4400}, during, "the first part's, from the moment its send returned")
	assertNoNoticeIDsHeld(t, b)

	for _, c := range []struct {
		name string
		send func(context.Context) (*models.Message, error)
	}{
		{"nothing out", func(context.Context) (*models.Message, error) { return nil, errBlocked }},
		{"possibly out", func(ctx context.Context) (*models.Message, error) {
			return nil, wroteThenFailed(ctx, context.DeadlineExceeded)
		}},
		{"out", func(context.Context) (*models.Message, error) { return &models.Message{ID: 4800}, nil }},
		{"a panic", func(context.Context) (*models.Message, error) { panic("send panicked") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			func() {
				defer func() { _ = recover() }()
				err := sendShopNotice(b, c.send)
				if c.name == "out" {
					require.NoError(t, err)
				}
			}()
			assertNoNoticeIDsHeld(t, b)
		})
	}
}

// assertNoNoticeIDsHeld checks that no notice's registration of its ids is
// left in b.
func assertNoNoticeIDsHeld(t *testing.T, b *Bot) {
	t.Helper()
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	assert.Empty(t, b.noticeIDsOut, "no notice's ids left registered")
}
