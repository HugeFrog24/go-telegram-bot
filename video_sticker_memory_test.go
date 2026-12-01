package main

// Video Task 6 r4, C (blind Task 6 r3 #1): a video sticker's probe and
// render have an address-space cap of their own (stickerToolMemoryLimit),
// half a video's (toolMemoryLimit), so a crafted sticker whose
// frames grow past its header's 512 px cannot take a video's share of
// memory beside the video jobs. Its alpha decodes through libvpx, which
// -max_pixels does not bound. On Linux the cap is each run's RLIMIT_AS
// (video_sticker_memory_linux_test.go has the real runs); elsewhere there
// is none (toolMemoryCapped).

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// C: the cap by what the file was probed as: a sticker's runs have the
// sticker's cap, every other run the video's; and the sticker's is the
// measured one, half the video's.
func TestToolMemoryFor_AStickersRunsHaveACapOfTheirOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assert.EqualValues(t, stickerToolMemoryLimit, toolMemoryFor(true), "a sticker's runs")
	assert.EqualValues(t, toolMemoryLimit, toolMemoryFor(false), "every other run")
	assert.EqualValues(t, 768<<20, stickerToolMemoryLimit, "the measured cap")
	assert.EqualValues(t, toolMemoryLimit/2, stickerToolMemoryLimit, "half a video's")
	assert.EqualValues(t, 1536<<20, toolMemoryLimit, "videos keep theirs")
}
