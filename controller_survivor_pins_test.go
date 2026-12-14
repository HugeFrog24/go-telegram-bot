package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// H-C2 batch G2 round 2, R2-5: pins for two of the controller's surviving
// mutants of batch G2 (probes/hc2-G2-ctl/mut3.py), each passing at 72efa3e.

// A pin (c0a_notice_always_b): an album straddling the admin's /clear of a
// member (7001, sent as 10 between its photos 9 and 11), refused by the
// rate limit at its flush, tells its sender only when admitMessage says to,
// as at arrival: a member already told in this window (their message 4, the
// refusal that began it) is not told again.
func TestAlbum_AnAlbumRefusedAtItsFlushDoesNotTellASenderToldAlready(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, tg, admin, member := albumLimitBot(t, 1)
	logs := captureInfoLocked(t) // written by the album's flush, on its timer's goroutine
	b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 3, member, "M3: the hour's one message"))
	waitAllIdle(t, b)
	require.Len(t, stub.requestBetas(), 1, "M3 is answered")
	sentBefore := len(tg.sent())
	b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 4, member, "M4: over the limit"))
	waitAllIdle(t, b)
	require.Equal(t, []string{rateLimitNotice}, sentTexts(tg.sent)[sentBefore:], "M4's refusal tells the member")
	b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 10, admin, "/clear 7001"))
	waitAllIdle(t, b)
	sentBefore = len(tg.sent())

	const caption = "ALBUM: sent across the clear, its sender told already"
	sendGroupAlbum(t, b, member, "alb", caption, 9, 11)
	waitAlbumsDone(t, b) // its flush returned

	require.Contains(t, logs.String(), "refused by the rate limit at its flush")
	assert.Len(t, stub.requestBetas(), 1, "not answered")
	assert.False(t, storedAnywhere(t, b, caption))
	assert.Empty(t, sentTexts(tg.sent)[sentBefore:], "a member told already in this window is not told again")
}

// A pin (c4_guessed_first_id_only): a deletion that names a later part
// (2002) of a possibly delivered reply that went out in two (2001, 2002) is
// placed, not a guess: the turn that read the reply restarts without it, as
// for its first part (TestBusiness_APlacedDeletionOfAnUncertainReplyStillRestartsTheTurn).
func TestBusiness_APlacedDeletionOfALaterPartOfAnUncertainReplyRestartsTheTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _, open, done := turnOverAnUncertainReply(t, 2001, 2002)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2002))
	open()
	<-done
	waitAllIdle(t, b)

	assert.Len(t, stub.requestBetas(), 2, "the turn restarted")
	assert.False(t, requestHas(t, stub, 1, uncertainReply), "without the deleted reply")
	assert.False(t, storedAnywhere(t, b, uncertainReply))
}
