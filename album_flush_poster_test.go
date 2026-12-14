package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// S3, a pin (H-C2 batch G2 round 2, R2-6; the scoped review's surviving
// mutant s1_poster_key_lost): a channel's album straddling the channel's own
// /clear (10, between its photos 9 and 11) took no token as it arrived, and
// is charged at its flush by its poster's key (admitAtFlush): one of the
// channel's own messages and one of the chat's posters' shared ones, as at
// arrival.
func TestAlbum_AChannelsAlbumStraddlingAClearIsChargedToThePostersAtItsFlush(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, _, _ := albumLimitBot(t, 3)
	logs := captureInfoLocked(t) // written by the album's flush, on its timer's goroutine
	b.handleUpdate(context.Background(), nil, asChannel(commandUpdate(groupChatID, 10, channelBot, "/clear"), channelA))
	waitAllIdle(t, b)
	shared, own := postersTokensLeft(b, groupChatID), tokensLeft(b, channelA.ID)

	const caption = "CHANNEL ALBUM: across the clear"
	for i, id := range []int{9, 11} {
		c := ""
		if i == 0 {
			c = caption
		}
		b.handleUpdate(context.Background(), nil, asChannel(groupAlbumItem(id, channelBot, "chalb", c), channelA))
	}
	time.Sleep(albumFlushWindow + 300*time.Millisecond)
	waitAlbumsDone(t, b) // its flush returned

	require.Len(t, stub.requestBetas(), 1, "the album is answered")
	assert.NotContains(t, logs.String(), "refused by the rate limit at its flush")
	assert.InDelta(t, shared-1, postersTokensLeft(b, groupChatID), 0.01, "one of the posters' shared messages, at its flush")
	assert.InDelta(t, own-1, tokensLeft(b, channelA.ID), 0.01, "and one of the channel's own")
}
