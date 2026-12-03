package main

// HC2-2: /set_model keeps its choice in the database, in the bot's row
// (bot_models.chosen_model), never in the config file. The config's model is
// the default, and a stored choice overrides it, at startup and after each
// /set_model (loadModel, under modelMu); a /set_model of the config's own
// model clears the choice, so a later edit of the config's model takes
// effect at the next start. The reply says what happened: stored, cleared,
// or, when the database did not take it, nothing changed. Each test loads a
// config file of its own, as main does (loadConfigDir), and checks the file
// is never written.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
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

// modelConfig is the config file of the test's bot, its model model.
func modelConfig(model string) []byte {
	return []byte(`{"id":"model_bot","active":true,"telegram_token":"t-model","owner_telegram_id":123,"model":"` + model +
		`","memory_size":10,"messages_per_hour":5,"messages_per_day":10,"temp_ban_duration":"1h"}`)
}

// modelConfigDir is a config directory of the test's own holding the bot's
// config file, its model model, and the file's path.
func modelConfigDir(t *testing.T, model string) (dir, path string) {
	t.Helper()
	dir = t.TempDir()
	path = filepath.Join(dir, "model_bot.json")
	require.NoError(t, os.WriteFile(path, modelConfig(model), 0o600))
	return dir, path
}

// modelDB is a test database with production's one connection (openDB),
// which concurrent /set_models share.
func modelDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := setupTestDB(t)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	return db
}

// modelBot is the bot of dir's config file, on db, made as main makes it
// (loadConfigDir, NewBot): a start, or a restart on the same database.
func modelBot(t *testing.T, db *gorm.DB, dir string) *Bot {
	t.Helper()
	configs, _, err := loadConfigDir(dir)
	require.NoError(t, err)
	require.Len(t, configs, 1)
	b, err := NewBot(db, configs[0], &MockClock{currentTime: time.Now()}, &MockTelegramClient{})
	require.NoError(t, err)
	t.Cleanup(func() { stopPendingTimers(b) })
	return b
}

// storedModel is the choice the bot's row holds, "" for NULL.
func storedModel(t *testing.T, b *Bot) string {
	t.Helper()
	var chosen *string
	require.NoError(t, b.db.Raw("SELECT chosen_model FROM bot_models WHERE id = ?", b.botID).Scan(&chosen).Error)
	if chosen == nil {
		return ""
	}
	return *chosen
}

// sendSetModel is the reply to a /set_model of model by the owner.
func sendSetModel(b *Bot, model string) string {
	var reply string
	b.setModel("/set_model "+model, 123, func(s string) { reply = s })
	return reply
}

// unchangedFile fails the test unless the file at path holds want, with the
// modification time it had (mtime).
func unchangedFile(t *testing.T, path string, want []byte, mtime time.Time) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(want), string(data), "the config file is byte-identical")
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.True(t, info.ModTime().Equal(mtime), "the config file was not written")
}

// overrideLogged counts the startup lines of a stored choice overriding the
// config's model.
func overrideLogged(logs string) int {
	return strings.Count(logs, "a /set_model's choice stored in the database, overrides the config's model")
}

// A /set_model stores its choice in the bot's row, and the bot uses it at
// once (the next request asks for it) and after a restart, whose log says
// once which model overrides which. The config file is never written.
func TestSetModel_TheChoiceIsStoredAndOutlivesARestart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	info := captureInfoLocked(t)
	_ = captureErrors(t)
	dir, path := modelConfigDir(t, "claude-haiku-4-5")
	stat, err := os.Stat(path)
	require.NoError(t, err)
	db := modelDB(t)
	b := modelBot(t, db, dir)
	require.Equal(t, "claude-haiku-4-5", b.model())
	assert.Zero(t, overrideLogged(info.String()), "no choice stored: no line")
	stub := newAnthropicStub(t, candleFarmStream())
	useAnthropicStub(b, stub)

	reply := sendSetModel(b, "claude-x-1")

	assert.Equal(t, "✅ Model set to `claude-x-1` and stored for this bot: it stays after a restart. `/set_model claude-haiku-4-5` goes back to the config file's model.", reply)
	assert.Equal(t, "claude-x-1", b.model())
	assert.Equal(t, "claude-x-1", storedModel(t, b))
	_, err = askStubbedModel(t, b, (&sinkRecorder{}).sinks(false))
	require.NoError(t, err)
	assert.Equal(t, "claude-x-1", requestModel(t, stub, 0), "the next request asks for it")
	unchangedFile(t, path, modelConfig("claude-haiku-4-5"), stat.ModTime())

	again := modelBot(t, db, dir)
	assert.Equal(t, "claude-x-1", again.model(), "a restart keeps the choice")
	assert.Equal(t, 1, overrideLogged(info.String()), "one line: %s", info.String())
	assert.Contains(t, info.String(), "[model_bot] model claude-x-1, a /set_model's choice stored in the database, overrides the config's model claude-haiku-4-5 (/set_model claude-haiku-4-5 goes back to it)")
	unchangedFile(t, path, modelConfig("claude-haiku-4-5"), stat.ModTime())
}

// A /set_model of the config's own model clears the stored choice, so a
// later edit of the config's model takes effect at the next start; while a
// choice is stored, such an edit does not (the startup line names both).
func TestSetModel_TheConfigsOwnModelClearsTheChoice(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	info := captureInfoLocked(t)
	_ = captureErrors(t)
	dir, path := modelConfigDir(t, "claude-haiku-4-5")
	db := modelDB(t)
	b := modelBot(t, db, dir)

	require.Contains(t, sendSetModel(b, "claude-x-1"), "stored for this bot")
	reply := sendSetModel(b, "claude-haiku-4-5")
	assert.Equal(t, "✅ Model set to `claude-haiku-4-5`, the config file's own: the stored choice is cleared, so the config file's model applies from now on.", reply)
	assert.Equal(t, "claude-haiku-4-5", b.model())
	assert.Empty(t, storedModel(t, b), "the row holds NULL")

	require.NoError(t, os.WriteFile(path, modelConfig("claude-sonnet-5-5"), 0o600)) // the operator edits the config's model
	again := modelBot(t, db, dir)
	assert.Equal(t, "claude-sonnet-5-5", again.model(), "the edit takes effect")
	assert.Zero(t, overrideLogged(info.String()))

	require.Contains(t, sendSetModel(again, "claude-x-2"), "stored for this bot")
	require.NoError(t, os.WriteFile(path, modelConfig("claude-opus-5-5"), 0o600))
	third := modelBot(t, db, dir)
	assert.Equal(t, "claude-x-2", third.model(), "a stored choice overrides the edit")
	assert.Contains(t, info.String(), "[model_bot] model claude-x-2, a /set_model's choice stored in the database, overrides the config's model claude-opus-5-5")
	assert.Equal(t, 1, overrideLogged(info.String()))
}

// A read-only config directory and file (as the compose file's :ro mount
// and the systemd unit make them) change nothing: a /set_model is stored,
// says so, and the file is left as it was.
func TestSetModel_AReadOnlyConfigDirectoryWorksUnchanged(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureInfo(t)
	_ = captureErrors(t)
	dir, path := modelConfigDir(t, "claude-haiku-4-5")
	require.NoError(t, os.Chmod(path, 0o400))
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(dir, 0o500))
	}
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o700)
		_ = os.Chmod(path, 0o600)
	})
	stat, err := os.Stat(path)
	require.NoError(t, err)
	db := modelDB(t)
	b := modelBot(t, db, dir)

	assert.Contains(t, sendSetModel(b, "claude-x-1"), "✅ Model set to `claude-x-1` and stored for this bot")
	assert.Contains(t, sendSetModel(b, "claude-x-2"), "✅ Model set to `claude-x-2` and stored for this bot")
	assert.Equal(t, "claude-x-2", modelBot(t, db, dir).model())
	assert.Contains(t, sendSetModel(b, "claude-haiku-4-5"), "the stored choice is cleared")
	unchangedFile(t, path, modelConfig("claude-haiku-4-5"), stat.ModTime())
}

// failOn makes db's statements of kind (gorm's Update or Query callbacks) on
// bot_models fail with a disk error until the returned func is called.
func failOn(t *testing.T, db *gorm.DB, kind string) (stop func()) {
	t.Helper()
	name := "hc2a:fail_" + kind
	fail := func(tx *gorm.DB) {
		if tx.Statement.Table == "bot_models" {
			_ = tx.AddError(errors.New("disk I/O error"))
		}
	}
	switch kind {
	case "update":
		require.NoError(t, db.Callback().Update().Before("gorm:update").Register(name, fail))
		return func() { require.NoError(t, db.Callback().Update().Remove(name)) }
	default:
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register(name, fail))
		return func() { require.NoError(t, db.Callback().Query().Remove(name)) }
	}
}

// A /set_model the database does not store changes nothing, and its reply
// says so, naming the model the bot still uses; the error is logged. One
// stored whose read-back fails says that: stored, used from the next start,
// the model in memory kept until then. One whose bot's row is gone stores
// nothing either.
func TestSetModel_ADatabaseErrorIsToldTruthfully(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureInfo(t)
	errs := captureErrors(t)
	dir, path := modelConfigDir(t, "claude-haiku-4-5")
	stat, err := os.Stat(path)
	require.NoError(t, err)
	db := modelDB(t)
	b := modelBot(t, db, dir)
	require.Contains(t, sendSetModel(b, "claude-x-1"), "stored for this bot")

	stop := failOn(t, db, "update")
	for _, model := range []string{"claude-x-2", "claude-haiku-4-5"} {
		reply := sendSetModel(b, model)
		assert.Equal(t, "❌ Nothing changed: the model could not be stored. The bot still uses `claude-x-1`.", reply, model)
		assert.Equal(t, "claude-x-1", b.model())
	}
	stop()
	assert.Equal(t, "claude-x-1", storedModel(t, b), "the row is as it was")
	assert.Contains(t, errs.String(), "the database did not store the model: disk I/O error")

	stop = failOn(t, db, "query")
	reply := sendSetModel(b, "claude-x-3")
	stop()
	assert.Equal(t, "⚠️ `claude-x-3` is stored for this bot, but reading it back failed: the bot uses `claude-x-1` until it restarts.", reply)
	assert.Equal(t, "claude-x-1", b.model(), "memory kept")
	assert.Equal(t, "claude-x-3", storedModel(t, b))
	assert.Equal(t, "claude-x-3", modelBot(t, db, dir).model(), "the next start runs it")

	require.NoError(t, db.Delete(&BotModel{}, b.botID).Error) // the bot's row gone (soft-deleted)
	assert.Equal(t, "❌ Nothing changed: the model could not be stored. The bot still uses `claude-x-1`.", sendSetModel(b, "claude-x-4"))
	assert.Contains(t, errs.String(), fmt.Sprintf("the database did not store the model: the bot's row %d is not there", b.botID))
	unchangedFile(t, path, modelConfig("claude-haiku-4-5"), stat.ModTime())
}

// Turns read the model (a request's, a deprecation reply's) while
// /set_model sets it, each from its own goroutine, as updates run; under
// -race this is a data race unless both go through modelMu. The reply's
// reads run in a tight loop for as long as the writes do, and share no
// other lock with them, so every write meets reads.
func TestSetModel_TurnsReadTheModelWhileASetModelSetsIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureErrors(t)
	_ = captureInfo(t)
	dir, _ := modelConfigDir(t, "claude-haiku-4-5")
	b := modelBot(t, modelDB(t), dir)
	stub := newAnthropicStub(t, candleFarmStream())
	useAnthropicStub(b, stub)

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

	assert.Equal(t, fmt.Sprintf("claude-x-%d", n-1), b.model(), "the last /set_model's model")
	assert.Equal(t, b.model(), storedModel(t, b))
}

// Concurrent /set_models, one at a time (setModelMu): rounds of eight at
// once, some of them the config's own model, each leave memory with the
// model the row holds (the config's when it holds none), and the config
// file as it was.
func TestSetModel_ConcurrentSetModelsLeaveMemoryAndTheRowEqual(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureErrors(t)
	_ = captureInfo(t)
	dir, path := modelConfigDir(t, "claude-haiku-4-5")
	stat, err := os.Stat(path)
	require.NoError(t, err)
	db := modelDB(t)
	b := modelBot(t, db, dir)

	for r := range 20 {
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range 8 {
			model := fmt.Sprintf("claude-r%d-%d", r, i)
			if i%3 == 0 {
				model = "claude-haiku-4-5" // the config's: a clear
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				b.setModel("/set_model "+model, 123, func(string) {})
			}()
		}
		close(start)
		awaitGroup(t, &wg, "a round of /set_models")
		want := storedModel(t, b)
		if want == "" {
			want = "claude-haiku-4-5"
		}
		require.Equal(t, want, b.model(), "round %d: memory holds the row's model", r)
		require.Equal(t, want, modelBot(t, db, dir).model(), "round %d: and a restart runs it", r)
	}
	unchangedFile(t, path, modelConfig("claude-haiku-4-5"), stat.ModTime())
}

// preChoiceBotModel is a bot_models row as it was stored before a
// /set_model's choice was kept there.
type preChoiceBotModel struct {
	gorm.Model
	Identifier string `gorm:"uniqueIndex"`
	Name       string
	LastSeenAt *time.Time
}

func (preChoiceBotModel) TableName() string { return "bot_models" }

// The migration (AutoMigrate, as initDB runs it) adds chosen_model to an
// existing bot_models table, NULL in the rows it finds: such a bot starts
// on its config's model, and logs no override.
func TestMigration_TheChosenModelColumnIsAddedNULL(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	info := captureInfoLocked(t)
	db, err := openTestDB(t)
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&preChoiceBotModel{}))
	require.NoError(t, db.Create(&preChoiceBotModel{Identifier: "model_bot", Name: "model_bot"}).Error)

	require.NoError(t, db.AutoMigrate(schemaModels()...))
	require.NoError(t, createDefaultRoles(db))

	var nulls int64
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM bot_models WHERE identifier = 'model_bot' AND chosen_model IS NULL").Scan(&nulls).Error)
	assert.Equal(t, int64(1), nulls, "the old row reads NULL")
	dir, _ := modelConfigDir(t, "claude-haiku-4-5")
	b := modelBot(t, db, dir)
	assert.Equal(t, "claude-haiku-4-5", b.model())
	assert.Zero(t, overrideLogged(info.String()))
	assert.Contains(t, sendSetModel(b, "claude-x-1"), "stored for this bot")
	assert.Equal(t, "claude-x-1", storedModel(t, b))
}
