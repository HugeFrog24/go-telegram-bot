package main

import (
	"database/sql"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// dbLogLevel reads DB_LOG_LEVEL. The default is warn (GORM's own default):
// errors and slow queries only. "info" logs every statement, which is useful
// alone at a terminal and, in a deployed bot, writes each user message and
// reply into the container log twice over.
func dbLogLevel() logger.LogLevel {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("DB_LOG_LEVEL")))
	switch raw {
	case "", "warn", "warning":
		return logger.Warn
	case "silent":
		return logger.Silent
	case "error":
		return logger.Error
	case "info":
		return logger.Info
	default:
		InfoLogger.Printf("unknown DB_LOG_LEVEL %q; falling back to warn", raw)
		return logger.Warn
	}
}

// privateMode is the mode the bot gives its data directory (dir) or one of
// its database's files of mode old: its user's alone (0700, 0600) when others
// have any permission on it, else old itself, as a group's alone is
// someone's choice, or an access list's mask. It only takes bits away.
func privateMode(old uint32, dir bool) uint32 {
	switch {
	case old&0o007 == 0:
		return old
	case dir:
		return old & 0o700
	}
	return old & 0o600
}

func initDB() (*gorm.DB, error) {
	if err := os.MkdirAll("data", 0750); err != nil {
		return nil, fmt.Errorf("failed to create data directory: %w", err)
	}
	makeDataPrivate() // before the open below, never after it

	newLogger := logger.New(
		log.New(log.Writer(), "\r\n", log.LstdFlags),
		logger.Config{
			SlowThreshold: time.Second,
			LogLevel:      dbLogLevel(),
			Colorful:      false,
			// A missing row is routine here (the owner probe, a first-time
			// user), so it must not surface as an error once the level drops
			// below info.
			IgnoreRecordNotFoundError: true,
			// Log placeholders rather than inline values: a slow-query line
			// would otherwise carry the message text it was writing.
			ParameterizedQueries: true,
		},
	)

	db, err := openDB("data/bot.db", newLogger)
	if err != nil {
		return nil, err
	}

	err = db.AutoMigrate(schemaModels()...)
	if err != nil {
		return nil, fmt.Errorf("failed to migrate database schema: %w", err)
	}

	err = db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_bot_owner ON users (bot_id, is_owner) WHERE is_owner = 1;`).Error
	if err != nil {
		return nil, fmt.Errorf("failed to create unique index for bot owners: %w", err)
	}

	err = createDefaultRoles(db)
	if err != nil {
		return nil, err
	}

	if err := createDefaultScopes(db); err != nil {
		return nil, fmt.Errorf("createDefaultScopes: %w", err)
	}

	// What a process that ended uncleanly erased in its last minute is
	// still in the log.
	truncateAtStart(db)

	return db, nil
}

// openDB opens the SQLite database at path as the bot runs it: WAL, a busy
// timeout, foreign keys, secure delete, a bounded log, and one connection,
// logging through log (none given: GORM's silent logger).
//
// Secure delete has SQLite overwrite with zeros what a
// statement deletes, on its page and on a page it frees: a message deleted
// for good (a /clear_hard, a Business deletion, the retention sweep) leaves
// no copy of its text in the file. FAST would leave whole pages freed with
// their content, as the sweep frees them; the price of on is writing those
// pages. The write-ahead log keeps a copy until the maintenance loop
// truncates it (checkpointErased); every connection keeps it to
// journalSizeLimit. Content deleted before secure delete was on stays in
// the file's free pages until an operator runs VACUUM (README, Storage).
func openDB(path string, log ...logger.Interface) (*gorm.DB, error) {
	config := &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)}
	if len(log) > 0 {
		config.Logger = log[0]
	}
	dsn := fmt.Sprintf("%s?_journal_mode=WAL&_busy_timeout=%d&_foreign_keys=on&_secure_delete=on", path, dbBusyTimeout)
	connector, err := sqliteConnector(dsn, fmt.Sprintf("PRAGMA journal_size_limit = %d", journalSizeLimit))
	if err != nil {
		return nil, fmt.Errorf("failed to connect to database: %w", err)
	}
	db, err := gorm.Open(sqlite.New(sqlite.Config{Conn: sql.OpenDB(connector)}), config)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to database: %w", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("failed to get underlying sql.DB: %w", err)
	}
	sqlDB.SetMaxOpenConns(1)
	return db, nil
}

// chunkRows is how many rows one statement of a long write that runs on
// its own (dropStaleJournal, blankOldKeptRows) changes at most, and
// chunkRowsPerRun how many one run of it changes: neither ever holds the
// bot's only connection long while the bot polls, and
// what is left goes to the next run.
const (
	chunkRows       = deletionChunk
	chunkRowsPerRun = 20 * chunkRows
)

// inChunks changes rows chunkRows at a time: next reads the IDs of the
// next chunk's rows, in order, and change changes those rows, until a
// chunk is short, a statement fails, or chunkRowsPerRun rows are changed.
// It returns how many were, and more, set when it stopped at that bound.
func inChunks(next func() ([]uint, error), change func(ids []uint) error) (changed int64, more bool, err error) {
	for changed < chunkRowsPerRun {
		ids, err := next()
		if err == nil && len(ids) > 0 {
			err = change(slices.Compact(ids))
		}
		if err != nil {
			return changed, false, err
		}
		changed += int64(len(ids))
		if len(ids) < chunkRows {
			return changed, false, nil
		}
	}
	return changed, true, nil
}

// schemaModels are the models the database holds a table of.
func schemaModels() []any {
	return []any{&BotModel{}, &ConfigModel{}, &Message{}, &User{}, &Role{}, &Scope{}, &FileCleanup{}, &Install{}, &UploadJournal{}, &Video{}}
}

func createDefaultScopes(db *gorm.DB) error {
	all := []string{
		ScopeStatsViewOwn, ScopeStatsViewAny,
		ScopeHistoryClearOwn, ScopeHistoryClearAny,
		ScopeHistoryClearHardOwn, ScopeHistoryClearHardAny,
		ScopeModelSet, ScopeUserPromote, ScopeTTSUse,
	}
	for _, name := range all {
		if err := db.FirstOrCreate(&Scope{}, Scope{Name: name}).Error; err != nil {
			return fmt.Errorf("failed to create scope %s: %w", name, err)
		}
	}

	userScopes := []string{
		ScopeStatsViewOwn,
		ScopeHistoryClearOwn,
		ScopeHistoryClearHardOwn,
	}
	elevatedScopes := []string{
		ScopeStatsViewOwn, ScopeStatsViewAny,
		ScopeHistoryClearOwn, ScopeHistoryClearAny,
		ScopeHistoryClearHardOwn, ScopeHistoryClearHardAny,
		ScopeModelSet, ScopeUserPromote, ScopeTTSUse,
	}
	assignments := map[string][]string{
		"user":  userScopes,
		"admin": elevatedScopes,
		"owner": elevatedScopes,
	}
	for roleName, scopes := range assignments {
		var role Role
		if err := db.Where("name = ?", roleName).First(&role).Error; err != nil {
			return fmt.Errorf("role %s not found: %w", roleName, err)
		}
		var scopeModels []Scope
		if err := db.Where("name IN ?", scopes).Find(&scopeModels).Error; err != nil {
			return fmt.Errorf("failed to find scopes for %s: %w", roleName, err)
		}
		if err := db.Model(&role).Association("Scopes").Replace(scopeModels); err != nil {
			return fmt.Errorf("failed to assign scopes to %s: %w", roleName, err)
		}
	}
	return nil
}

func createDefaultRoles(db *gorm.DB) error {
	roles := []string{"user", "admin", "owner"}
	for _, roleName := range roles {
		var role Role
		if err := db.FirstOrCreate(&role, Role{Name: roleName}).Error; err != nil {
			ErrorLogger.Printf("Failed to create default role %s: %v", roleName, err)
			return fmt.Errorf("failed to create default role %s: %w", roleName, err)
		}
		InfoLogger.Printf("Created or confirmed default role: %s", roleName)
	}
	return nil
}
