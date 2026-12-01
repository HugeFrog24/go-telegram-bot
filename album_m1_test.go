package main

// Video Task 6, A8 (decision 2, m-1, accepted and documented): a strip of
// an album video item's sheet (its upload found gone, or expiring) takes
// the item out of the album's list with its picture (withoutImages keeps
// them aligned), though nothing deleted the message: the row no longer
// stands for the item, so its video goes with it, refused by a lookup at
// once and removed by the hourly video sweep. Nothing else changes: the
// other items, their videos and the caption stay.

import (
	"context"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A8, the album case of TestVideos_AStrippedSheetTakesItsItemsVideo: a
// mixed album answered by the bot, then its first video's sheet found gone
// on the Files API (a request's self-heal, markFilesPendingCleanup): that
// item leaves the album's list, its video is refused at once, and the next
// run of the video sweep, at most an hour away, removes it; the other video
// stays, and a lookup finds it.
func TestVideos_AStrippedAlbumVideoItemsVideoGoesWithinTheHour(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, files, _ := albumBot(t, 30)
	files.put("v31", standInClip)
	files.put("v32", standInClip)
	sendAlbum(t, b, stub, albumOf(true, 30, photoMedia(30, "ALBUM")),
		albumOf(true, 31, videoMedia(31, "", models.Video{Duration: 5})), albumOf(true, 32, videoMedia(32, "", models.Video{Duration: 5})))
	row := albumRowOf(t, b, shopChat, 31)
	require.Equal(t, []int{30, 31, 32}, row.TelegramMessageIDs)
	videos := map[int]Video{}
	for _, v := range liveVideos(t, b, shopChat) {
		videos[v.TelegramMessageID] = v
	}
	require.Len(t, videos, 2)

	n, err := b.markFilesPendingCleanup(context.Background(), shopChat, []string{row.ImageFileIDs[1]})

	require.NoError(t, err)
	require.Equal(t, 1, n)
	now := albumRow(t, b, row.ID)
	assert.Equal(t, []int{30, 32}, now.TelegramMessageIDs, "the strip takes the item out with its sheet")
	assert.Equal(t, []string{"", row.ImageLabels[2]}, now.ImageLabels, "and its label")
	assert.Equal(t, "ALBUM", now.Text, "nothing deleted a message: the caption stays")
	b.noteServerTime(b.clock.Now())
	_, err = b.findVideo(shopChat, videos[31].Ref)
	assert.ErrorIs(t, err, errVideoExpired, "its video is refused at once")
	assert.LessOrEqual(t, videoSweepInterval, time.Hour, "the sweep runs within the hour")
	b.sweepVideos()
	requireVideoGone(t, b, videos[31], "the sweep removes it")
	requireVideoKept(t, b, videos[32], "the other video stays")
	_, err = b.findVideo(shopChat, videos[32].Ref)
	assert.NoError(t, err)
}
