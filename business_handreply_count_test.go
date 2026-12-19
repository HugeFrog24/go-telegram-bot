package main

// I-9 (G1 residual 3, option (b)): the line of a hand reply's deletion
// counts the messages that come back to be answered, restored to memory or
// rejoined, and no row taken back that does not: a question memory's
// window trimmed is taken back in its row alone, and left unanswered there,
// outside the window, as before.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The owner's hand reply (82) over two questions, the older of them (80)
// trimmed out of memory's window (memory_size 1: two messages), is
// deleted. Both rows are taken back; only the question memory holds (81)
// comes back and is answered, and the line counts it alone: 1 message, not
// 2. Q1 is left in its row, unanswered, outside the window.
func TestHandReply_ItsDeletionsLineCountsOnlyWhatComesBack(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.memorySize = 1 // memory holds two messages
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	logged := captureInfoLocked(t)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER Q1: price?"))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 81, customer, "CUSTOMER Q2: delivery?"))
	b.handleUpdate(context.Background(), nil, ownerText(82, "OWNER: $5, delivered tomorrow"))
	require.False(t, b.hasPendingIntake(shopChat), "stood down")
	require.NotContains(t, memoryIn(b, shopChat), "CUSTOMER Q1: price?", "Q1 is out of memory's window")
	require.Contains(t, memoryIn(b, shopChat), "CUSTOMER Q2: delivery?")
	for _, q := range []string{"CUSTOMER Q1: price?", "CUSTOMER Q2: delivery?"} {
		require.Equal(t, 82, storedRow(t, b, customer.ID, q).StoodDownBy, "%s answered by hand", q)
	}

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 82))
	settle(t, b)

	line := func(n int) string { return fmt.Sprintf("] %d message(s) in chat %v are unanswered again", n, shopChat) }
	assert.Contains(t, logged.String(), line(1), "Q2 alone comes back")
	assert.NotContains(t, logged.String(), line(2))
	require.Len(t, stub.requestBetas(), 1, "Q2 is answered")
	assert.Equal(t, "CUSTOMER Q2: delivery?", lastText(t, stub, 0))
	q1 := storedRow(t, b, customer.ID, "CUSTOMER Q1: price?")
	assert.Zero(t, q1.StoodDownBy, "Q1 is taken back in its row")
	assert.Nil(t, q1.AnsweredOn, "and left there unanswered")
	assert.NotContains(t, memoryIn(b, shopChat), "CUSTOMER Q1: price?", "outside the window")
	assert.Zero(t, storedRow(t, b, customer.ID, "CUSTOMER Q2: delivery?").StoodDownBy)
}

// The scoped I2 review's Q8 (R2-3): the owner's hand reply (81) to Q1 is
// deleted after the bot answered Q2 (82). Q1 comes back by joining again,
// after the bot's reply (rejoin), restored to no memory: the line counts it
// all the same, 1 message, not none.
func TestHandReply_ItsDeletionsLineCountsAQuestionThatJoinsAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	logged := captureInfoLocked(t)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER Q1: price?"))
	b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: it's $5"))
	b.handleUpdate(context.Background(), nil, businessText("bc1", 82, customer, "CUSTOMER Q2: and delivery?"))
	settle(t, b)
	require.Len(t, stub.requestBetas(), 1, "the bot answers Q2")
	require.Equal(t, 81, storedRow(t, b, customer.ID, "CUSTOMER Q1: price?").StoodDownBy, "Q1 answered by hand")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 81))
	settle(t, b)
	require.Len(t, stub.requestBetas(), 2, "Q1 is answered")
	line := func(n int) string { return fmt.Sprintf("] %d message(s) in chat %v are unanswered again", n, shopChat) }
	assert.Contains(t, logged.String(), line(1), "Q1, which joins again, is counted")
}
