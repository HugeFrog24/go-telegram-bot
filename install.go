package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Install is the database's one install record: the marker every upload of
// this install's bots is named with (formatUploadFilename), and the
// reconcile looks for (reconcileUploads), so two installs that share an
// Anthropic workspace never take each other's uploads (ruling R-g): each
// database numbers its first bot 1, so a bot's ID tells no install from
// another. The marker is random, made once, on the first start against the
// database, and read back on every start after it; nothing of the config or
// its secrets goes into it. A copy of the database is the same install.
// (A database a build of H-B1 round 5 ran holds a kept_rows_blanked_at
// column too, which nothing reads or writes any more: scoped H-B1 r5 F1.)
type Install struct {
	ID        uint   `gorm:"primaryKey"`
	Marker    string `gorm:"not null"`
	CreatedAt time.Time
}

// installRecord is the ID of the one Install row.
const installRecord = 1

// installMarkerBytes is how many random bytes the marker holds: 16 hex
// digits.
const installMarkerBytes = 8

// installMarker is the database's install marker: made and stored on the
// first call against it, and read back on every call after it. Bots started
// side by side on one database all read the one stored (the insert of a
// second marker does nothing).
func installMarker(db *gorm.DB) (string, error) {
	random := make([]byte, installMarkerBytes)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("making the install marker: %w", err)
	}
	fresh := Install{ID: installRecord, Marker: hex.EncodeToString(random)}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&fresh).Error; err != nil {
		return "", fmt.Errorf("storing the install marker: %w", err)
	}
	var stored Install
	if err := db.Where("id = ?", installRecord).Take(&stored).Error; err != nil {
		return "", fmt.Errorf("reading the install marker: %w", err)
	}
	if stored.Marker == "" {
		return "", errors.New("the database's install marker is empty")
	}
	return stored.Marker, nil
}
