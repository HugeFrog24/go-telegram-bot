package main

// Video Task 6 r4, C (blind Task 6 r3 #1): a video sticker's probe and
// render have an address-space cap of their own (stickerToolMemoryLimit),
// a third of a video's (toolMemoryLimit) since batch C3 (HC2-18b), and on
// Linux one malloc arena (stickerArenas), so a crafted sticker whose
// frames grow past its header's 512 px cannot take a video's share of
// memory beside the video jobs. Its alpha decodes through libvpx, which
// -max_pixels does not bound, on Linux alone (HC2-18a). On Linux the cap is
// each run's RLIMIT_AS (video_sticker_memory_linux_test.go has the real
// runs); elsewhere there is none (toolMemoryCapped).

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
)

// C, HC2-18b: the cap by what the file was probed as: a sticker's runs have
// the sticker's cap, every other run the video's; and the sticker's is the
// one batch C3 measured and the controller ruled, 512 MiB, a third of the
// video's.
func TestToolMemoryFor_AStickersRunsHaveACapOfTheirOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assert.EqualValues(t, stickerToolMemoryLimit, toolMemoryFor(true), "a sticker's runs")
	assert.EqualValues(t, toolMemoryLimit, toolMemoryFor(false), "every other run")
	assert.EqualValues(t, 512<<20, stickerToolMemoryLimit, "the ruled cap")
	assert.EqualValues(t, toolMemoryLimit/3, stickerToolMemoryLimit, "a third of a video's")
	assert.EqualValues(t, 1536<<20, toolMemoryLimit, "videos keep theirs")
}

// HC2-18b (batch C3's ruling on Part 1): a tool's environment is exactly
// PATH, with SYSTEMROOT on Windows; on Linux a video sticker's runs (the
// sticker's cap) have MALLOC_ARENA_MAX=1 besides, and nothing else; every
// other run, videos' included, has PATH alone; off Linux no run has it. The
// OS is passed in, so every OS is tested on one host; nothing of the
// process's own environment reaches a tool. TestNewToolCmd has this OS's
// (toolEnv, through newToolCmd).
func TestToolEnv_OneArenaForAStickersRunsOnLinuxAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Setenv("GTB_HC2C3_NOT_FOR_TOOLS", "x")
	path := "PATH=" + os.Getenv("PATH")
	root := "SYSTEMROOT=" + os.Getenv("SYSTEMROOT")
	for _, c := range []struct {
		name   string
		memory uint64
		goos   string
		want   []string
	}{
		{"a sticker's run on Linux", stickerToolMemoryLimit, "linux", []string{path, "MALLOC_ARENA_MAX=1"}},
		{"a video's run on Linux", toolMemoryLimit, "linux", []string{path}},
		{"a sticker's run on Windows", stickerToolMemoryLimit, "windows", []string{path, root}},
		{"a video's run on Windows", toolMemoryLimit, "windows", []string{path, root}},
		{"a sticker's run on macOS", stickerToolMemoryLimit, "darwin", []string{path}},
		{"a video's run on macOS", toolMemoryLimit, "darwin", []string{path}},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, toolEnvFor(c.memory, c.goos))
		})
	}
}
