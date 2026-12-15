package main

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	errOpenDB        = "Failed to open in-memory database: %v"
	errMigrateSchema = "Failed to migrate database schema: %v"
	errCreateRoles   = "Failed to create default roles: %v"
	errCreateScopes  = "Failed to create default scopes: %v"
	errCreateBot     = "Failed to create bot: %v"
)

func TestOwnerAssignment(t *testing.T) {
	initLoggers()

	db, err := openTestDB(t)
	if err != nil {
		t.Fatalf(errOpenDB, err)
	}

	err = db.AutoMigrate(schemaModels()...)
	if err != nil {
		t.Fatalf(errMigrateSchema, err)
	}

	err = createDefaultRoles(db)
	if err != nil {
		t.Fatalf(errCreateRoles, err)
	}
	if err := createDefaultScopes(db); err != nil {
		t.Fatalf(errCreateScopes, err)
	}

	config := BotConfig{
		ID:              "test_bot",
		TelegramToken:   "TEST_TELEGRAM_TOKEN",
		MemorySize:      10,
		MessagePerHour:  5,
		MessagePerDay:   10,
		TempBanDuration: "1m",
		SystemPrompts:   make(map[string]string),
		Active:          true,
		OwnerTelegramID: 111111111,
	}

	mockClock := &MockClock{
		currentTime: time.Now(),
	}

	mockTGClient := &MockTelegramClient{
		SendMessageFunc: func(ctx context.Context, params *bot.SendMessageParams) (*models.Message, error) {
			chatID, ok := params.ChatID.(int64)
			if !ok {
				return nil, fmt.Errorf("ChatID is not of type int64")
			}
			return &models.Message{ID: 1, Chat: models.Chat{ID: chatID}}, nil
		},
	}

	bot, err := NewBot(context.Background(), db, config, mockClock, mockTGClient)
	if err != nil {
		t.Fatalf(errCreateBot, err)
	}

	var owner User
	err = db.Where("telegram_id = ? AND bot_id = ? AND is_owner = ?", config.OwnerTelegramID, bot.botID, true).First(&owner).Error
	if err != nil {
		t.Fatalf("Owner was not created: %v", err)
	}

	_, err = bot.getOrCreateUser(222222222, "AnotherOwner", true)
	if err == nil {
		t.Fatalf("Expected error when creating a second owner, but got none")
	}

	expectedErrorMsg := "an owner already exists for this bot"
	if err.Error() != expectedErrorMsg {
		t.Fatalf("Unexpected error message: %v", err)
	}

	regularUser, err := bot.getOrCreateUser(333333333, "RegularUser", false)
	if err != nil {
		t.Fatalf("Failed to create regular user: %v", err)
	}

	if regularUser.Role.Name != "user" {
		t.Fatalf("Expected role 'user', got '%s'", regularUser.Role.Name)
	}

	_, err = bot.getOrCreateUser(333333333, "AdminUser", true)
	if err == nil {
		t.Fatalf("Expected error when changing existing user to owner, but got none")
	}

	expectedErrorMsg = "cannot change existing user to owner"
	if err.Error() != expectedErrorMsg {
		t.Fatalf("Unexpected error message: %v", err)
	}

}

func TestPromoteUserToAdmin(t *testing.T) {
	initLoggers()

	db, err := openTestDB(t)
	if err != nil {
		t.Fatalf(errOpenDB, err)
	}

	err = db.AutoMigrate(schemaModels()...)
	if err != nil {
		t.Fatalf(errMigrateSchema, err)
	}

	err = createDefaultRoles(db)
	if err != nil {
		t.Fatalf(errCreateRoles, err)
	}
	if err := createDefaultScopes(db); err != nil {
		t.Fatalf(errCreateScopes, err)
	}

	config := BotConfig{
		ID:              "test_bot",
		TelegramToken:   "TEST_TELEGRAM_TOKEN",
		MemorySize:      10,
		MessagePerHour:  5,
		MessagePerDay:   10,
		TempBanDuration: "1m",
		SystemPrompts:   make(map[string]string),
		Active:          true,
		OwnerTelegramID: 111111111,
	}

	mockClock := &MockClock{currentTime: time.Now()}
	mockTGClient := &MockTelegramClient{}

	bot, err := NewBot(context.Background(), db, config, mockClock, mockTGClient)
	if err != nil {
		t.Fatalf(errCreateBot, err)
	}

	owner, err := bot.getOrCreateUser(config.OwnerTelegramID, "OwnerUser", true)
	if err != nil {
		t.Fatalf("Failed to create owner: %v", err)
	}

	regularUser, err := bot.getOrCreateUser(444444444, "RegularUser", false)
	if err != nil {
		t.Fatalf("Failed to create regular user: %v", err)
	}

	err = bot.promoteUserToAdmin(context.Background(), owner.TelegramID, regularUser.TelegramID)
	if err != nil {
		t.Fatalf("Failed to promote user to admin: %v", err)
	}

	promotedUser, err := bot.getOrCreateUser(444444444, "RegularUser", false)
	if err != nil {
		t.Fatalf("Failed to get promoted user: %v", err)
	}

	if promotedUser.Role.Name != "admin" {
		t.Fatalf("Expected role 'admin', got '%s'", promotedUser.Role.Name)
	}
}

// I-2: a promotion sets the new admin's commands on its caller's context
// (a test's here: no command promotes today), bounded by
// telegramInitTimeout: the call's context carries the caller's values, has
// a deadline within that bound, and ends as the caller's does.
func TestPromoteUserToAdmin_ItsCommandsGoOnTheCallersContextBounded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := setupBotForTest(t, 123)
	const target = int64(7777)
	_, err := b.getOrCreateUser(target, "target", false)
	require.NoError(t, err)
	type callerKey struct{}
	caller, cancel := context.WithCancel(context.WithValue(t.Context(), callerKey{}, "the handler's"))
	defer cancel()
	var (
		calls    int
		value    any
		deadline time.Time
		bounded  bool
		ended    bool
	)
	tg.SetMyCommandsFunc = func(ctx context.Context, params *bot.SetMyCommandsParams) (bool, error) {
		calls++
		value = ctx.Value(callerKey{})
		deadline, bounded = ctx.Deadline()
		if scope, ok := params.Scope.(*models.BotCommandScopeChat); assert.True(t, ok) {
			assert.Equal(t, target, scope.ChatID)
		}
		cancel() // the caller ends while the call runs
		select {
		case <-ctx.Done():
			ended = true
		case <-time.After(time.Second):
		}
		return true, nil
	}
	start := time.Now()
	require.NoError(t, b.promoteUserToAdmin(caller, 123, target))
	require.Equal(t, 1, calls)
	assert.Equal(t, "the handler's", value, "the caller's context")
	require.True(t, bounded, "a deadline")
	assert.False(t, deadline.After(time.Now().Add(telegramInitTimeout)), "within telegramInitTimeout")
	assert.False(t, deadline.Before(start.Add(telegramInitTimeout-time.Second)), "telegramInitTimeout, not less")
	assert.True(t, ended, "the call ends as its caller does")
}

func TestGetOrCreateUser(t *testing.T) {
	initLoggers()

	db, err := openTestDB(t)
	if err != nil {
		t.Fatalf(errOpenDB, err)
	}

	err = db.AutoMigrate(schemaModels()...)
	if err != nil {
		t.Fatalf(errMigrateSchema, err)
	}

	err = createDefaultRoles(db)
	if err != nil {
		t.Fatalf(errCreateRoles, err)
	}
	if err := createDefaultScopes(db); err != nil {
		t.Fatalf(errCreateScopes, err)
	}

	mockClock := &MockClock{
		currentTime: time.Date(2023, 10, 1, 0, 0, 0, 0, time.UTC),
	}

	config := BotConfig{
		ID:              "bot1",
		MemorySize:      10,
		MessagePerHour:  5,
		MessagePerDay:   10,
		TempBanDuration: "1m",
		SystemPrompts:   make(map[string]string),
		TelegramToken:   "YOUR_TELEGRAM_BOT_TOKEN",
		OwnerTelegramID: 123456789,
	}

	mockTGClient := &MockTelegramClient{
		SendMessageFunc: func(ctx context.Context, params *bot.SendMessageParams) (*models.Message, error) {
			chatID, ok := params.ChatID.(int64)
			if !ok {
				return nil, fmt.Errorf("ChatID is not of type int64")
			}
			return &models.Message{ID: 1, Chat: models.Chat{ID: chatID}}, nil
		},
	}

	bot, err := NewBot(context.Background(), db, config, mockClock, mockTGClient)
	if err != nil {
		t.Fatalf(errCreateBot, err)
	}

	var owner User
	err = db.Where("telegram_id = ? AND bot_id = ? AND is_owner = ?", config.OwnerTelegramID, bot.botID, true).First(&owner).Error
	if err != nil {
		t.Fatalf("Owner was not created: %v", err)
	}

	_, err = bot.getOrCreateUser(222222222, "AnotherOwner", true)
	if err == nil {
		t.Fatalf("Expected error when creating a second owner, but got none")
	}

	newUser, err := bot.getOrCreateUser(987654321, "TestUser", false)
	if err != nil {
		t.Fatalf("Failed to create a new user: %v", err)
	}

	var userInDB User
	err = db.Where("telegram_id = ?", newUser.TelegramID).First(&userInDB).Error
	if err != nil {
		t.Fatalf("New user was not created in the database: %v", err)
	}

	existingUser, err := bot.getOrCreateUser(987654321, "TestUser", false)
	if err != nil {
		t.Fatalf("Failed to get existing user: %v", err)
	}

	if existingUser.ID != userInDB.ID {
		t.Fatalf("Expected to get the existing user, but got a different user")
	}
}
