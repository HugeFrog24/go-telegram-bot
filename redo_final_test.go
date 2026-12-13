package main

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// HC2-70: drafts on, the final message of a reply streamed as drafts
// (replyFinal) that a clear of the whole conversation catches just before
// it goes out, with no draft of it handed to Telegram, reached the user no
// more than a reply held whole: it is written again from what the clear
// left, as one is (claimReply), and goes out once.

// The digest's probe: the model's answer is done (claimDelivery committed
// the turn) when the whole /clear (10) lands in place just before the final
// message is claimed; no draft went out. The answer is written again, and
// nothing written from the cleared question goes out or is kept.
func TestRedo_ADraftTurnsFinalMessageAClearCatchesIsWrittenAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg, sends, turn, turnCtx, req := draftTurn(t)
	k := chatKey(customer.ID)
	var drafts atomic.Int32
	tg.SendMessageDraftFunc = func(context.Context, *bot.SendMessageDraftParams) (bool, error) {
		drafts.Add(1)
		return true, nil
	}
	clearOnFirstClaim(b, func() {})
	logs := captureInfoLocked(t)

	calls := 0
	b.runTurn(turn, turnCtx, req, func(ctx context.Context, out replyOutput) (string, error) {
		calls++
		b.snapshotForTurn(turn, b.getOrCreateChatMemory(k))
		if calls == 1 {
			return staleText, nil
		}
		return "Tomorrow is fine.", nil
	})
	waitAllIdle(t, b)

	require.Equal(t, 2, calls, "nothing reached the user: the reply is written again")
	assert.Zero(t, drafts.Load(), "no draft was handed over")
	_, sent := sends.snapshot()
	assert.NotContains(t, strings.Join(sent, "|"), "4242", "nothing written from the cleared question goes out")
	assert.Equal(t, []string{"Your chat history has been cleared.", "Tomorrow is fine."}, sent)
	assert.False(t, storedAnywhere(t, b, staleText))
	assert.Equal(t, []string{"Q12: and tomorrow?", "Tomorrow is fine."}, memoryIn(b, k))
	assert.True(t, answeredRow(t, b, "Q12: and tomorrow?"))
	assert.NotContains(t, logs.String(), "no part of its reply reached the user", "nothing is recorded before it is written again")
}

// The redo is bounded: a final message a clear catches at every claim is
// written again maxReplyRedos times, then goes out (filed nowhere).
func TestRedo_AFinalMessageIsWrittenAgainAtMostMaxReplyRedosTimes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, sends, turn, turnCtx, req := draftTurn(t)
	k := chatKey(customer.ID)
	hook := func(running *chatTurn) { // as a clear of the whole conversation in place sets them
		b.turnsMu.Lock()
		running.replyAside, running.replyNowhere = true, true
		b.turnsMu.Unlock()
	}
	b.beforeClaim.Store(&hook)

	calls := 0
	b.runTurn(turn, turnCtx, req, func(ctx context.Context, out replyOutput) (string, error) {
		calls++
		b.snapshotForTurn(turn, b.getOrCreateChatMemory(k))
		return "Tomorrow is fine.", nil
	})
	waitAllIdle(t, b)

	assert.Equal(t, 1+maxReplyRedos, calls, "written again maxReplyRedos times")
	_, sent := sends.snapshot()
	assert.Equal(t, []string{"Tomorrow is fine."}, sent, "then it goes out, once")
	assert.False(t, storedAnywhere(t, b, "Tomorrow is fine."), "filed nowhere")
}
