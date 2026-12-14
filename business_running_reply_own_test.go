package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// H-C2 batch G2 round 2, R2-6 (the scoped review's S2 and S6): the messages
// a Business reply has gone out as are the bot's own, while the reply is
// still being written (its turn's sent ids, not filed yet), and once a clear
// stopped it, all of them.

// runningBusinessTurn begins a turn in the shop's Business chat answering
// the customer's question 5, and notes that its reply went out as ids so far
// (noteSent), with text.
func runningBusinessTurn(t *testing.T, b *Bot, text string, ids ...int) *chatTurn {
	t.Helper()
	joinedQuestion(t, b, shopChat, customer, 5, "When does order 78 ship?")
	req := turnRequest{ctx: context.Background(), chatID: customer.ID, businessConnectionID: "bc1", userID: customer.ID}
	turn, _, ok := b.beginTextTurn(req, b.newestAnswerableSeqInChat(shopChat))
	require.True(t, ok)
	b.snapshotForTurn(turn, b.getOrCreateChatMemory(shopChat))
	require.NoError(t, b.claimReply(turn, replyPart))
	b.noteSent(turn, delivered{text: text, ids: ids})
	return turn
}

// S2 (the scoped review's P2 inverted; red at 72efa3e): a deletion of a
// message (2001) a reply still being written has gone out as is of the
// bot's own message: it takes no possibly delivered reply. At 72efa3e it
// counted as a message no row stood for, and took the uncertain reply. The
// reply being written still goes once it is filed: the deletion laid its
// tombstone, which its row finds (discardIfDeleted). The control, a pin:
// the same deletion once the reply is filed takes the reply by its row, and
// leaves the uncertain reply.
func TestBusiness_ADeletionOfAPartOfAReplyBeingWrittenTakesNoUncertainReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const part = "REPLY part 1: order 78 ships Tuesday"
	for name, filedFirst := range map[string]bool{"while the reply is being written": false, "control: once the reply is filed": true} {
		t.Run(name, func(t *testing.T) {
			b, _ := setupBotForTest(t, 123)
			_ = captureInfo(t)
			_ = captureErrors(t)
			maybeRow(t, b, shopChat, uncertainReply, 1)
			turn := runningBusinessTurn(t, b, part, 2001)
			if filedFirst {
				b.recordDelivered(turn, shopChat)
				b.finishTurn(turn)
			}

			b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2001))
			if !filedFirst {
				b.recordDelivered(turn, shopChat)
				b.finishTurn(turn)
			}
			waitAllIdle(t, b)

			assert.True(t, storedAnywhere(t, b, uncertainReply), "2001 is the bot's own: the uncertain reply stays")
			assert.Contains(t, memoryIn(b, shopChat), uncertainReply)
			assert.False(t, storedAnywhere(t, b, part), "the reply 2001 was part of goes")
			assert.NotContains(t, memoryIn(b, shopChat), part)
		})
	}
}

// S6, a pin (the scoped review's surviving mutant
// s3_stopped_reply_first_id_only): a Business reply that went out in two
// parts (2001, 2002) and that the customer's own /clear stopped before it
// was filed has both noted as the bot's own: a deletion of its second part
// takes no uncertain reply.
func TestBusiness_ADeletionOfALaterPartOfAReplyAClearStoppedTakesNoUncertainReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const stopped = "REPLY: order 78 ships Tuesday, in two parts"
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	turn := runningBusinessTurn(t, b, stopped, 2001, 2002)
	b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 10, customer, "/clear"))
	b.recordDelivered(turn, shopChat)
	b.finishTurn(turn)
	require.False(t, storedAnywhere(t, b, stopped), "the clear stopped it: nothing of it is stored")
	maybeRow(t, b, shopChat, uncertainReply, 1)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2002))
	assert.True(t, storedAnywhere(t, b, uncertainReply), "2002 is the bot's own: the uncertain reply stays")
	assert.Contains(t, memoryIn(b, shopChat), uncertainReply)
}
