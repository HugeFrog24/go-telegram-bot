package main

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

// The mode of the data directory and of the database's files as the bot
// starts: its user's alone when others have any permission, and as it is
// otherwise. No bit is ever added.
func TestPrivateMode(t *testing.T) {
	for _, c := range []struct {
		old, dir, file uint32
	}{
		{0o755, 0o700, 0o600}, // a directory as an earlier version made it
		{0o644, 0o600, 0o600}, // a file as an earlier version made it
		{0o777, 0o700, 0o600},
		{0o701, 0o700, 0o600},
		{0o702, 0o700, 0o600},
		{0o604, 0o600, 0o600},
		{0o444, 0o400, 0o400},
		{0o007, 0, 0},
		{0o2775, 0o700, 0o600},
		{0o750, 0o750, 0o750}, // a group's alone
		{0o770, 0o770, 0o770},
		{0o640, 0o640, 0o640},
		{0o2770, 0o2770, 0o2770},
		{0o700, 0o700, 0o700},
		{0o600, 0o600, 0o600},
		{0, 0, 0},
	} {
		assert.Equal(t, fmt.Sprintf("%04o", c.dir), fmt.Sprintf("%04o", privateMode(c.old, true)), "a directory of %04o", c.old)
		assert.Equal(t, fmt.Sprintf("%04o", c.file), fmt.Sprintf("%04o", privateMode(c.old, false)), "a file of %04o", c.old)
	}
	for old := range uint32(0o10000) {
		for _, dir := range []bool{true, false} {
			got := privateMode(old, dir)
			assert.Zero(t, got&^old, "%04o gains nothing", old)
			assert.Zero(t, got&0o007, "%04o leaves others nothing", old)
		}
	}
}
