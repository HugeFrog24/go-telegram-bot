package main

// Video Task 6 r3, A (blind Task 6 r2 #2, scoped Task 6 r2 F2; the
// controller's reading of decision 2): once one video item of an album
// waited out videoSlotWait for a slot, the album's video items after it are
// busy at once. They never wait for a slot and are never downloaded; each
// gets its not-watched picture labelled as a busy item's is; and they are
// not charged, as they never waited: only the item that waited took its
// message. An album of N busy items so waits out one deadline, not N. One
// Telegram says is too large keeps that reason, as it would never wait.

import (
	"fmt"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
)

// A: with every video job slot held past the deadline, an album of video
// items, with or without a photo, is answered about one deadline after its
// flush, not one deadline for each item; every video item is pictured with
// the busy label (one too large for its download, with its own reason),
// none is fetched or probed, and the sender's limits lose the album's
// admission and the first item's message alone.
func TestAlbum_OnceAnItemIsBusyTheRestAreBusyAtOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	busy := "[Video 0:05: not watched — the bot was busy]"
	tooLarge := "[Video 0:05, 30 MB: not watched — over the 20 MB limit]"
	wait := time.Second
	for _, c := range []struct {
		name   string
		photo  bool
		videos []models.Video
		want   []string
		left   float64
	}{
		{"four videos", false, []models.Video{{Duration: 5}, {Duration: 5}, {Duration: 5}, {Duration: 5}},
			[]string{busy, busy, busy, busy}, 9}, // the admission paid for the first, which waited
		{"a photo and three videos", true, []models.Video{{Duration: 5}, {Duration: 5}, {Duration: 5}},
			[]string{"", busy, busy, busy}, 8}, // the admission paid for the photo; the first video took its own
		{"a video, then one too large", false, []models.Video{{Duration: 5}, {Duration: 5, FileSize: 30 << 20}, {Duration: 5}},
			[]string{busy, tooLarge, busy}, 9},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, stub, tg, files, tools := albumBot(t, 30)
			b.config.MessagePerHour, b.config.MessagePerDay = 10, 10
			shortSlotWait(t, wait)
			release := holdSlots(t, videoJobSlots)
			var updates []*models.Update
			if c.photo {
				updates = append(updates, albumOf(false, 30, photoMedia(30, "")))
			}
			for i, v := range c.videos {
				id := 31 + i
				files.put(fmt.Sprintf("v%d", id), standInClip)
				updates = append(updates, albumOf(false, id, videoMedia(id, "", v)))
			}
			start := time.Now()
			sendAlbum(t, b, stub, updates...)
			waited := time.Since(start) - albumFlushWindow

			row := albumRowOf(t, b, chatKey(ownerChat), 31)
			assert.Equal(t, c.want, row.ImageLabels, "every video item busy, at once after the first")
			assert.Len(t, row.ImageFileIDs, len(c.want), "every item has its picture")
			assert.Nil(t, row.MediaNotes)
			for i := range c.videos {
				assert.Zero(t, files.gotten(fmt.Sprintf("v%d", 31+i)), "item %d is never fetched", 31+i)
			}
			assert.Zero(t, tools.probes.Load())
			assert.True(t, uploadedWith(stub, placeholderJPEG()), "the busy items' pictures")
			assert.GreaterOrEqual(t, waited, wait, "the first item waited out its deadline")
			assert.Less(t, waited, wait*5/2, "and the album about one deadline in all, not one for each item")
			assert.InDelta(t, c.left, tokensLeft(b, owner.ID), 0.01, "the items that never waited cost nothing")
			assert.Equal(t, []string{"Open the Farm tab."}, sentTexts(tg.sent), "nothing said")
			release()
			requireJobsFree(t, b)
		})
	}
}
