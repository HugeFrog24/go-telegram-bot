package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"golang.org/x/time/rate"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestHandleUpdate_NewChat(t *testing.T) {
	db := setupTestDB(t)
	mockClock := &MockClock{
		currentTime: time.Now(),
	}

	config := BotConfig{
		ID:              "test_bot",
		OwnerTelegramID: 123,
		TelegramToken:   "test_token",
		MemorySize:      10,
		MessagePerHour:  5,
		MessagePerDay:   10,
		TempBanDuration: "1h",
		SystemPrompts:   make(map[string]string),
		Active:          true,
	}

	mockTgClient := &MockTelegramClient{}

	botModel := &BotModel{
		Identifier: config.ID,
		Name:       config.ID,
	}
	err := db.Create(botModel).Error
	assert.NoError(t, err)

	configModel := &ConfigModel{
		BotID:           botModel.ID,
		MemorySize:      config.MemorySize,
		MessagePerHour:  config.MessagePerHour,
		MessagePerDay:   config.MessagePerDay,
		TempBanDuration: config.TempBanDuration,
		SystemPrompts:   "{}",
		TelegramToken:   config.TelegramToken,
		Active:          config.Active,
	}
	err = db.Create(configModel).Error
	assert.NoError(t, err)

	b, err := NewBot(db, config, mockClock, mockTgClient)
	assert.NoError(t, err)
	useAnthropicStub(b, newAnthropicStub(t, candleFarmStream()))

	testCases := []struct {
		name       string
		userID     int64
		wantSubstr string
	}{
		{
			name:       "Owner First Message",
			userID:     123,
			wantSubstr: "Open the Farm tab.",
		},
		{
			name:       "Regular User First Message",
			userID:     456,
			wantSubstr: "Open the Farm tab.",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockTgClient.SendMessageFunc = func(ctx context.Context, params *bot.SendMessageParams) (*models.Message, error) {
				assert.Equal(t, tc.userID, params.ChatID)
				assert.Contains(t, params.Text, tc.wantSubstr)
				return &models.Message{}, nil
			}

			update := &models.Update{
				Message: &models.Message{
					Chat: models.Chat{ID: tc.userID},
					From: &models.User{
						ID:       tc.userID,
						Username: "testuser",
					},
					Text: "Hello",
				},
			}

			b.handleUpdate(context.Background(), nil, update)

			var storedMsg Message
			err := db.Where("chat_id = ? AND user_id = ? AND text = ?", tc.userID, tc.userID, "Hello").First(&storedMsg).Error
			assert.NoError(t, err)

			var respMsg Message
			err = db.Where("chat_id = ? AND is_user = ?", tc.userID, false).
				Order("timestamp DESC").
				First(&respMsg).Error
			assert.NoError(t, err)
			assert.Contains(t, respMsg.Text, tc.wantSubstr)
		})
	}
}

func TestClearChatHistory(t *testing.T) {
	db := setupTestDB(t)
	mockClock := &MockClock{
		currentTime: time.Now(),
	}

	config := BotConfig{
		ID:              "test_bot",
		OwnerTelegramID: 123,
		TelegramToken:   "test_token",
		MemorySize:      10,
		MessagePerHour:  5,
		MessagePerDay:   10,
		TempBanDuration: "1h",
		SystemPrompts:   make(map[string]string),
		Active:          true,
	}

	mockTgClient := &MockTelegramClient{}

	botModel := &BotModel{
		Identifier: config.ID,
		Name:       config.ID,
	}
	err := db.Create(botModel).Error
	assert.NoError(t, err)

	configModel := &ConfigModel{
		BotID:           botModel.ID,
		MemorySize:      config.MemorySize,
		MessagePerHour:  config.MessagePerHour,
		MessagePerDay:   config.MessagePerDay,
		TempBanDuration: config.TempBanDuration,
		SystemPrompts:   "{}",
		TelegramToken:   config.TelegramToken,
		Active:          config.Active,
	}
	err = db.Create(configModel).Error
	assert.NoError(t, err)

	b, err := NewBot(db, config, mockClock, mockTgClient)
	assert.NoError(t, err)

	ownerID := int64(123)
	adminID := int64(456)
	regularUserID := int64(789)
	nonExistentUserID := int64(999)
	chatID := int64(1000)

	adminRole, err := b.getRoleByName("admin")
	assert.NoError(t, err)

	adminUser := User{
		BotID:      b.botID,
		TelegramID: adminID,
		Username:   "admin",
		RoleID:     adminRole.ID,
		Role:       adminRole,
		IsOwner:    false,
	}
	err = db.Create(&adminUser).Error
	assert.NoError(t, err)

	regularRole, err := b.getRoleByName("user")
	assert.NoError(t, err)
	regularUser := User{
		BotID:      b.botID,
		TelegramID: regularUserID,
		Username:   "regular",
		RoleID:     regularRole.ID,
		Role:       regularRole,
		IsOwner:    false,
	}
	err = db.Create(&regularUser).Error
	assert.NoError(t, err)

	for _, userID := range []int64{ownerID, adminID, regularUserID} {
		for i := 0; i < 5; i++ {
			message := Message{
				BotID:     b.botID,
				ChatID:    userID,
				UserID:    userID,
				Username:  "test",
				UserRole:  "user",
				Text:      "Test message",
				Timestamp: time.Now(),
				IsUser:    true,
			}
			err = db.Create(&message).Error
			assert.NoError(t, err)
		}
	}

	testCases := []struct {
		name           string
		currentUserID  int64
		targetUserID   int64
		hardDelete     bool
		expectedError  bool
		expectedCount  int64
		expectedMsg    string
		targetChatID   int64
		businessConnID string
	}{
		{
			name:          "Owner clears own history",
			currentUserID: ownerID,
			targetUserID:  ownerID,
			hardDelete:    false,
			expectedError: false,
			expectedCount: 0,
			expectedMsg:   "Your chat history has been cleared.",
		},
		{
			name:          "Admin clears own history",
			currentUserID: adminID,
			targetUserID:  adminID,
			hardDelete:    false,
			expectedError: false,
			expectedCount: 0,
			expectedMsg:   "Your chat history has been cleared.",
		},
		{
			name:          "Regular user clears own history",
			currentUserID: regularUserID,
			targetUserID:  regularUserID,
			hardDelete:    false,
			expectedError: false,
			expectedCount: 0,
			expectedMsg:   "Your chat history has been cleared.",
		},
		{
			name:          "Owner clears admin's history",
			currentUserID: ownerID,
			targetUserID:  adminID,
			hardDelete:    false,
			expectedError: false,
			expectedCount: 0,
			expectedMsg:   "Chat history for user @admin (ID: 456) has been cleared.",
		},
		{
			name:          "Admin clears regular user's history",
			currentUserID: adminID,
			targetUserID:  regularUserID,
			hardDelete:    false,
			expectedError: false,
			expectedCount: 0,
			expectedMsg:   "Chat history for user @regular (ID: 789) has been cleared.",
		},
		{
			name:          "Regular user attempts to clear admin's history",
			currentUserID: regularUserID,
			targetUserID:  adminID,
			hardDelete:    false,
			expectedError: true,
			expectedCount: 5,
			expectedMsg:   "Permission denied. Only admins and owners can clear other users' histories.",
		},
		{
			name:          "Admin attempts to clear non-existent user's history",
			currentUserID: adminID,
			targetUserID:  nonExistentUserID,
			hardDelete:    false,
			expectedError: true,
			expectedCount: 5,
			expectedMsg:   "User with ID 999 not found.",
		},
		{
			name:          "Owner hard deletes regular user's history",
			currentUserID: ownerID,
			targetUserID:  regularUserID,
			hardDelete:    true,
			expectedError: false,
			expectedCount: 0,
			expectedMsg:   "Chat history for user @regular (ID: 789) has been cleared.",
		},
		{
			name:          "Admin clears regular user's history scoped to non-matching chat",
			currentUserID: adminID,
			targetUserID:  regularUserID,
			targetChatID:  int64(9999),
			hardDelete:    false,
			expectedError: false,
			expectedCount: 5,
			expectedMsg:   "Chat history for user @regular (ID: 789) has been cleared.",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name != "Owner hard deletes regular user's history" {
				err = db.Where("user_id = ?", tc.targetUserID).Delete(&Message{}).Error
				assert.NoError(t, err)

				for i := 0; i < 5; i++ {
					message := Message{
						BotID:     b.botID,
						ChatID:    chatID,
						UserID:    tc.targetUserID,
						Username:  "test",
						UserRole:  "user",
						Text:      "Test message",
						Timestamp: time.Now(),
						IsUser:    true,
					}
					err = db.Create(&message).Error
					assert.NoError(t, err)
				}
			}

			var sentMessage string
			mockTgClient.SendMessageFunc = func(ctx context.Context, params *bot.SendMessageParams) (*models.Message, error) {
				sentMessage = params.Text
				return &models.Message{}, nil
			}

			b.clearChatHistory(context.Background(), replyTarget{chatID: chatID, businessConnectionID: tc.businessConnID}, profile{id: tc.currentUserID}, tc.targetUserID, tc.targetChatID, tc.hardDelete, 0)

			assert.Equal(t, tc.expectedMsg, sentMessage)

			var count int64
			if tc.hardDelete {
				db.Unscoped().Model(&Message{}).Where("user_id = ? AND chat_id = ?", tc.targetUserID, chatID).Count(&count)
			} else {
				db.Model(&Message{}).Where("user_id = ? AND chat_id = ?", tc.targetUserID, chatID).Count(&count)
			}
			assert.Equal(t, tc.expectedCount, count)
		})
	}
}

func TestStatsCommand(t *testing.T) {
	db := setupTestDB(t)
	mockClock := &MockClock{
		currentTime: time.Now(),
	}

	config := BotConfig{
		ID:              "test_bot",
		OwnerTelegramID: 123,
		TelegramToken:   "test_token",
		MemorySize:      10,
		MessagePerHour:  5,
		MessagePerDay:   10,
		TempBanDuration: "1h",
		SystemPrompts:   make(map[string]string),
		Active:          true,
	}

	mockTgClient := &MockTelegramClient{}

	botModel := &BotModel{
		Identifier: config.ID,
		Name:       config.ID,
	}
	err := db.Create(botModel).Error
	assert.NoError(t, err)

	configModel := &ConfigModel{
		BotID:           botModel.ID,
		MemorySize:      config.MemorySize,
		MessagePerHour:  config.MessagePerHour,
		MessagePerDay:   config.MessagePerDay,
		TempBanDuration: config.TempBanDuration,
		SystemPrompts:   "{}",
		TelegramToken:   config.TelegramToken,
		Active:          config.Active,
	}
	err = db.Create(configModel).Error
	assert.NoError(t, err)

	b, err := NewBot(db, config, mockClock, mockTgClient)
	assert.NoError(t, err)

	ownerID := int64(123)
	adminID := int64(456)
	regularUserID := int64(789)
	chatID := int64(1000)

	adminRole, err := b.getRoleByName("admin")
	assert.NoError(t, err)

	adminUser := User{
		BotID:      b.botID,
		TelegramID: adminID,
		Username:   "admin",
		RoleID:     adminRole.ID,
		Role:       adminRole,
		IsOwner:    false,
	}
	err = db.Create(&adminUser).Error
	assert.NoError(t, err)

	regularRole, err := b.getRoleByName("user")
	assert.NoError(t, err)
	regularUser := User{
		BotID:      b.botID,
		TelegramID: regularUserID,
		Username:   "regular",
		RoleID:     regularRole.ID,
		Role:       regularRole,
		IsOwner:    false,
	}
	err = db.Create(&regularUser).Error
	assert.NoError(t, err)

	for _, userID := range []int64{ownerID, adminID, regularUserID} {
		for i := 0; i < 5; i++ {
			userMessage := Message{
				BotID:     b.botID,
				ChatID:    chatID,
				UserID:    userID,
				Username:  "test",
				UserRole:  "user",
				Text:      "Test message",
				Timestamp: time.Now(),
				IsUser:    true,
			}
			err = db.Create(&userMessage).Error
			assert.NoError(t, err)

			botMessage := Message{
				BotID:     b.botID,
				ChatID:    chatID,
				UserID:    0,
				Username:  "AI Assistant",
				UserRole:  "assistant",
				Text:      "Test response",
				Timestamp: time.Now(),
				IsUser:    false,
			}
			err = db.Create(&botMessage).Error
			assert.NoError(t, err)
		}
	}

	testCases := []struct {
		name           string
		command        string
		currentUserID  int64
		expectedError  bool
		expectedMsg    string
		businessConnID string
	}{
		{
			name:          "Global stats",
			command:       "/stats",
			currentUserID: regularUserID,
			expectedError: false,
			expectedMsg:   "📊 Bot Statistics:",
		},
		{
			name:          "User requests own stats",
			command:       "/stats user",
			currentUserID: regularUserID,
			expectedError: false,
			expectedMsg:   "👤 User Statistics for @regular (ID: 789):",
		},
		{
			name:          "Admin requests another user's stats",
			command:       "/stats user 789",
			currentUserID: adminID,
			expectedError: false,
			expectedMsg:   "👤 User Statistics for @regular (ID: 789):",
		},
		{
			name:          "Owner requests another user's stats",
			command:       "/stats user 456",
			currentUserID: ownerID,
			expectedError: false,
			expectedMsg:   "👤 User Statistics for @admin (ID: 456):",
		},
		{
			name:          "Regular user attempts to request another user's stats",
			command:       "/stats user 456",
			currentUserID: regularUserID,
			expectedError: true,
			expectedMsg:   "Permission denied. Only admins and owners can view other users' statistics.",
		},
		{
			name:          "User provides invalid user ID format",
			command:       "/stats user abc",
			currentUserID: adminID,
			expectedError: true,
			expectedMsg:   "Invalid user ID format. Usage: /stats user [user_id]",
		},
		{
			name:          "User provides invalid command format",
			command:       "/stats invalid",
			currentUserID: adminID,
			expectedError: true,
			expectedMsg:   "Invalid command format. Usage: /stats or /stats user [user_id]",
		},
		{
			name:          "User requests non-existent user's stats",
			command:       "/stats user 999",
			currentUserID: adminID,
			expectedError: true,
			expectedMsg:   "Sorry, I couldn't retrieve statistics for user ID 999.",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var sentMessage string
			mockTgClient.SendMessageFunc = func(ctx context.Context, params *bot.SendMessageParams) (*models.Message, error) {
				sentMessage = params.Text
				return &models.Message{}, nil
			}

			update := &models.Update{
				Message: &models.Message{
					Chat: models.Chat{ID: chatID},
					From: &models.User{
						ID:       tc.currentUserID,
						Username: getUsernameByID(tc.currentUserID),
					},
					Text: tc.command,
					Entities: []models.MessageEntity{
						{
							Type:   "bot_command",
							Offset: 0,
							Length: 6,
						},
					},
				},
			}

			b.handleUpdate(context.Background(), nil, update)

			assert.Contains(t, sentMessage, tc.expectedMsg)
		})
	}
}

func getUsernameByID(id int64) string {
	switch id {
	case 123:
		return "owner"
	case 456:
		return "admin"
	case 789:
		return "regular"
	default:
		return "unknown"
	}
}

// openTestDB opens an in-memory database for the test, closed when the test
// ends: one left open per test kept every row of every test in memory, gigabytes
// over a long -count run.
func openTestDB(t *testing.T) (*gorm.DB, error) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		return nil, err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db, nil
}

func setupTestDB(t *testing.T) *gorm.DB {
	db, err := openTestDB(t)
	if err != nil {
		t.Fatalf("Failed to open test database: %v", err)
	}

	err = db.AutoMigrate(schemaModels()...)
	if err != nil {
		t.Fatalf("Failed to migrate database schema: %v", err)
	}

	err = createDefaultRoles(db)
	if err != nil {
		t.Fatalf("Failed to create default roles: %v", err)
	}
	if err := createDefaultScopes(db); err != nil {
		t.Fatalf("Failed to create default scopes: %v", err)
	}

	return db
}

// testShopID is the business account whose connections test Business chats
// come through.
const testShopID = int64(4242)

func setupBotForTest(t *testing.T, ownerID int64) (*Bot, *MockTelegramClient) {
	t.Helper()
	db := setupTestDB(t)
	mockClock := &MockClock{currentTime: time.Now()}
	config := BotConfig{
		ID:              "test_bot",
		OwnerTelegramID: ownerID,
		TelegramToken:   "test_token",
		MemorySize:      10,
		MessagePerHour:  5,
		MessagePerDay:   10,
		TempBanDuration: "1h",
		Model:           "claude-haiku-4-5",
		SystemPrompts:   make(map[string]string),
		Active:          true,
	}
	// Business chats in tests come through connections the test shop made,
	// which the bot serves (B8).
	config.Business = &BusinessConfig{AllowedConnectionUsers: []int64{testShopID}}
	mockTgClient := &MockTelegramClient{}
	mockTgClient.GetBusinessConnectionFunc = func(_ context.Context, p *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		id, _ := p.BusinessConnectionID.(string)
		return &models.BusinessConnection{ID: id, User: models.User{ID: testShopID}, IsEnabled: true,
			Rights: &models.BusinessBotRights{CanReply: true, CanDeleteSentMessages: true}}, nil
	}
	botModel := &BotModel{Identifier: config.ID, Name: config.ID}
	assert.NoError(t, db.Create(botModel).Error)
	assert.NoError(t, db.Create(&ConfigModel{
		BotID:           botModel.ID,
		MemorySize:      config.MemorySize,
		MessagePerHour:  config.MessagePerHour,
		MessagePerDay:   config.MessagePerDay,
		TempBanDuration: config.TempBanDuration,
		SystemPrompts:   "{}",
		TelegramToken:   config.TelegramToken,
		Active:          config.Active,
	}).Error)
	b, err := NewBot(db, config, mockClock, mockTgClient)
	assert.NoError(t, err)
	if b != nil {
		// Telegram's time, as getMe's answer gives it at startup.
		b.noteServerTime(mockClock.Now())
		b.lookupBackoff = 5 * time.Millisecond // a failed connection lookup's retries
		// The inline Files deletes at no pace (the process's is shared by
		// every test): a test of the pace sets its own.
		b.inlinePace = rate.NewLimiter(rate.Inf, 1)
		// The video store in a directory of the test's own, never the
		// repository's data/videos.
		b.videoRoot = filepath.Join(t.TempDir(), "videos")
		t.Cleanup(func() { stopPendingTimers(b) })
	}
	return b, mockTgClient
}

// stopPendingTimers cancels every intake and album timer b still holds. A
// debounce window armed by a finished test would otherwise fire later in the
// run and drive a turn against that test's mocks.
func stopPendingTimers(b *Bot) {
	b.intakeBuffersMu.Lock()
	chats := make([]convKey, 0, len(b.intakeBuffers))
	for k := range b.intakeBuffers {
		chats = append(chats, k)
	}
	b.intakeBuffersMu.Unlock()
	for _, chatID := range chats {
		b.cancelIntake(chatID)
	}

	// A late album timer finds its entry gone and does nothing.
	b.albumBuffersMu.Lock()
	defer b.albumBuffersMu.Unlock()
	for mediaGroupID, album := range b.albumBuffers {
		if album.timer != nil {
			album.timer.Stop()
		}
		if album.release != nil {
			album.release()
		}
		delete(b.albumBuffers, mediaGroupID)
	}
}

func TestAnthropicErrorResponse(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)

	adminRole, err := b.getRoleByName("admin")
	assert.NoError(t, err)
	assert.NoError(t, b.db.Create(&User{
		BotID: b.botID, TelegramID: 456, Username: "admin",
		RoleID: adminRole.ID, Role: adminRole,
	}).Error)

	userRole, err := b.getRoleByName("user")
	assert.NoError(t, err)
	assert.NoError(t, b.db.Create(&User{
		BotID: b.botID, TelegramID: 789, Username: "regular",
		RoleID: userRole.ID, Role: userRole,
	}).Error)

	modelErr := fmt.Errorf("%w: claude-haiku-4-5", ErrModelNotFound)
	otherErr := errors.New("network error")

	tests := []struct {
		name        string
		err         error
		userID      int64
		wantSubstr  string
		wantMissing string
	}{
		{
			name:       "owner receives actionable model-not-found message",
			err:        modelErr,
			userID:     123,
			wantSubstr: "/set_model",
		},
		{
			name:       "admin receives actionable model-not-found message",
			err:        modelErr,
			userID:     456,
			wantSubstr: "/set_model",
		},
		{
			name:        "regular user receives generic message for model-not-found",
			err:         modelErr,
			userID:      789,
			wantSubstr:  "I'm sorry",
			wantMissing: "/set_model",
		},
		{
			name:        "owner receives elevated detail for non-API error",
			err:         otherErr,
			userID:      123,
			wantSubstr:  "Anthropic call failed:",
			wantMissing: "I'm sorry",
		},
		{
			name:        "regular user receives generic message for non-model error",
			err:         otherErr,
			userID:      789,
			wantSubstr:  "I'm sorry",
			wantMissing: "Anthropic call failed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := b.anthropicErrorReplyIn(replyTarget{chatID: tc.userID}, tc.err, tc.userID)
			assert.Contains(t, resp, tc.wantSubstr)
			if tc.wantMissing != "" {
				assert.NotContains(t, resp, tc.wantMissing)
			}
		})
	}
}

func TestSetModelCommand(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, mockTgClient := setupBotForTest(t, 123)

	tempDir, err := os.MkdirTemp("", "set_model_cmd_test")
	assert.NoError(t, err)
	defer func() { _ = os.RemoveAll(tempDir) }()

	configPath := filepath.Join(tempDir, "config.json")
	initialJSON := `{"id":"test_bot","telegram_token":"test_token","model":"claude-haiku-4-5","messages_per_hour":5,"messages_per_day":10}`
	assert.NoError(t, os.WriteFile(configPath, []byte(initialJSON), 0600))
	b.config.ConfigFilePath = configPath

	adminRole, err := b.getRoleByName("admin")
	assert.NoError(t, err)
	assert.NoError(t, b.db.Create(&User{
		BotID: b.botID, TelegramID: 456, Username: "admin",
		RoleID: adminRole.ID, Role: adminRole,
	}).Error)
	userRole, err := b.getRoleByName("user")
	assert.NoError(t, err)
	assert.NoError(t, b.db.Create(&User{
		BotID: b.botID, TelegramID: 789, Username: "regular",
		RoleID: userRole.ID, Role: userRole,
	}).Error)

	chatID := int64(1000)

	assert.NoError(t, b.db.Create(&Message{
		BotID: b.botID, ChatID: chatID, UserID: 789, Username: "regular",
		UserRole: "user", Text: "hello", IsUser: true,
	}).Error)

	makeUpdate := func(userID int64, text string, cmdLen int) *models.Update {
		return &models.Update{
			Message: &models.Message{
				Chat: models.Chat{ID: chatID},
				From: &models.User{ID: userID, Username: getUsernameByID(userID)},
				Text: text,
				Entities: []models.MessageEntity{
					{Type: "bot_command", Offset: 0, Length: cmdLen},
				},
			},
		}
	}

	tests := []struct {
		name       string
		userID     int64
		text       string
		wantSubstr string
	}{
		{
			name:       "regular user is denied",
			userID:     789,
			text:       "/set_model claude-sonnet-4-6",
			wantSubstr: "Permission denied",
		},
		{
			name:       "admin missing argument shows usage",
			userID:     456,
			text:       "/set_model",
			wantSubstr: "Usage:",
		},
		{
			name:       "owner missing argument shows usage",
			userID:     123,
			text:       "/set_model",
			wantSubstr: "Usage:",
		},
		{
			name:       "admin sets model successfully",
			userID:     456,
			text:       "/set_model claude-sonnet-4-6",
			wantSubstr: "✅",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var sentMessage string
			mockTgClient.SendMessageFunc = func(ctx context.Context, params *bot.SendMessageParams) (*models.Message, error) {
				sentMessage = params.Text
				return &models.Message{}, nil
			}
			b.handleUpdate(context.Background(), nil, makeUpdate(tc.userID, tc.text, 10))
			assert.Contains(t, sentMessage, tc.wantSubstr)
		})
	}

	t.Run("model change persisted in memory and on disk", func(t *testing.T) {
		assert.Equal(t, "claude-sonnet-4-6", string(b.config.Model))
		data, err := os.ReadFile(configPath)
		assert.NoError(t, err)
		assert.Contains(t, string(data), `"claude-sonnet-4-6"`)
	})
}

func TestHasScope(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const ownerID int64 = 100
	b, _ := setupBotForTest(t, ownerID)

	adminRole, err := b.getRoleByName("admin")
	assert.NoError(t, err)
	assert.NoError(t, b.db.Create(&User{
		BotID: b.botID, TelegramID: 200, Username: "admin_user",
		RoleID: adminRole.ID, Role: adminRole,
	}).Error)

	userRole, err := b.getRoleByName("user")
	assert.NoError(t, err)
	assert.NoError(t, b.db.Create(&User{
		BotID: b.botID, TelegramID: 300, Username: "regular_user",
		RoleID: userRole.ID, Role: userRole,
	}).Error)

	tests := []struct {
		name   string
		userID int64
		scope  string
		want   bool
	}{
		{"owner bypass: model:set", ownerID, ScopeModelSet, true},
		{"owner bypass: stats:view:any", ownerID, ScopeStatsViewAny, true},
		{"admin: model:set", 200, ScopeModelSet, true},
		{"admin: stats:view:any", 200, ScopeStatsViewAny, true},
		{"admin: history:clear:any", 200, ScopeHistoryClearAny, true},
		{"user: model:set denied", 300, ScopeModelSet, false},
		{"user: stats:view:any denied", 300, ScopeStatsViewAny, false},
		{"user: history:clear:any denied", 300, ScopeHistoryClearAny, false},
		{"user: stats:view:own allowed", 300, ScopeStatsViewOwn, true},
		{"user: history:clear:own allowed", 300, ScopeHistoryClearOwn, true},
		{"unknown telegram_id", 999, ScopeModelSet, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, b.hasScope(tc.userID, tc.scope))
		})
	}
}

func TestParseClearArgs(t *testing.T) {
	cases := []struct {
		name         string
		command      string
		parts        []string
		wantUser     int64
		wantChat     int64
		wantErrReply string
	}{
		{name: "no arguments", command: "/clear", parts: []string{"/clear"}},
		{name: "user only", command: "/clear", parts: []string{"/clear", "42"}, wantUser: 42},
		{name: "user and chat", command: "/clear", parts: []string{"/clear", "42", "-100"}, wantUser: 42, wantChat: -100},
		{
			name: "bad user id", command: "/clear", parts: []string{"/clear", "x"},
			wantErrReply: "Invalid user ID format. Usage: /clear [user_id] [chat_id]",
		},
		{
			name: "bad chat id names the hard command", command: "/clear_hard", parts: []string{"/clear_hard", "42", "y"},
			wantErrReply: "Invalid chat ID format. Usage: /clear_hard [user_id] [chat_id]",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			user, chat, errReply := parseClearArgs(tc.command, tc.parts)
			assert.Equal(t, tc.wantUser, user)
			assert.Equal(t, tc.wantChat, chat)
			assert.Equal(t, tc.wantErrReply, errReply)
		})
	}
}
