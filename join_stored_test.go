package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// T10 (blind r3 F8): a message joins as its row is now, and a row deleted
// meanwhile, soft-deleted included (a row kept for its uploads, a soft
// /clear), is gone: asStored reads with the default scope.
func TestJoin_ASoftDeletedRowIsNotStored(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	m := b.createMessage(shopChat, customer.ID, customer.Username, "user", "SOFT-DELETED", true)
	require.NoError(t, b.storeMessage(&m))
	_, stored := b.asStored(m)
	require.True(t, stored)

	require.NoError(t, b.db.Delete(&Message{}, m.ID).Error)
	_, stored = b.asStored(m)
	assert.False(t, stored, "a soft-deleted row is gone")
}
