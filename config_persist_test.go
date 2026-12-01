package main

// Video Task 6 r4, P (blind Task 6 r3 #3): a /set_model's save rewrites the
// config file in place without ever emptying it (rewriteInPlace): opened
// without O_TRUNC, the new content written over the old, what is left of
// the old cut, then synced; the same file, its mode kept, no temp file.
// A model the file holds already is not written at all.
//
// Video Task 6 r5, F1 (blind Task 6 r4 #3, scoped F1) and F2 (scoped F2):
// the next save heals the file a crash between the write and the cut left,
// reading its first JSON value as the loader does; a write that fails part
// way puts the old content back; and a reader of the file never sees it
// empty while saves rewrite it.
//
// Video Task 6 r6, T (scoped Task 6 r5 I5): a restore that fails too is
// reported with the write's error. N (blind Task 6 r5 #4): a file whose
// first JSON value is null is refused, not a panic.

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// persistConfig is a config file of the test's own holding content, and a
// config that saves to it.
func persistConfig(t *testing.T, content string) (string, *BotConfig) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path, &BotConfig{ID: "bot1", Model: "claude-v1", ConfigFilePath: path}
}

// indented is raw as PersistModel writes it.
func indented(t *testing.T, raw map[string]any) []byte {
	t.Helper()
	out, err := json.MarshalIndent(raw, "", "\t")
	require.NoError(t, err)
	return out
}

func TestBotConfig_PersistModelRewritesInPlace(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("the content and the mode after a save", func(t *testing.T) {
		path, c := persistConfig(t, `{"id":"bot1","model":"claude-v1","messages_per_hour":10}`)
		require.NoError(t, os.Chmod(path, 0o640))
		before, err := os.Stat(path)
		require.NoError(t, err)
		// On Windows a FileInfo's identity is read from its path when first
		// compared: read before's now, from the file as it is before the save.
		require.True(t, os.SameFile(before, before))

		require.NoError(t, c.PersistModel("claude-sonnet-4-6"))
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, indented(t, map[string]any{"id": "bot1", "model": "claude-sonnet-4-6", "messages_per_hour": 10}), data,
			"the new model, the other keys kept")
		after, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, before.Mode(), after.Mode(), "its mode kept")
		assert.True(t, os.SameFile(before, after), "the same file: rewritten in place, no temp file renamed over it")
		assert.Equal(t, "claude-v1", c.Model, "the model in memory is setModel's to set")
	})
	t.Run("an unchanged model writes nothing", func(t *testing.T) {
		original := `{ "model": "claude-v1", "id": "bot1" }`
		path, c := persistConfig(t, original)
		then := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
		require.NoError(t, os.Chtimes(path, then, then))

		require.NoError(t, c.PersistModel("claude-v1"))
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, original, string(data), "not even re-encoded")
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.True(t, info.ModTime().Equal(then), "not written: its modification time is %v", info.ModTime())
	})
	t.Run("a save shorter than the old content truncates it", func(t *testing.T) {
		long := "claude-" + strings.Repeat("x", 4000)
		path, c := persistConfig(t, `{"id":"bot1","model":"`+long+`","messages_per_day":100}`+strings.Repeat(" ", 1000))
		require.NoError(t, c.PersistModel("claude-short"))
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, indented(t, map[string]any{"id": "bot1", "model": "claude-short", "messages_per_day": 100}), data,
			"the new content alone: nothing of the old past its end")
		var raw map[string]any
		require.NoError(t, json.Unmarshal(data, &raw), "a whole config")
	})
	t.Run("between the write and the cut the file still loads", func(t *testing.T) {
		// What a crash between rewriteInPlace's write and its Truncate
		// leaves of a shorter save: the new content, then the old one's
		// tail. The loader reads the first JSON value, so the bot starts
		// with the new model.
		long := "claude-" + strings.Repeat("x", 400)
		old := []byte(`{"id":"bot1","model":"` + long + `","messages_per_day":100}`)
		updated := indented(t, map[string]any{"id": "bot1", "model": "claude-short", "messages_per_day": 100})
		require.Less(t, len(updated), len(old))
		path := filepath.Join(t.TempDir(), "config.json")
		require.NoError(t, os.WriteFile(path, append(append([]byte(nil), updated...), old[len(updated):]...), 0o600))
		cfg, err := loadConfig(path)
		require.NoError(t, err)
		assert.Equal(t, "claude-short", cfg.Model)
	})
	t.Run("the next save heals the window's file", func(t *testing.T) {
		// F1 (the scoped review's SP2, adopted): the bot starts from the
		// window's file above, and its next /set_model's save reads the
		// file's first JSON value, as the loader does, so it succeeds and
		// leaves one whole config, the old tail gone.
		long := "claude-" + strings.Repeat("x", 400)
		old := []byte(`{"id":"bot1","model":"` + long + `","messages_per_day":100}`)
		updated := indented(t, map[string]any{"id": "bot1", "model": "claude-short", "messages_per_day": 100})
		require.Less(t, len(updated), len(old))
		path := filepath.Join(t.TempDir(), "config.json")
		require.NoError(t, os.WriteFile(path, append(append([]byte(nil), updated...), old[len(updated):]...), 0o600))
		cfg, err := loadConfig(path)
		require.NoError(t, err, "the bot starts from it")
		c := &BotConfig{ID: "bot1", ConfigFilePath: path, Model: cfg.Model}

		require.NoError(t, c.PersistModel("claude-next"), "the next save rewrites the window's file")
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, indented(t, map[string]any{"id": "bot1", "model": "claude-next", "messages_per_day": 100}), data,
			"one whole config: the new model, the other keys kept, the old tail gone")
	})
}

// F1, deviation 10 of round 4: a write of the new content that fails part
// way (a full disk's ENOSPC, through rewriteInPlace's seam) puts the old
// content back, byte for byte, whether the new content is longer than the
// old (the part written reached past the old end) or shorter; the save's
// error says so, and the bot can still start from the file.
func TestBotConfig_PersistModelPutsTheOldContentBackWhenItsWriteFails(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, tc := range []struct {
		name, model string
		part        func(content []byte) int // how much of the new content the write wrote
	}{
		{"a longer save, cut short past the old end", "claude-" + strings.Repeat("l", 300), func(c []byte) int { return len(c) - 1 }},
		{"a shorter save, cut short half way", "claude-s", func(c []byte) int { return len(c) / 2 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := `{"id":"bot1","model":"claude-` + strings.Repeat("o", 40) + `","messages_per_hour":10}`
			path, c := persistConfig(t, original)
			prev := configWriteAt
			t.Cleanup(func() { configWriteAt = prev })
			full := errors.New("simulated: no space left on device")
			wrote := 0
			configWriteAt = func(f *os.File, b []byte, off int64) (int, error) {
				n, err := f.WriteAt(b[:tc.part(b)], off)
				wrote = n
				return n, errors.Join(err, full)
			}

			err := c.PersistModel(tc.model)
			require.Error(t, err)
			assert.ErrorIs(t, err, full)
			assert.Contains(t, err.Error(), "failed to write config")
			assert.Positive(t, wrote, "part of the new content was written")
			data, rerr := os.ReadFile(path)
			require.NoError(t, rerr)
			assert.Equal(t, original, string(data), "the old content back, byte for byte")
			cfg, lerr := loadConfig(path)
			require.NoError(t, lerr)
			assert.Equal(t, "claude-"+strings.Repeat("o", 40), cfg.Model)
		})
	}
}

// T (the scoped review's SF1, adopted; scoped Task 6 r5 I5): a write that
// fails part way, and a restore that cannot write either (the seam closes
// the file, as a dead disk fails every write): the save's error reports
// both, and the file is never left empty.
func TestBotConfig_PersistModelReportsARestoreThatFailsToo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	original := `{"id":"bot1","model":"claude-` + strings.Repeat("o", 40) + `","messages_per_hour":10}`
	path, c := persistConfig(t, original)
	prev := configWriteAt
	t.Cleanup(func() { configWriteAt = prev })
	dead := errors.New("simulated: input/output error")
	configWriteAt = func(f *os.File, b []byte, off int64) (int, error) {
		n, _ := f.WriteAt(b[:len(b)/2], off)
		_ = f.Close()
		return n, dead
	}

	err := c.PersistModel("claude-s")
	require.Error(t, err)
	assert.ErrorIs(t, err, dead)
	assert.Contains(t, err.Error(), "failed to write config", "the write's error")
	assert.Contains(t, err.Error(), "failed to restore config", "and the restore's")
	data, rerr := os.ReadFile(path)
	require.NoError(t, rerr)
	assert.NotEmpty(t, bytes.TrimSpace(data), "the file is never left empty")
}

// N (blind Task 6 r5 #4): a config file whose first JSON value is null,
// alone or before an object, is refused by the save with a clear error,
// where it panicked on the nil map null decodes to; the file is left as it
// was. (An array, or any other non-object, fails to decode already.)
func TestBotConfig_PersistModelRefusesAFileWhoseFirstValueIsNull(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, tc := range []struct{ name, content string }{
		{"null alone", "null"},
		{"null, then an object", "null\n" + `{"id":"bot1","model":"claude-v1","messages_per_hour":10}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, c := persistConfig(t, tc.content)
			var err error
			require.NotPanics(t, func() { err = c.PersistModel("claude-x") })
			require.Error(t, err)
			assert.Equal(t, "failed to parse config for update: its first JSON value is null, not an object", err.Error())
			data, rerr := os.ReadFile(path)
			require.NoError(t, rerr)
			assert.Equal(t, tc.content, string(data), "the file is left as it was")
		})
	}
}

// F2 (the scoped review's SP1, adopted at 500 saves): two readers read the
// config file over and over while /set_model saves rewrite it, the model
// short and long by turns; none ever reads it empty, as truncating it first
// (O_TRUNC, round 4's P1) would show them. A reader may see a torn mix of
// the two (the scoped review's I4, another process's view): that is not
// asserted.
func TestBotConfig_PersistModelNeverLeavesTheFileEmpty(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	path, c := persistConfig(t, `{"id":"bot1","model":"m0","messages_per_hour":10}`)
	stop := make(chan struct{})
	var reads, empty atomic.Int64
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				data, err := os.ReadFile(path)
				if err != nil {
					continue // a sharing violation on Windows: no read
				}
				reads.Add(1)
				if len(bytes.TrimSpace(data)) == 0 {
					empty.Add(1)
				}
			}
		}()
	}
	const saves = 500
	for i := range saves {
		m := "claude-short"
		if i%2 == 1 {
			m = "claude-" + strings.Repeat("l", 300)
		}
		if !assert.NoError(t, c.PersistModel(m)) {
			break
		}
	}
	close(stop)
	wg.Wait()
	assert.Positive(t, reads.Load(), "the readers read the file while it was saved")
	assert.Zero(t, empty.Load(), "a reader never sees the config empty (%d reads)", reads.Load())
}
