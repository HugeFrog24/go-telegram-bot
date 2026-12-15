package main

// HC2-2: /set_model keeps its choice in the database, in the bot's row
// (bot_models.chosen_model), never in the config file. The config's model is
// the default, and a stored choice overrides it, at startup and after each
// /set_model (loadModel, under modelMu); a /set_model of the config's own
// model clears the choice, so a later edit of the config's model takes
// effect at the next start. The reply says what happened: stored, cleared,
// or, when the database did not take it, nothing changed. Each test loads a
// config file of its own, as main does (loadConfigDir), and checks the file
// is never written. Round 2: the row keeps the config's model the choice
// was made over (chosen_over), and a start whose config's model is another,
// or is not recorded, clears the choice, warned once (dropStaleChoice); an
// override is a warning; and an argument that is not a model ID is refused,
// with nothing stored. Round 3: the clear warning quotes the choice and
// the models; and the config's own model is taken before the pattern.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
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
	b, err := NewBot(context.Background(), db, configs[0], &MockClock{currentTime: time.Now()}, &MockTelegramClient{})
	require.NoError(t, err)
	t.Cleanup(func() { stopPendingTimers(b) })
	return b
}

// storedModel is the choice the bot's row holds, "" for NULL.
func storedModel(t *testing.T, b *Bot) string {
	t.Helper()
	return storedColumn(t, b, "chosen_model")
}

// storedOver is the config's model the bot's row says its choice was made
// over, "" for NULL.
func storedOver(t *testing.T, b *Bot) string {
	t.Helper()
	return storedColumn(t, b, "chosen_over")
}

// storedColumn is column of the bot's row, "" for NULL.
func storedColumn(t *testing.T, b *Bot, column string) string {
	t.Helper()
	var value *string
	require.NoError(t, b.db.Raw("SELECT "+column+" FROM bot_models WHERE id = ?", b.botID).Scan(&value).Error)
	if value == nil {
		return ""
	}
	return *value
}

// captureWarningsLocked sends WarnLogger to a buffer a test may read while
// goroutines log, for the test's length.
func captureWarningsLocked(t *testing.T) *lockedBuffer {
	t.Helper()
	logged := &lockedBuffer{}
	prev := WarnLogger
	WarnLogger = log.New(logged, "", 0)
	t.Cleanup(func() { WarnLogger = prev })
	return logged
}

// clearedLogged counts the startup warnings of a stored choice cleared as
// the config's model is not the one it was made over.
func clearedLogged(logs string) int {
	return strings.Count(logs, "the stored /set_model choice")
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

// overrideLogged counts the startup warnings of a stored choice overriding
// the config's model.
func overrideLogged(logs string) int {
	return strings.Count(logs, "a /set_model's choice stored in the database, overrides the config's model")
}

// A /set_model stores its choice in the bot's row, and the bot uses it at
// once (the next request asks for it) and after a restart, whose log says
// once which model overrides which. The config file is never written.
func TestSetModel_TheChoiceIsStoredAndOutlivesARestart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	info := captureWarningsLocked(t)
	_ = captureInfoLocked(t)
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
	assert.Equal(t, "claude-haiku-4-5", storedOver(t, b), "made over the config's model")
	_, err = askStubbedModel(t, b, (&sinkRecorder{}).sinks(false))
	require.NoError(t, err)
	assert.Equal(t, "claude-x-1", requestModel(t, stub, 0), "the next request asks for it")
	unchangedFile(t, path, modelConfig("claude-haiku-4-5"), stat.ModTime())

	again := modelBot(t, db, dir)
	assert.Equal(t, "claude-x-1", again.model(), "a restart keeps the choice")
	assert.Equal(t, 1, overrideLogged(info.String()), "one warning: %s", info.String())
	assert.Zero(t, clearedLogged(info.String()), "the config's model is the one the choice was made over")
	assert.Contains(t, info.String(), "[model_bot] model claude-x-1, a /set_model's choice stored in the database, overrides the config's model claude-haiku-4-5 (/set_model claude-haiku-4-5 goes back to it)")
	unchangedFile(t, path, modelConfig("claude-haiku-4-5"), stat.ModTime())
}

// A /set_model of the config's own model clears the stored choice, so a
// later edit of the config's model takes effect at the next start; so does
// such an edit while a choice is stored, made over the model the edit
// replaced (round 2: the startup warning names the choice and both models).
func TestSetModel_TheConfigsOwnModelClearsTheChoice(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	info := captureWarningsLocked(t)
	_ = captureInfoLocked(t)
	_ = captureErrors(t)
	dir, path := modelConfigDir(t, "claude-haiku-4-5")
	db := modelDB(t)
	b := modelBot(t, db, dir)

	require.Contains(t, sendSetModel(b, "claude-x-1"), "stored for this bot")
	reply := sendSetModel(b, "claude-haiku-4-5")
	assert.Equal(t, "✅ Model set to `claude-haiku-4-5`, the config file's own: the stored choice is cleared, so the config file's model applies from now on.", reply)
	assert.Equal(t, "claude-haiku-4-5", b.model())
	assert.Empty(t, storedModel(t, b), "the row holds NULL")
	assert.Empty(t, storedOver(t, b), "and NULL for the model it was made over")

	require.NoError(t, os.WriteFile(path, modelConfig("claude-sonnet-5-5"), 0o600)) // the operator edits the config's model
	again := modelBot(t, db, dir)
	assert.Equal(t, "claude-sonnet-5-5", again.model(), "the edit takes effect")
	assert.Zero(t, overrideLogged(info.String()))

	require.Contains(t, sendSetModel(again, "claude-x-2"), "stored for this bot")
	require.NoError(t, os.WriteFile(path, modelConfig("claude-opus-5-5"), 0o600))
	third := modelBot(t, db, dir)
	assert.Equal(t, "claude-opus-5-5", third.model(), "the edit clears the choice made over the model it replaced")
	assert.Empty(t, storedModel(t, third))
	assert.Empty(t, storedOver(t, third))
	assert.Equal(t, `[model_bot] the stored /set_model choice "claude-x-2", made over the config's model "claude-sonnet-5-5", is cleared: the config's model is now "claude-opus-5-5", and applies`+"\n",
		info.String(), "one warning, and no override")
}

// A choice made over the config's model as it is stays across restarts,
// one override warned at each; the first start after an edit of the
// config's model clears it, warned once, naming the choice and both
// models, and the edited model runs, from then on, with no warning more
// (HC2-2 round 2).
func TestSetModel_AnEditOfTheConfigsModelClearsTheChoice(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	warns := captureWarningsLocked(t)
	_ = captureInfoLocked(t)
	_ = captureErrors(t)
	dir, path := modelConfigDir(t, "claude-haiku-4-5")
	db := modelDB(t)
	require.Contains(t, sendSetModel(modelBot(t, db, dir), "claude-x-1"), "stored for this bot")

	for i := range 2 {
		b := modelBot(t, db, dir)
		assert.Equal(t, "claude-x-1", b.model(), "restart %d, the config unchanged: the choice stays", i)
		assert.Equal(t, "claude-x-1", storedModel(t, b))
		assert.Equal(t, "claude-haiku-4-5", storedOver(t, b))
	}
	assert.Equal(t, 2, overrideLogged(warns.String()))
	assert.Zero(t, clearedLogged(warns.String()))

	require.NoError(t, os.WriteFile(path, modelConfig("claude-sonnet-5-5"), 0o600))
	before := warns.String()
	b := modelBot(t, db, dir)
	assert.Equal(t, "claude-sonnet-5-5", b.model(), "the edit applies")
	assert.Empty(t, storedModel(t, b), "the choice is cleared")
	assert.Empty(t, storedOver(t, b))
	assert.Equal(t, `[model_bot] the stored /set_model choice "claude-x-1", made over the config's model "claude-haiku-4-5", is cleared: the config's model is now "claude-sonnet-5-5", and applies`+"\n",
		strings.TrimPrefix(warns.String(), before))

	before = warns.String()
	assert.Equal(t, "claude-sonnet-5-5", modelBot(t, db, dir).model())
	assert.Equal(t, before, warns.String(), "nothing more to warn of")
}

// A choice whose row records no model it was made over (NULL: stored
// before chosen_over was) is cleared at the next start, as an edit's is,
// whatever the config's model: the warning says it was not recorded
// (HC2-2 round 2).
func TestSetModel_AChoiceMadeOverNoRecordedModelIsCleared(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	warns := captureWarningsLocked(t)
	_ = captureInfoLocked(t)
	_ = captureErrors(t)
	dir, _ := modelConfigDir(t, "claude-haiku-4-5")
	db := modelDB(t)
	b := modelBot(t, db, dir)
	require.NoError(t, db.Exec("UPDATE bot_models SET chosen_model = 'claude-x-1', chosen_over = NULL WHERE id = ?", b.botID).Error)

	again := modelBot(t, db, dir)
	assert.Equal(t, "claude-haiku-4-5", again.model())
	assert.Empty(t, storedModel(t, again))
	assert.Equal(t, `[model_bot] the stored /set_model choice "claude-x-1", made over the config's model (not recorded), is cleared: the config's model is now "claude-haiku-4-5", and applies`+"\n",
		warns.String())
}

// The clear warning quotes the choice and both models (%q, HC2-2 round
// 3): a choice stored before modelIDPattern, holding a terminal escape and
// a new line that starts a forged log line, and a model it was made over
// holding the same, are written escaped, in one line, at the first start.
func TestSetModel_AClearedChoiceIsLoggedAsOneQuotedLine(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	warns := captureWarningsLocked(t)
	_ = captureInfoLocked(t)
	_ = captureErrors(t)
	dir, _ := modelConfigDir(t, "claude-haiku-4-5")
	db := modelDB(t)
	b := modelBot(t, db, dir)
	legacy := "x\x1b[2J\n2026/12/03 12:00:00 [INFO] FORGED-LOG-LINE"
	for _, c := range []struct {
		over any
		want string
	}{
		{nil, `[model_bot] the stored /set_model choice "x\x1b[2J\n2026/12/03 12:00:00 [INFO] FORGED-LOG-LINE", made over the config's model (not recorded), is cleared: the config's model is now "claude-haiku-4-5", and applies`},
		{"old\x1b[0m\nmodel", `[model_bot] the stored /set_model choice "x\x1b[2J\n2026/12/03 12:00:00 [INFO] FORGED-LOG-LINE", made over the config's model "old\x1b[0m\nmodel", is cleared: the config's model is now "claude-haiku-4-5", and applies`},
	} {
		require.NoError(t, db.Exec("UPDATE bot_models SET chosen_model = ?, chosen_over = ? WHERE id = ?", legacy, c.over, b.botID).Error)
		before := warns.String()
		again := modelBot(t, db, dir)
		assert.Equal(t, "claude-haiku-4-5", again.model())
		assert.Empty(t, storedModel(t, again), "the choice is cleared")
		logged := strings.TrimPrefix(warns.String(), before)
		assert.Equal(t, c.want+"\n", logged)
		assert.Equal(t, 1, strings.Count(logged, "\n"), "one line")
		assert.NotContains(t, logged, "\x1b", "no escape character")
	}
}

// The config's own model is taken before the pattern (HC2-2 round 3):
// with a config's model modelIDPattern refuses (vendor/claude-x, a
// gateway's form), a /set_model of another model is stored over it, and a
// /set_model of vendor/claude-x clears the choice, the reply saying so,
// and the config's model runs; another argument with a '/' is still
// refused. The config file is never written.
func TestSetModel_TheConfigsModelIsTakenBeforeThePattern(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureWarningsLocked(t)
	info := captureInfoLocked(t)
	_ = captureErrors(t)
	dir, path := modelConfigDir(t, "vendor/claude-x")
	stat, err := os.Stat(path)
	require.NoError(t, err)
	require.False(t, modelIDPattern.MatchString("vendor/claude-x"), "outside the pattern")
	db := modelDB(t)
	b := modelBot(t, db, dir)
	require.Equal(t, "vendor/claude-x", b.model())

	require.Contains(t, sendSetModel(b, "claude-x-1"), "stored for this bot")
	assert.Equal(t, "claude-x-1", b.model())
	assert.Equal(t, "vendor/claude-x", storedOver(t, b))

	assert.Equal(t, "✅ Model set to `vendor/claude-x`, the config file's own: the stored choice is cleared, so the config file's model applies from now on.",
		sendSetModel(b, "vendor/claude-x"))
	assert.Equal(t, "vendor/claude-x", b.model())
	assert.Empty(t, storedModel(t, b), "the choice is cleared")
	assert.Empty(t, storedOver(t, b))
	assert.Contains(t, info.String(), "[model_bot] model vendor/claude-x, the config's, by user 123: the stored choice is cleared")

	assert.Contains(t, sendSetModel(b, "vendor/claude-y"), "that is not a model ID", "another argument with a '/'")
	assert.Equal(t, "vendor/claude-x", b.model())
	assert.Empty(t, storedModel(t, b), "nothing stored")
	unchangedFile(t, path, modelConfig("vendor/claude-x"), stat.ModTime())
	assert.Equal(t, "vendor/claude-x", modelBot(t, db, dir).model(), "a restart runs the config's model")
}

// The config's own model is taken whatever spaces it holds (HC2-2 round
// 4): the argument and the config's model are compared after
// strings.Fields, one space between their words, so a config's model with
// a space at its end (claude-x ), one inside (claude x) or a no-break
// space inside is typed back as /set_model claude-x or /set_model claude
// x, and as the stored reply writes it. Each clears the choice: the row
// holds NULL, and the bot runs the model as the file writes it. The
// config file is never written.
func TestSetModel_TheConfigsModelIsTakenWhateverSpacesItHolds(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureWarningsLocked(t)
	_ = captureInfoLocked(t)
	_ = captureErrors(t)
	for _, c := range []struct{ model, typed string }{
		{"claude-x ", "claude-x"},
		{"claude x", "claude x"},
		{"claude\u00a0x", "claude x"},
	} {
		dir, path := modelConfigDir(t, c.model)
		stat, err := os.Stat(path)
		require.NoError(t, err)
		db := modelDB(t)
		b := modelBot(t, db, dir)
		require.Equal(t, c.model, b.configModel, "%q", c.model)

		stored := sendSetModel(b, "claude-x-1")
		require.Contains(t, stored, "stored for this bot", "%q", c.model)
		require.Equal(t, c.model, storedOver(t, b), "%q", c.model)
		_, back, found := strings.Cut(stored, "`/set_model ")
		back, _, _ = strings.Cut(back, "` goes back")
		require.True(t, found, "%q", stored)
		for _, typed := range []string{c.typed, back} {
			require.Contains(t, sendSetModel(b, "claude-x-1"), "stored for this bot", "%q", c.model)
			assert.Equal(t, "✅ Model set to `"+c.model+"`, the config file's own: the stored choice is cleared, so the config file's model applies from now on.",
				sendSetModel(b, typed), "config %q, /set_model %q", c.model, typed)
			var row BotModel
			require.NoError(t, db.Select("chosen_model", "chosen_over").Where("id = ?", b.botID).Take(&row).Error)
			assert.Nil(t, row.ChosenModel, "config %q, /set_model %q: the row holds NULL", c.model, typed)
			assert.Nil(t, row.ChosenOver, "config %q, /set_model %q", c.model, typed)
			assert.Equal(t, c.model, b.model(), "config %q, /set_model %q: the model as the file writes it", c.model, typed)
		}
		unchangedFile(t, path, modelConfig(c.model), stat.ModTime())
	}
}

// A /set_model whose argument is not one model ID (modelIDPattern) is
// refused, and nothing changes: no row written, the model in memory kept.
// The log gives the argument's length alone. Each refused form: a space in
// it (two words), a quote, 129 bytes, a leading '-', a backtick, a letter
// outside ASCII. The forms the API and the clouds use pass, 128 bytes
// included (HC2-2 round 2).
func TestSetModel_AnArgumentThatIsNotAModelIDIsRefused(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	info := captureInfoLocked(t)
	errs := captureErrors(t)
	dir, path := modelConfigDir(t, "claude-haiku-4-5")
	stat, err := os.Stat(path)
	require.NoError(t, err)
	db := modelDB(t)
	b := modelBot(t, db, dir)
	require.Contains(t, sendSetModel(b, "claude-x-1"), "stored for this bot")

	refusal := "❌ Nothing changed: that is not a model ID. A model ID is ASCII letters, digits, `.`, `-`, `_`, `:` and `@`, starts with a letter or a digit, and is at most 128 bytes. Usage: /set_model <model-id>"
	for _, arg := range []string{"MARK claude", `MARK"claude`, "MARK" + strings.Repeat("a", 125), "-MARK", "MARK`x`", "MARKé"} {
		assert.Equal(t, refusal, sendSetModel(b, arg), "%q", arg)
		assert.Equal(t, "claude-x-1", b.model(), "%q", arg)
		assert.Equal(t, "claude-x-1", storedModel(t, b), "%q: nothing stored", arg)
		assert.Equal(t, "claude-haiku-4-5", storedOver(t, b))
		assert.Contains(t, info.String(), fmt.Sprintf("[model_bot] /set_model by user 123 refused: its argument (%d bytes) is not a model ID", len(arg)))
	}
	assert.Contains(t, info.String(), "its argument (129 bytes)")
	assert.NotContains(t, info.String()+errs.String(), "MARK", "no argument in the log")

	for _, model := range []string{"claude-opus-5-5", "anthropic.claude-sonnet-5-5-v1:0", "claude-sonnet-5-5@20261001", "Claude_5.5", strings.Repeat("a", 128)} {
		assert.Contains(t, sendSetModel(b, model), "stored for this bot", model)
		assert.Equal(t, model, storedModel(t, b))
	}
	unchangedFile(t, path, modelConfig("claude-haiku-4-5"), stat.ModTime())
}

// A /set_model of the config's own model that clears the choice, but whose
// read-back fails, says the choice is cleared, never that the model is
// stored, and names the model memory keeps until the restart (scoped F4).
func TestSetModel_AClearWhoseReadBackFailsSaysCleared(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureInfo(t)
	errs := captureErrors(t)
	dir, _ := modelConfigDir(t, "claude-haiku-4-5")
	db := modelDB(t)
	b := modelBot(t, db, dir)
	require.Contains(t, sendSetModel(b, "claude-x-1"), "stored for this bot")

	stop := failOn(t, db, "query")
	reply := sendSetModel(b, "claude-haiku-4-5")
	stop()

	assert.Equal(t, "⚠️ The stored choice is cleared, so the config file's model `claude-haiku-4-5` applies, but reading it back failed: the bot uses `claude-x-1` until it restarts.", reply)
	assert.NotContains(t, reply, "stored for")
	assert.Equal(t, "claude-x-1", b.model(), "memory kept")
	assert.Empty(t, storedModel(t, b), "the row holds NULL")
	assert.Contains(t, errs.String(), "[model_bot] /set_model by user 123: the choice cleared, but reading the bot's model: disk I/O error")
	assert.Equal(t, "claude-haiku-4-5", modelBot(t, db, dir).model(), "the next start runs the config's model")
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
	assert.Equal(t, "claude-haiku-4-5", storedOver(t, b))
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

// roundOneBotModel is a bot_models row as round 1 of HC2-2 stored it: its
// choice, and no record of the model it was made over.
type roundOneBotModel struct {
	gorm.Model
	Identifier  string `gorm:"uniqueIndex"`
	Name        string
	LastSeenAt  *time.Time
	ChosenModel *string
}

func (roundOneBotModel) TableName() string { return "bot_models" }

// The migration (AutoMigrate, as initDB runs it) adds chosen_model and
// chosen_over to an existing bot_models table, NULL in the rows it finds:
// such a bot starts on its config's model, and logs no override, nor any
// clear; a /set_model then stores both.
func TestMigration_TheChosenModelColumnIsAddedNULL(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	info := captureWarningsLocked(t)
	_ = captureInfoLocked(t)
	db, err := openTestDB(t)
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&preChoiceBotModel{}))
	require.NoError(t, db.Create(&preChoiceBotModel{Identifier: "model_bot", Name: "model_bot"}).Error)

	require.NoError(t, db.AutoMigrate(schemaModels()...))
	require.NoError(t, createDefaultRoles(db))

	var nulls int64
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM bot_models WHERE identifier = 'model_bot' AND chosen_model IS NULL AND chosen_over IS NULL").Scan(&nulls).Error)
	assert.Equal(t, int64(1), nulls, "the old row reads NULL in both")
	dir, _ := modelConfigDir(t, "claude-haiku-4-5")
	b := modelBot(t, db, dir)
	assert.Equal(t, "claude-haiku-4-5", b.model())
	assert.Empty(t, info.String(), "no override, no clear")
	assert.Contains(t, sendSetModel(b, "claude-x-1"), "stored for this bot")
	assert.Equal(t, "claude-x-1", storedModel(t, b))
	assert.Equal(t, "claude-haiku-4-5", storedOver(t, b))
}

// The migration adds chosen_over to a table round 1 made, NULL in its
// rows: a choice round 1 stored, its model unrecorded, is cleared at the
// first start, warned once, and the config's model runs (HC2-2 round 2).
func TestMigration_ARoundOneChoiceIsClearedAtTheFirstStart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	warns := captureWarningsLocked(t)
	_ = captureInfoLocked(t)
	db, err := openTestDB(t)
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&roundOneBotModel{}))
	chosen := "claude-x-1"
	require.NoError(t, db.Create(&roundOneBotModel{Identifier: "model_bot", Name: "model_bot", ChosenModel: &chosen}).Error)

	require.NoError(t, db.AutoMigrate(schemaModels()...))
	require.NoError(t, createDefaultRoles(db))

	var rows int64
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM bot_models WHERE identifier = 'model_bot' AND chosen_model = 'claude-x-1' AND chosen_over IS NULL").Scan(&rows).Error)
	assert.Equal(t, int64(1), rows, "the choice kept, the model it was made over NULL")
	dir, _ := modelConfigDir(t, "claude-haiku-4-5")
	b := modelBot(t, db, dir)
	assert.Equal(t, "claude-haiku-4-5", b.model())
	assert.Empty(t, storedModel(t, b))
	assert.Equal(t, `[model_bot] the stored /set_model choice "claude-x-1", made over the config's model (not recorded), is cleared: the config's model is now "claude-haiku-4-5", and applies`+"\n",
		warns.String())
}
