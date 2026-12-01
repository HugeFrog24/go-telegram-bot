package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// L1 (approval 9.3): a memory's load, which runs under the memory lock,
// reads the conversation's newest rows from idx_messages_reload, with no
// sort: on a database of a million rows, a load of a 5,000-row
// conversation held the lock about 190 ms without it, about 1 ms with it
// (probes/taskHB2/runs/l1_reload_*.log).
func TestReload_TheHistoryQueryReadsItsIndexWithNoSort(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	for _, k := range []convKey{chatKey(1), shopChat, {chatID: ownerChat, threadID: 7}} {
		stmt := b.historyQuery(k).Session(&gorm.Session{DryRun: true}).Find(&[]Message{}).Statement
		var plan []struct {
			ID, Parent, Notused int
			Detail              string
		}
		require.NoError(t, b.db.Raw("EXPLAIN QUERY PLAN "+stmt.SQL.String(), stmt.Vars...).Scan(&plan).Error)
		var details []string
		for _, p := range plan {
			details = append(details, p.Detail)
		}
		all := strings.Join(details, "; ")
		assert.Contains(t, all, "USING INDEX idx_messages_reload (bot_id=? AND business_connection_id=? AND chat_id=? AND thread_id=?)", "chat %v", k)
		assert.NotContains(t, all, "TEMP B-TREE", "no sort, chat %v", k)
	}
}
