package main

// H-C2 batch B2b, HC2-6: the nice level a tool's run asks of the sandbox
// helper. Every run asks for toolNice but a frame lookup's probe and
// render, which ask for lookupNice. The levels themselves, as the kernel
// shows them, are checked on Linux (tool_nice_linux_test.go).

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The ruling's two levels, and the context that tells them apart: a run
// under a lookup's context (lookupRun), or under one made from it, asks
// for lookupNice; every other for toolNice.
func TestNiceOf_ALookupsRunsAskTheHighestLevel(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assert.Equal(t, 10, toolNice, "the controller's ruling: every tool run at nice 10")
	assert.Equal(t, 19, lookupNice, "and a lookup's runs at nice 19")
	ctx := context.Background()
	assert.Equal(t, toolNice, niceOf(ctx))
	lookup := lookupRun(ctx)
	assert.Equal(t, lookupNice, niceOf(lookup))
	within, cancel := context.WithTimeout(lookup, time.Minute)
	defer cancel()
	assert.Equal(t, lookupNice, niceOf(within), "a context made from a lookup's is a lookup's")
	assert.Equal(t, toolNice, niceOf(ctx), "the context it was made from is not")
}

// A lookup's probe and its render both run under a lookup's context, and a
// video job's probe, under the job's own context, does not: the stand-ins
// note the level each run would ask for.
func TestRenderLookup_ItsProbeAndItsRenderAreALookupsRuns(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := lookupBot(t, nil)
	v, _ := standInVideo(t, b, chatKey(1), 10)
	var mu sync.Mutex
	asked := map[string]int{}
	note := func(ctx context.Context, what string) {
		mu.Lock()
		defer mu.Unlock()
		asked[what] = niceOf(ctx)
	}
	prevProbe, prevSheet := videoProbe, videoSheet
	t.Cleanup(func() { videoProbe, videoSheet = prevProbe, prevSheet })
	videoProbe = func(ctx context.Context, _, _ string) (mediaProbe, error) {
		note(ctx, "probe")
		return mp4Probe(), nil
	}
	videoSheet = func(ctx context.Context, _ string, _ mediaProbe, _ sheetSpec) ([]byte, []float64, error) {
		note(ctx, "render")
		return tinyJPEG(), []float64{1}, nil
	}

	_, _, err := b.renderLookup(context.Background(), v, sheetSpec{Start: 1, End: 1, Frames: 1}, b.newLookupBudget())
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"probe": lookupNice, "render": lookupNice}, asked, "a lookup's probe and its render")

	_, err = videoProbe(context.Background(), v.Path, v.Kind)
	require.NoError(t, err)
	assert.Equal(t, toolNice, asked["probe"], "a probe that is no lookup's")
}
