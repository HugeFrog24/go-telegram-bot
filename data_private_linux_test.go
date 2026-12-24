//go:build linux

package main

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// As the bot starts, what an earlier version left open to every account of
// the host, data/ and the database's files, becomes its user's alone, before
// SQLite opens the database.

// dataDir makes data/ of mode dir in a new directory, the test's own from
// then on, with files, by name, of the modes given.
func dataDir(t *testing.T, dir fs.FileMode, files map[string]fs.FileMode) {
	t.Helper()
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("data", 0o700))
	for name, mode := range files {
		path := filepath.Join("data", name)
		require.NoError(t, os.WriteFile(path, nil, 0o600))
		require.NoError(t, os.Chmod(path, mode)) // past the umask
	}
	require.NoError(t, os.Chmod("data", dir))
}

// modeOf is path's permissions, a link not followed.
func modeOf(t *testing.T, path string) fs.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	return info.Mode().Perm()
}

func TestMakeDataPrivate_WhatOthersCouldRead(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	dataDir(t, 0o755, map[string]fs.FileMode{"bot.db": 0o644, "bot.db-wal": 0o644, "bot.db-shm": 0o664, "bot.db-journal": 0o604, "backup.db": 0o644})
	info, warned := captureInfo(t), captureWarnings(t)

	makeDataPrivate()

	assert.Equal(t, fs.FileMode(0o700), modeOf(t, "data"))
	for _, name := range []string{"bot.db", "bot.db-wal", "bot.db-shm", "bot.db-journal"} {
		assert.Equal(t, fs.FileMode(0o600), modeOf(t, "data/"+name), name)
	}
	assert.Equal(t, fs.FileMode(0o644), modeOf(t, "data/backup.db"), "no file of the database's")
	assert.Equal(t, 5, strings.Count(info.String(), "\n"), "a line for each: %s", info.String())
	assert.Contains(t, info.String(), "data made private to the bot's user: mode 0700, was 0755")
	assert.Contains(t, info.String(), "data/bot.db-shm made private to the bot's user: mode 0600, was 0664")
	assert.Empty(t, warned.String())

	info.Reset()
	makeDataPrivate()
	assert.Empty(t, info.String(), "nothing is left to do at the next start")
}

func TestMakeDataPrivate_AGroupsAccessIsLeft(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	dataDir(t, 0o750, map[string]fs.FileMode{"bot.db": 0o640, "bot.db-wal": 0o660})
	info, warned := captureInfo(t), captureWarnings(t)
	makeDataPrivate()
	assert.Equal(t, fs.FileMode(0o750), modeOf(t, "data"))
	assert.Equal(t, fs.FileMode(0o640), modeOf(t, "data/bot.db"))
	assert.Equal(t, fs.FileMode(0o660), modeOf(t, "data/bot.db-wal"))
	assert.Empty(t, info.String()+warned.String())
}

// data/ may be a link the operator made, whose directory is made private; a
// database file that is a link, a pipe or a directory is not touched, nor
// waited for, and is one warning.
func TestMakeDataPrivate_LinksAndOtherFiles(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("elsewhere", 0o700))
	require.NoError(t, os.Chmod("elsewhere", 0o755))
	require.NoError(t, os.Symlink("elsewhere", "data"))
	require.NoError(t, os.WriteFile("target", nil, 0o600))
	require.NoError(t, os.Chmod("target", 0o644))
	require.NoError(t, os.Symlink("../target", "data/bot.db"))
	require.NoError(t, unix.Mkfifo("data/bot.db-wal", 0o600))
	require.NoError(t, os.Chmod("data/bot.db-wal", 0o666))
	require.NoError(t, os.Mkdir("data/bot.db-shm", 0o700))
	require.NoError(t, os.Chmod("data/bot.db-shm", 0o755))
	info, warned := captureInfo(t), captureWarnings(t)

	makeDataPrivate()

	assert.Equal(t, fs.FileMode(0o700), modeOf(t, "elsewhere"))
	assert.Equal(t, fs.FileMode(0o644), modeOf(t, "target"))
	assert.Equal(t, fs.FileMode(0o666), modeOf(t, "data/bot.db-wal"))
	assert.Equal(t, fs.FileMode(0o755), modeOf(t, "data/bot.db-shm"))
	assert.Equal(t, 1, strings.Count(info.String(), "\n"), info.String())
	assert.Equal(t, 3, strings.Count(warned.String(), "could not be made private"), warned.String())
	assert.Equal(t, 3, strings.Count(warned.String(), "\n"), warned.String())
}

// What the bot's user does not own is left as it is, with a warning, though
// root could change it.
func TestMakeDataPrivate_WhatTheBotDoesNotOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	if os.Geteuid() != 0 {
		t.Skip("needs root, to give files to another user")
	}
	dataDir(t, 0o755, map[string]fs.FileMode{"bot.db": 0o644, "bot.db-wal": 0o600})
	for _, path := range []string{"data", "data/bot.db", "data/bot.db-wal"} {
		require.NoError(t, os.Chown(path, 4242, 4242))
	}
	info, warned := captureInfo(t), captureWarnings(t)
	makeDataPrivate()
	assert.Equal(t, fs.FileMode(0o755), modeOf(t, "data"))
	assert.Equal(t, fs.FileMode(0o644), modeOf(t, "data/bot.db"))
	assert.Empty(t, info.String())
	assert.Equal(t, 2, strings.Count(warned.String(), "owned by uid 4242"), warned.String())
	assert.Equal(t, 2, strings.Count(warned.String(), "\n"), "the file closed to others is none: %s", warned.String())
}

// initDB makes the files private and opens the database: the -wal and -shm
// SQLite then makes are private too, and the locks it takes are kept (another
// process finds the database in use).
func TestMakeDataPrivate_AsTheDatabaseIsOpened(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	dataDir(t, 0o755, map[string]fs.FileMode{"bot.db": 0o644})
	info := captureInfo(t)
	db, err := initDB()
	require.NoError(t, err)
	t.Cleanup(func() { closeDB(db) })
	assert.Equal(t, fs.FileMode(0o700), modeOf(t, "data"))
	for _, name := range []string{"bot.db", "bot.db-wal", "bot.db-shm"} {
		assert.Equal(t, fs.FileMode(0o600), modeOf(t, "data/"+name), name)
	}
	assert.Contains(t, info.String(), "data/bot.db made private")

	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not on PATH: the locks are not looked at from another process")
	}
	tx := db.Begin()
	require.NoError(t, tx.Error)
	t.Cleanup(func() { tx.Rollback() })
	require.NoError(t, tx.Exec("CREATE TABLE lock_probe (x INTEGER)").Error)
	out, err := exec.Command(sqlite, "data/bot.db", "BEGIN IMMEDIATE").CombinedOutput() // #nosec G204 -- fixed arguments
	assert.Error(t, err)
	assert.Contains(t, string(out), "locked")
}
