package main

import (
	"context"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// I-13.3 (rr_buried_items_kept, G2 round 2's ruling): an album's items
// deleted before its flush are left out of it (flushTaken) before anything
// else becomes of it, so nothing is done for them: no notice is sent for
// them, and no video job is taken for them.

// holdAlbumFlush stops the flush window's timer of the album buffered under
// key, which the test then flushes itself (flushAlbum), once its deletions
// are handled.
func holdAlbumFlush(t *testing.T, b *Bot, key albumKey) {
	t.Helper()
	b.albumBuffersMu.Lock()
	defer b.albumBuffersMu.Unlock()
	album := b.albumBuffers[key]
	require.NotNil(t, album, "the album is buffered")
	require.True(t, album.timer.Stop(), "its window was still open")
}

// An album whose row could not be stored tells its sender "Sorry, I had
// trouble saving your message." for the photos left of it at its flush:
// one all of whose photos were deleted before its flush sends nothing, as
// nothing of it is left; one with a photo left still tells its sender.
func TestAlbum_AnUnstoredAlbumWhosePhotosWereAllDeletedSendsNoNotice(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const notice = "Sorry, I had trouble saving your message."
	for _, c := range []struct {
		name    string
		deleted []int
		notices int
	}{{"every photo deleted", []int{10, 11}, 0}, {"a photo left", []int{10}, 1}} {
		t.Run(c.name, func(t *testing.T) {
			b, tg := historyTestBot(t, newAnthropicStub(t)) // no stream: the album is never answered
			_ = captureInfo(t)
			_ = captureErrors(t)
			b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
			failStore(t, b.db, "ALBUM-CAPTION")
			ctx, key := context.Background(), albumKey{conv: shopChat, mediaGroupID: "alb"}
			b.handleUpdate(ctx, nil, businessAlbumItem("bc1", 10, customer, "alb", "ALBUM-CAPTION"))
			b.handleUpdate(ctx, nil, businessAlbumItem("bc1", 11, customer, "alb", ""))
			holdAlbumFlush(t, b, key)
			b.albumBuffersMu.Lock()
			stored := b.albumBuffers[key].stored
			b.albumBuffersMu.Unlock()
			require.False(t, stored, "its row could not be stored")

			b.handleUpdate(ctx, nil, deletion("bc1", customer.ID, c.deleted...))
			b.flushAlbum(ctx, key)
			waitAllIdle(t, b)

			assert.Equal(t, c.notices, noticesSent(tg.sent(), notice))
			assert.Zero(t, inFlight(b), "the album is done with")
		})
	}
}

// With video on, an album whose video item was deleted before its flush, a
// photo of it left, is answered as an album of that photo: it takes no
// video job of its conversation (handleMediaItems), so it is answered
// while a video of the conversation is being watched, not behind it.
func TestAlbum_AVideoItemDeletedBeforeItsFlushTakesNoVideoJob(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files, _ := albumBot(t, 51)
	ctx, key := context.Background(), albumKey{conv: shopChat, mediaGroupID: "g6"}
	require.NoError(t, b.takeConversationJob(ctx, shopChat)) // a video of the conversation's is being watched
	watching := true
	defer func() {
		if watching {
			b.handOnConversationJob(shopChat)
		}
	}()
	b.handleUpdate(ctx, nil, albumOf(true, 51, photoMedia(51, "ALBUM-CAPTION")))
	b.handleUpdate(ctx, nil, albumOf(true, 52, videoMedia(52, "", models.Video{Duration: 5})))
	holdAlbumFlush(t, b, key)
	b.handleUpdate(ctx, nil, deletion("bc1", customer.ID, 52))

	go b.flushAlbum(ctx, key)
	assert.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 10*time.Second, 5*time.Millisecond,
		"the album is answered while the conversation's video is watched")
	b.handOnConversationJob(shopChat)
	watching = false
	waitAlbumsDone(t, b)

	assert.Equal(t, []int{51}, albumRowOf(t, b, shopChat, 51).TelegramMessageIDs)
	assert.Zero(t, files.gotten("v52"), "the deleted video is never fetched")
	requireJobsFree(t, b)
}
