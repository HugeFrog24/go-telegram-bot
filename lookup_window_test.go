package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// HC2-13 through real turns (registerTurnLocked's context, markContext's
// scope), the memory window 4 messages (memory_size 2): turn 1 asks about
// v1, whose row is in the window, and its reply looks at it or not; turn 2
// pushes the video's row out of the window; turn 3's lookup of v1 works
// while the reply whose record names v1 is in the window ("look again"),
// and is refused when no record does: the video has left the recent
// conversation.
func TestHandleUpdate_ALookupOfAVideoOutOfTheWindow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, looked := range map[string]bool{"a record in the window": true, "no record": false} {
		t.Run(name, func(t *testing.T) {
			first := answer("A cat, I'd say.")
			if looked {
				first = callsOf("toolu_a", viewFramesToolName, frameAt("v1", 1, 1, 1))
			}
			streams := [][]string{first}
			if looked {
				streams = append(streams, answer("A cat."))
			}
			streams = append(streams, answer("Nothing more."), callsOf("toolu_b", viewFramesToolName, frameAt("v1", 2, 2, 1)), answer("Done."))
			k := chatKey(ownerChat)
			b, stub, tools := recordBot(t, k, streams...)
			b.memorySize = 2
			_ = captureInfoLocked(t)
			_ = captureErrors(t)
			for i, q := range []string{"what is in v1?", "and?", "look again at 2 s"} {
				b.handleUpdate(context.Background(), nil, directText(57+i, owner, q))
				waitAllIdle(t, b)
			}

			n := len(streams)
			require.Len(t, stub.requestBetas(), n)
			results := toolResultsOf(t, stub, n-1)
			require.Len(t, results, 1)
			if looked {
				assert.Equal(t, "frame at 0:02.0, lookups left: 5", results[0].text(), "the record keeps v1 in reach")
				assert.Equal(t, int32(2), tools.renders.Load())
				return
			}
			assert.Equal(t, "video v1 is not in the recent conversation", results[0].text())
			assert.True(t, results[0].IsError)
			assert.Zero(t, tools.renders.Load())
		})
	}
}

// HC2-13: the tool's description tells the model so, ahead of what it says
// of an earlier turn's frames.
func TestViewFramesDescription_SaysOnlyARecentVideoCanBeLookedAt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assert.Contains(t, viewFramesDescription(12), "every result says how many are left. "+
		"Only a video of the recent conversation can be looked at: once its message, and every reply whose record of lookups names it, "+
		"have left the conversation you are shown, it can't be. Frames looked at in an earlier turn are not kept")
}
