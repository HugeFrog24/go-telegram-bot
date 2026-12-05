package main

// AV8 (video Task 6 review; HC2-20): an album's video item that finds its
// Business connection disabled as it is checked after its render
// (mediaItemLive: errPhotoCleared) marks its album cleared, as a photo item
// does, and does not fail it: the album goes, silently. Failed, a disable
// followed by an enable before the album's other items came back would let
// the failure's notice through the connection again.

import (
	"context"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A Business album of a photo and a video: the photo's upload is held, and
// the video's render. The connection is disabled; the render is let go, and
// the video item sees the disable and is dropped; the connection is enabled
// again, and the photo's upload let go. Nothing is said ("Sorry, I couldn't
// process one of your images." is not sent), the photo's upload is deleted
// again, the video is dropped, and nothing is asked of the model.
func TestAlbumDisable_AVideoItemThatSeesADisableClearsItsAlbumSilently(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, tg, files, tools := albumBot(t, 30)
	files.put("v31", standInClip)
	uploading, releaseUploads := stub.holdUploads(t)
	hold, rendering, releaseRender := blockOnce(t)
	tools.inRender = hold

	for _, u := range []*models.Update{albumOf(true, 30, photoMedia(30, "")), albumOf(true, 31, videoMedia(31, "", models.Video{Duration: 5}))} {
		b.handleUpdate(context.Background(), nil, u)
	}
	await(t, uploading, "the photo's upload")
	await(t, rendering, "the video item's render")
	require.Len(t, liveVideos(t, b, shopChat), 1, "its video is saved")
	b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))
	releaseRender() // checked after its render, the video item sees the disable
	require.Eventually(t, func() bool { return len(liveVideos(t, b, shopChat)) == 0 }, 10*time.Second, 5*time.Millisecond, "its video is dropped")
	b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, true))
	releaseUploads() // the photo's upload comes back once the connection serves again
	waitAlbumsDone(t, b)

	assert.NotContains(t, sentTexts(tg.sent), "Sorry, I couldn't process one of your images.", "nothing is said")
	assert.Equal(t, 1, stub.uploadCount(), "the photo's upload alone was made")
	assert.Len(t, stub.deletedFiles(), 1, "and it is deleted again")
	assert.Empty(t, liveVideos(t, b, shopChat), "the video is dropped")
	assert.Empty(t, stub.requestBetas(), "nothing is asked of the model")
	requireJobsFree(t, b)
}
