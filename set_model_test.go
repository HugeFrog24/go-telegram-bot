package main

// Video Task 6 r2, M (Task 8b r2's Go finding, F2 of its scoped review): a
// /set_model makes the bot's model the one it names, in memory, whether or
// not its save to the config file succeeds, and it lasts until the next
// restart either way (the user's decision), so the reply's "updated in
// memory" is true when the save fails. The next request asks for that
// model. Turns read the model while a /set_model writes it, so the two never
// race (modelMu).

import (
	"encoding/json"
	"fmt"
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

// requestModel is the model request i of stub asked for.
func requestModel(t *testing.T, stub *anthropicStub, i int) string {
	t.Helper()
	var req struct {
		Model string `json:"model"`
	}
	require.NoError(t, json.Unmarshal(stub.body(t, i), &req))
	return req.Model
}

// setModelConfig is a config file at a path of the test's own, holding
// model and another key, and readOnly when asked (the save then fails, as
// under the systemd unit's read-only config: EROFS there, EACCES here).
func setModelConfig(t *testing.T, readOnly bool) (path string, original []byte) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "config.json")
	original = []byte(`{"id":"test_bot","model":"claude-haiku-4-5","messages_per_hour":5}`)
	require.NoError(t, os.WriteFile(path, original, 0o600))
	if readOnly {
		require.NoError(t, os.Chmod(path, 0o400))
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
		if f, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
			_ = f.Close()
			t.Skip("a read-only file stays writable here (run as root?)")
		}
	}
	return path, original
}

// M: a save that fails sets the model in memory all the same, and says so
// (the reply's words are true), leaving the file as it was; one that
// succeeds does both. Either way the next request asks for the new model.
func TestSetModel_TheModelChangesInMemoryWhetherOrNotItIsSaved(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, saved := range []bool{false, true} {
		t.Run(fmt.Sprintf("saved %v", saved), func(t *testing.T) {
			b, _ := setupBotForTest(t, 123)
			_ = captureErrors(t)
			_ = captureInfo(t)
			stub := newAnthropicStub(t, candleFarmStream())
			useAnthropicStub(b, stub)
			path, original := setModelConfig(t, !saved)
			b.config.ConfigFilePath, b.config.Model = path, "claude-haiku-4-5"

			var replies []string
			b.setModel("/set_model claude-x-1", 123, func(s string) { replies = append(replies, s) })

			require.Len(t, replies, 1)
			assert.Equal(t, "claude-x-1", b.config.Model, "the model in memory is the new one")
			_, err := askStubbedModel(t, b, (&sinkRecorder{}).sinks(false))
			require.NoError(t, err)
			assert.Equal(t, "claude-x-1", requestModel(t, stub, 0), "the next request asks for it")
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			if !saved {
				assert.Contains(t, replies[0], "Model updated in memory to `claude-x-1`, but failed to save to config file")
				assert.Equal(t, original, data, "the file is left as it was")
				return
			}
			assert.Equal(t, "✅ Model updated to `claude-x-1` and saved to config.", replies[0])
			var raw map[string]any
			require.NoError(t, json.Unmarshal(data, &raw))
			assert.Equal(t, "claude-x-1", raw["model"], "and saved")
			assert.Equal(t, "test_bot", raw["id"], "the file's other keys kept")
		})
	}
}

// M, the race: turns read the model (a request's, a deprecation reply's)
// while /set_model writes it, each from its own goroutine, as updates run;
// under -race this is a data race unless both go through modelMu. The
// reply's reads run in a tight loop for as long as the writes do, and share
// no other lock with them (the writes log, and a request logs: a logger's
// lock between them could hide the race), so every write meets reads.
func TestSetModel_TurnsReadTheModelWhileASetModelWritesIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureErrors(t)
	_ = captureInfo(t)
	stub := newAnthropicStub(t, candleFarmStream())
	useAnthropicStub(b, stub)
	path, _ := setModelConfig(t, false)
	b.config.ConfigFilePath = path

	const n = 50
	var wg sync.WaitGroup
	var writing atomic.Bool
	writing.Store(true)
	wg.Add(3)
	go func() {
		defer wg.Done()
		defer writing.Store(false)
		for i := range n {
			b.setModel(fmt.Sprintf("/set_model claude-x-%d", i), 123, func(string) {})
		}
	}()
	go func() {
		defer wg.Done()
		for range 20 {
			_, _ = askStubbedModel(t, b, (&sinkRecorder{}).sinks(false))
		}
	}()
	go func() {
		defer wg.Done()
		for writing.Load() {
			_ = b.anthropicErrorReply(ErrModelNotFound, true)
		}
	}()
	awaitGroup(t, &wg, "the /set_models and the turns")

	assert.Equal(t, fmt.Sprintf("claude-x-%d", n-1), b.config.Model, "the last /set_model's model")
}

// savedModel is the model the config file at path holds, failing the test
// when the file is not a whole config.
func savedModel(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var saved struct {
		Model string `json:"model"`
	}
	require.NoError(t, json.Unmarshal(data, &saved), "the file is a whole config")
	return saved.Model
}

// Round 3, M (blind Task 6 r2 #4, scoped Task 6 r2 F7): a /set_model's
// change of the model in memory and its save are one step, one /set_model
// at a time (setModelMu), so concurrent /set_models leave memory and the
// file with the same model:
//   - one sent while another's save is under way (a 4 MB model name makes
//     it a long one) waits for it: memory and the file end with the
//     second's model;
//   - rounds of eight at once, let go together, each leave the file a
//     whole config with memory's model.
//
// TestSetModel_ItsChangeInMemoryWaitsForTheStepInProgress pins the lock
// itself.
func TestSetModel_ConcurrentSetModelsLeaveMemoryAndTheFileEqual(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureErrors(t)
	_ = captureInfo(t)
	path, _ := setModelConfig(t, false)
	b.config.ConfigFilePath = path

	t.Run("one sent during another's save", func(t *testing.T) {
		long := "claude-" + strings.Repeat("l", 4<<20)
		done := make(chan struct{})
		go func() {
			defer close(done)
			b.setModel("/set_model "+long, 123, func(string) {})
		}()
		require.Eventually(t, func() bool { return b.model() == long }, 10*time.Second, 100*time.Microsecond, "the first is in memory")
		b.setModel("/set_model claude-short", 123, func(string) {})
		await(t, done, "the first /set_model")
		mem, saved := b.model(), savedModel(t, path)
		assert.True(t, mem == "claude-short", "memory holds the second's model, not one of %d bytes", len(mem))
		assert.True(t, saved == mem, "the file holds memory's model, not one of %d bytes", len(saved))
	})

	t.Run("rounds of eight at once", func(t *testing.T) {
		for r := range 20 {
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					b.setModel(fmt.Sprintf("/set_model claude-r%d-%d", r, i), 123, func(string) {})
				}()
			}
			close(start)
			awaitGroup(t, &wg, "a round of /set_models")
			require.Equal(t, b.model(), savedModel(t, path), "round %d: memory and the file hold the same model", r)
		}
	})
}
