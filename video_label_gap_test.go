package main

// H-C2 batch B2b round 2, R2-4 (scoped hc2b2b finding 2): a video whose
// recorded keyframe gap is over the bound gets no lookups, so its label
// ends "; no lookups", not "; lookups until …"; a gap at the bound, and a
// record with no gap, keep "lookups until".

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The label, from the record alone: over the bound (by a millisecond, or
// the video's whole length after a failed scan) it promises no lookups; at
// the bound, under it, with no gap at all and with none on record (a video
// stored before the column was, whose lookups are let through) it says
// until when they last. A bot that offers no lookups names none either
// way.
func TestVideoLabel_AVideoThatGetsNoLookupsSaysSo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	until := time.Date(2026, 11, 26, 9, 7, 0, 0, time.FixedZone("CET", 3600))
	gap := func(seconds float64) *float64 { return &seconds }
	const (
		head    = "Video v1 (0:30, 720×1280, 12 frames every 2.5 s"
		none    = head + "; no lookups)"
		lasting = head + "; lookups until 2026-11-26 08:07 UTC)"
	)
	require.Equal(t, 20.0, maxLookupKeyframeGap)
	for name, c := range map[string]struct {
		gap  *float64
		want string
	}{
		"a gap over the bound":          {gap(20.001), none},
		"its whole length, over it":     {gap(30), none},
		"a gap at the bound":            {gap(20), lasting},
		"a gap under the bound":         {gap(2), lasting},
		"no gap at all":                 {gap(0), lasting},
		"no gap on record (an old one)": {nil, lasting},
	} {
		v := Video{Kind: "video", Ref: "v1", Duration: 30, Width: 720, Height: 1280, ExpiresAt: until, KeyframeGap: c.gap}
		assert.Equal(t, c.want, videoLabel(v, 12, true), name)
		assert.Equal(t, head+")", videoLabel(v, 12, false), "%s: a bot that offers no lookups names none", name)
	}
}

// Through the bot's own intake, with stand-in tools and a scan that finds
// the gap given: the label on the video's row, in memory's copy and in the
// request the model reads says what a lookup of that video then gets: "no
// lookups" and a refusal for a gap over the bound; "lookups until" its
// expiry and a frame for one at the bound, and for a failed scan of a
// video no longer than the bound (its whole length counts).
func TestHandleMediaMessage_AVideoThatGetsNoLookupsIsLabelledSo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const head = "Video v1 (0:05, 320×240, 12 frames every 0.4 s"
	for name, c := range map[string]struct {
		gap     float64
		err     error
		refused bool
	}{
		"a gap over the bound":          {gap: 20.5, refused: true},
		"a gap at the bound":            {gap: 20},
		"a failed scan of a 5 s video":  {err: fmt.Errorf("%w: ffprobe: exit status 1", errToolFailed)},
		"an ordinary video's short gap": {gap: 2},
	} {
		t.Run(name, func(t *testing.T) {
			freshLookupShares(t)
			b, stub, _, files := videoTurnBot(t)
			_ = captureInfoLocked(t)
			standInVideoTools(t)
			keyframeScan(t, func(context.Context, string, mediaProbe) (float64, error) { return c.gap, c.err })
			files.put("v40", standInClip)
			k := chatKey(ownerChat)
			b.getOrCreateChatMemory(k)

			b.handleUpdate(context.Background(), nil, privateVideo(40, "what happens in it?", models.Video{Duration: 5}))
			waitAllIdle(t, b)

			videos := liveVideos(t, b, k)
			require.Len(t, videos, 1)
			label := withLookups(head+")", videos[0].ExpiresAt)
			if c.refused {
				label = head + "; no lookups)"
			}
			row := rowOf(t, b, k, 40)
			assert.Equal(t, []string{label}, row.ImageLabels, "on its row")
			held, ok := heldIn(b, k, row.ID)
			require.True(t, ok)
			assert.Equal(t, []string{label}, held.ImageLabels, "in memory's copy")
			require.Len(t, stub.requestBetas(), 1)
			assert.Equal(t, []string{"text:" + label, "image:file_stub_1", "text:what happens in it?"}, lastBlocks(t, stub, 0), "in the request")

			standInLookupTools(t)
			text, _, _ := b.viewFrames(inTurnReadingAll(t.Context(), t, b), k, viewFramesInput{Video: "v1", Start: 1, End: 1, Count: 1}, b.newLookupBudget())
			if c.refused {
				assert.Equal(t, fmt.Sprintf(lookupNoSeeking, "v1"), text, "the lookup's own check: what the label says")
			} else {
				assert.Equal(t, lookedAt, text, "the lookups the label names")
			}
			requireJobsFree(t, b)
		})
	}
}
