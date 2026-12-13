package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// HC2-70's reply kind: the final message of a reply streamed as drafts
// (replyFinal).

// claimReply holds a final message as a whole reply only while nothing of
// the turn's reply reached the user: once a draft of it was handed to
// Telegram, it goes out as a part does.
func TestRedo_AFinalMessageIsHeldWholeOnlyUntilADraftIsHandedOver(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	caught := func(drafted bool) *chatTurn {
		b.turnsMu.Lock()
		defer b.turnsMu.Unlock()
		turn, _ := b.registerTurnLocked(context.Background(), chatKey(customer.ID), 0, true)
		turn.replyAside, turn.replyNowhere, turn.committed = true, true, true
		turn.shown, turn.drafted = drafted, drafted
		delete(b.turns, chatKey(customer.ID))
		return turn
	}

	turn := caught(false)
	for i := 0; i < maxReplyRedos; i++ {
		require.ErrorIs(t, b.claimReply(turn, replyFinal), errReplyRedo, "redo %d", i+1)
	}
	assert.NoError(t, b.claimReply(turn, replyFinal), "past the bound it goes out")
	assert.NoError(t, b.claimReply(caught(true), replyFinal), "a draft of it was handed over: it goes out")
}
