package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// HC2-67a's record: a turn records the user messages it read unanswered
// (markContext, readUnanswered), and answersID reads those the window
// trimmed since (trimmedOf) with memory.

// answersID reads the messages the turn read unanswered that the window
// trimmed as it reads memory: the newest of those it answers, by the same
// rules: above what was answered before, up to what it covers, none held
// as answered by hand.
func TestReply_AnswersIDReadsWhatItsTurnReadUnanswered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	read := []readMessage{
		{seq: 3, id: 30, sent: 60}, // answered before the reply (at or below before)
		{seq: 5, id: 50, sent: 50},
		{seq: 6, id: 52, sent: 52},
		{seq: 7, id: 53, sent: 70}, // held as answered by hand
		{seq: 9, id: 55, sent: 90}, // above what the reply covers
	}
	byHand := map[uint]bool{53: true}
	assert.Equal(t, 52, answersID(nil, read, 8, 4, byHand, 0), "the newest it answers, though memory holds none")
	assert.Equal(t, 52, answersID(nil, []readMessage{read[2], read[1]}, 8, 4, byHand, 0), "the newest, in any order")
	inMemory := []Message{{IsUser: true, Seq: 8, ID: 54, TelegramMessageID: 54}}
	assert.Equal(t, 54, answersID(inMemory, read, 8, 4, byHand, 0), "memory's newer message")
	assert.Equal(t, 52, answersID(inMemory[:0], read, 8, 4, byHand, 51), "or a media turn's own message, when newer")
	assert.Equal(t, 0, answersID(nil, read[:1], 8, 4, byHand, 0), "none it answers")
}

// markContext records the user messages the turn read that were unanswered
// as it read them: not those answered before, nor the bot's.
func TestReply_ATurnRecordsTheUserMessagesItReadUnanswered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	k := chatKey(customer.ID)
	b.turnsMu.Lock()
	turn, _ := b.registerTurnLocked(context.Background(), k, 0, true)
	delete(b.turns, k)
	b.turnsMu.Unlock()
	read := []Message{
		{IsUser: true, Seq: 1, ID: 10, TelegramMessageID: 100},  // answered before
		{IsUser: false, Seq: 2, ID: 11, TelegramMessageID: 101}, // the bot's, above what was answered
		{IsUser: true, Seq: 3, ID: 12, TelegramMessageID: 102, TelegramMessageIDs: []int{102, 104}},
		{IsUser: true, Seq: 4, ID: 13, TelegramMessageID: 103},
	}

	b.chatMemoriesMu.Lock()
	b.markContext(turn, read, 4, 0, 1)
	b.chatMemoriesMu.Unlock()

	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	assert.Equal(t, []readMessage{{seq: 3, id: 12, sent: 104}, {seq: 4, id: 13, sent: 103}}, turn.readUnanswered)
}

// trimmedOf is what of the record the window trimmed: gone from memory, at
// or below the newest message it trimmed. One still in memory goes by
// memory (its copy there, cut by a deletion, may answer less); one gone
// above it was taken by a deletion or a clear, and answers nothing.
func TestReply_OnlyWhatTheWindowTrimmedCountsFromTheRecord(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	mem := &ChatMemory{Messages: []Message{{IsUser: true, Seq: 6, ID: 52, TelegramMessageID: 52}}, trimmedThrough: 6}
	read := []readMessage{
		{seq: 5, id: 50, sent: 50}, // trimmed
		{seq: 6, id: 52, sent: 58}, // still in memory, which holds less of it
		{seq: 7, id: 53, sent: 53}, // gone above what was trimmed: deleted or cleared
	}

	assert.Equal(t, []readMessage{{seq: 5, id: 50, sent: 50}}, trimmedOf(mem, read))
	assert.Empty(t, trimmedOf(&ChatMemory{}, read), "nothing trimmed: nothing gone counts")
}

// The window's trim notes the newest user message it took (trimmedThrough),
// and not the bot's.
func TestReply_TheWindowNotesTheNewestUserMessageItTrims(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	mem := &ChatMemory{Size: 1, Messages: []Message{
		{IsUser: true, Seq: 3}, {IsUser: false, Seq: 4}, {IsUser: true, Seq: 5},
	}}

	trimLocked(mem)

	assert.Equal(t, uint64(3), mem.trimmedThrough, "the user message trimmed; the bot's reply after it is not noted")
	require.Len(t, mem.Messages, 1)
}
