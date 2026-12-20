package main

import (
	"context"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// R2-1 (blind I3 #1, its probe ported): waitDraftShown returns only once
// the draft's text is on screen, which is what a stop sends as the turn's
// partial (out.partial(), deliverStoppedTurn). handDraft marks the turn
// committed before the draft's SendMessageDraft call goes out, and the
// stream records the text as shown only once that call has returned
// (markShown): a wait for committed alone could return while the partial
// was still "", and the stop then sent nothing (the I-44 case
// "deliverStoppedTurn" failed so). The mock's draft call takes 0 or 50 ms:
// once the helper returns, the partial is the text, and the stop sends it.
func TestWaitDraftShown_ReturnsOnceTheDraftsTextIsOnScreen(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, delay := range []time.Duration{0, 50 * time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			h, tg := historyTestBot(t, newAnthropicStub(t))
			h.tgBot.(*MockTelegramClient).SendMessageDraftFunc = func(context.Context, *bot.SendMessageDraftParams) (bool, error) {
				time.Sleep(delay)
				return true, nil
			}
			h.config.StreamDrafts = true
			const chatID = int64(789) // a private chat: drafts
			first := storeUserText(t, h, chatID, "first")
			req := textReq(chatID)
			turn, turnCtx, ok := h.beginTextTurn(req, first.Seq)
			require.True(t, ok)

			h.runTurn(turn, turnCtx, req, func(ctx context.Context, out replyOutput) (string, error) {
				h.snapshotForTurn(turn, h.getOrCreateChatMemory(chatKey(chatID)))
				out.onProgress("Partial answer")
				waitDraftShown(t, h, turn, out, "Partial answer")
				assert.Equal(t, "Partial answer", out.partial(), "the partial, once the helper returned")
				require.True(t, h.stopTurn(chatKey(chatID), int(turn.seq)))
				<-ctx.Done()
				return "", ctx.Err()
			})

			assert.Equal(t, []string{"Partial answer"}, sentTexts(tg.sent), "the stop sent the partial shown")
		})
	}
}
