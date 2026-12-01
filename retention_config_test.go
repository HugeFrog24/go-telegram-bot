package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// B1-2: retention_days is a whole number of days, 0 (keep every message
// for good) or more, up to a hundred years; left out, it is 90.

// loadRetention loads, and validates, a config whose retention_days is
// value as it is written in JSON ("" leaves the key out).
func loadRetention(t *testing.T, value string) (BotConfig, error) {
	t.Helper()
	key := ""
	if value != "" {
		key = `"retention_days": ` + value + `,`
	}
	path := filepath.Join(t.TempDir(), "bot.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"id": "bot-retention", "telegram_token": "token-retention", `+key+
		`"memory_size": 10, "messages_per_hour": 10, "messages_per_day": 100, "temp_ban_duration": "1h", "model": "claude-test", "active": true}`), 0o600))
	cfg, err := loadConfig(path)
	if err != nil {
		return cfg, err
	}
	return cfg, validateConfig(&cfg, map[string]bool{}, map[string]bool{})
}

func TestRetentionDays_Validated(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for value, want := range map[string]int{"": 90, "0": 0, "1": 1, "90": 90, "365": 365, "36500": 36500} {
		cfg, err := loadRetention(t, value)
		require.NoError(t, err, "retention_days %q", value)
		assert.Equal(t, want, cfg.retentionDays(), "retention_days %q", value)
	}
	for _, value := range []string{"-1", "36501", "9223372036854775807", "1.5", `"90"`, "true"} {
		_, err := loadRetention(t, value)
		assert.Error(t, err, "retention_days %s is refused", value)
		if err != nil && !strings.Contains(err.Error(), "retention_days") {
			t.Errorf("retention_days %s: the error names no key: %v", value, err)
		}
	}
}

// config/default.json names the default, 90.
func TestRetentionDays_InTheDefaultConfig(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	data, err := os.ReadFile(filepath.Join("config", "default.json"))
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("config/default.json is not in this copy of the package")
	}
	require.NoError(t, err)
	assert.Contains(t, string(data), `"retention_days": 90`)
}
