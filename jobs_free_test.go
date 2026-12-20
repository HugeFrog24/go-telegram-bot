package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// I-13.5 (D2's F10): requireJobsFree checks the sheet upload pool of every
// bot that setupBotForTest made in the process (testSheetPools), not only
// the one bot's it is given; a bot made otherwise (by NewBot, or as a Bot
// literal) is not in it (R2-6). A test with two bots, one of which leaves
// one of its sheet upload tokens held: requireJobsFree on the other bot
// sees it, by the test that made the bot; once the token goes back, it
// sees none.
func TestRequireJobsFree_ATokenAnotherBotLeftHeldIsSeen(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	bA, _, _, _ := videoTurnBot(t)
	bB, _, _, _ := videoTurnBot(t)
	bB.sheetUploadPool() <- struct{}{} // an upload of bot B's that never gave its token back

	held := &stubReport{TB: t}
	requireJobsFree(held, bA)
	assert.Len(t, held.reported(), 1, "bot A's check fails once")
	assert.Contains(t, strings.Join(held.reported(), "\n"), "a bot of "+t.Name()+": 1", "on bot B's token")

	<-bB.sheetUploadPool()
	free := &stubReport{TB: t}
	requireJobsFree(free, bA)
	requireJobsFree(free, bB)
	assert.Empty(t, free.reported(), "once it went back, no token is held")
}
