package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// testStandIns are harmless tools played by the test binary itself: put on
// PATH under one of these names (a symlink to the test binary), it runs the
// function instead of the tests. sandbox_linux_test.go fills it.
var testStandIns = map[string]func(args []string) int{}

func TestMain(m *testing.M) {
	// The test binary is also the media sandbox helper: newToolCmd re-execs
	// /proc/self/exe, which here is this binary (see main).
	if len(os.Args) > 1 && os.Args[1] == mediaSandboxArg {
		os.Exit(runMediaSandbox(os.Args[2:]))
	}
	if run, ok := testStandIns[filepath.Base(os.Args[0])]; ok {
		// A stand-in runs under the tool's task cap (RLIMIT_NPROC): a Go
		// runtime with a P for each of many CPUs could start more threads
		// than the cap leaves, and dies when one cannot start.
		runtime.GOMAXPROCS(2)
		os.Exit(run(os.Args[1:]))
	}
	initLoggers()
	// Not the disk the tests run on, which may be nearly full itself, or a
	// small tmpfs.
	readVideoDisk = func(string) (diskSpace, error) { return diskSpace{free: 1 << 40, total: 1 << 41}, nil }
	os.Exit(runIsolated(m))
}

// runIsolated runs the tests cut off from every real API (isolateFromRealAPIs)
// and fails the run if any test tried to leave this machine.
func runIsolated(m *testing.M) int {
	cleanup, err := isolateFromRealAPIs()
	if err != nil {
		fmt.Fprintln(os.Stderr, "test isolation:", err)
		return 1
	}
	defer cleanup()
	code := m.Run()
	if n := blockedRequests.Load(); n > 0 {
		fmt.Fprintln(os.Stderr, "test isolation:", n, "request(s) to another machine were blocked")
		if code == 0 {
			code = 1
		}
	}
	return code
}

func TestBotConfig_UnmarshalJSON(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	jsonData := `{
		"id": "bot123",
		"telegram_token": "token123",
		"memory_size": 1024,
		"messages_per_hour": 10,
		"messages_per_day": 100,
		"temp_ban_duration": "1h",
		"model": "claude-v1",
		"temperature": 0.7,
		"system_prompts": {"welcome": "Hello!"},
		"active": true,
		"owner_telegram_id": 123456789,
		"anthropic_api_key": "api_key_123"
	}`

	var config BotConfig
	if err := json.Unmarshal([]byte(jsonData), &config); err != nil {
		t.Fatalf("Failed to unmarshal JSON: %v", err)
	}

	expectedModel := "claude-v1"
	if config.Model != expectedModel {
		t.Errorf("Expected model %s, got %s", expectedModel, config.Model)
	}

	expectedID := "bot123"
	if config.ID != expectedID {
		t.Errorf("Expected ID %s, got %s", expectedID, config.ID)
	}

}

func TestValidateConfigPath(t *testing.T) {
	execDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("Failed to get current directory: %v", err)
	}

	tests := []struct {
		name      string
		configDir string
		filename  string
		wantErr   bool
	}{
		{
			name:      "Valid Path",
			configDir: execDir,
			filename:  "config.json",
			wantErr:   false,
		},
		{
			name:      "Invalid Extension",
			configDir: execDir,
			filename:  "config.yaml",
			wantErr:   true,
		},
		{
			name:      "Path Traversal",
			configDir: execDir,
			filename:  "../config.json",
			wantErr:   true,
		},
		{
			name:      "Absolute Path Outside",
			configDir: execDir,
			filename:  "/etc/passwd",
			wantErr:   true,
		},
		{
			name:      "Nested Valid Path",
			configDir: execDir,
			filename:  "subdir/config.json",
			wantErr:   false,
		},
	}

	subDir := filepath.Join(execDir, "subdir")
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatalf("Failed to create subdir: %v", err)
	}
	defer func() {
		if err := os.RemoveAll(subDir); err != nil {
			t.Errorf("Failed to remove test subdirectory: %v", err)
		}
	}()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configDir := tt.configDir
			filename := tt.filename
			if tt.name == "Nested Valid Path" {
				configDir = subDir
			}
			_, err := validateConfigPath(configDir, filename)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateConfigPath() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestLoadConfig(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "config_test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer func() {
		if err := os.RemoveAll(tempDir); err != nil {
			t.Errorf("Failed to remove temp directory: %v", err)
		}
	}()

	validConfig := `{
		"id": "bot123",
		"telegram_token": "token123",
		"memory_size": 1024,
		"messages_per_hour": 10,
		"messages_per_day": 100,
		"temp_ban_duration": "1h",
		"model": "claude-v1",
		"temperature": 0.7,
		"system_prompts": {"welcome": "Hello!"},
		"active": true,
		"owner_telegram_id": 123456789,
		"anthropic_api_key": "api_key_123"
	}`

	invalidConfig := `{
		"id": "bot123",
		"telegram_token": "token123",
		"memory_size": "should be int",
		"model": "claude-v1"
	}`

	validPath := filepath.Join(tempDir, "valid_config.json")
	if err := os.WriteFile(validPath, []byte(validConfig), 0644); err != nil {
		t.Fatalf("Failed to write valid config: %v", err)
	}

	invalidPath := filepath.Join(tempDir, "invalid_config.json")
	if err := os.WriteFile(invalidPath, []byte(invalidConfig), 0644); err != nil {
		t.Fatalf("Failed to write invalid config: %v", err)
	}

	tests := []struct {
		name      string
		filename  string
		wantErr   bool
		expectID  string
		expectErr string
	}{
		{
			name:     "Load Valid Config",
			filename: validPath,
			wantErr:  false,
			expectID: "bot123",
		},
		{
			name:      "Load Invalid Config",
			filename:  invalidPath,
			wantErr:   true,
			expectErr: "failed to decode JSON",
		},
		{
			name:      "Non-existent File",
			filename:  filepath.Join(tempDir, "nonexistent.json"),
			wantErr:   true,
			expectErr: "failed to open config file",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, err := loadConfig(tt.filename)
			if (err != nil) != tt.wantErr {
				t.Errorf("loadConfig() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr && err != nil && tt.expectErr != "" {
				if !contains(err.Error(), tt.expectErr) {
					t.Errorf("loadConfig() error = %v, expected to contain %v", err, tt.expectErr)
				}
				return
			}
			if config.ID != tt.expectID {
				t.Errorf("Expected ID %s, got %s", tt.expectID, config.ID)
			}
		})
	}
}

func TestValidateConfig(t *testing.T) {
	tests := []struct {
		name          string
		config        BotConfig
		ids           map[string]bool
		tokens        map[string]bool
		wantErr       bool
		expectedError string
	}{
		{
			name: "Valid Config",
			config: BotConfig{
				ID:              "bot123",
				TelegramToken:   "token123",
				Model:           "claude-v1",
				Active:          true,
				OwnerTelegramID: 123456789,
				MessagePerHour:  10,
				MessagePerDay:   100,
			},
			ids:     make(map[string]bool),
			tokens:  make(map[string]bool),
			wantErr: false,
		},
		{
			name: "Missing ID",
			config: BotConfig{
				TelegramToken: "token123",
				Model:         "claude-v1",
				Active:        true,
			},
			ids:           make(map[string]bool),
			tokens:        make(map[string]bool),
			wantErr:       true,
			expectedError: "missing 'id' field",
		},
		{
			name: "Duplicate ID",
			config: BotConfig{
				ID:            "bot123",
				TelegramToken: "token123",
				Model:         "claude-v1",
				Active:        true,
			},
			ids:           map[string]bool{"bot123": true},
			tokens:        make(map[string]bool),
			wantErr:       true,
			expectedError: "duplicate bot id",
		},
		{
			name: "Missing Telegram Token",
			config: BotConfig{
				ID:     "bot123",
				Model:  "claude-v1",
				Active: true,
			},
			ids:           make(map[string]bool),
			tokens:        make(map[string]bool),
			wantErr:       true,
			expectedError: "missing 'telegram_token' field",
		},
		{
			name: "Duplicate Telegram Token",
			config: BotConfig{
				ID:            "bot123",
				TelegramToken: "token123",
				Model:         "claude-v1",
				Active:        true,
			},
			ids:           make(map[string]bool),
			tokens:        map[string]bool{"token123": true},
			wantErr:       true,
			expectedError: "duplicate telegram_token",
		},
		{
			name: "Missing Model",
			config: BotConfig{
				ID:            "bot123",
				TelegramToken: "token123",
				Active:        true,
			},
			ids:           make(map[string]bool),
			tokens:        make(map[string]bool),
			wantErr:       true,
			expectedError: "missing 'model' field",
		},
		{
			name: "Zero MessagePerHour",
			config: BotConfig{
				ID:             "bot123",
				TelegramToken:  "token123",
				Model:          "claude-v1",
				MessagePerHour: 0,
				MessagePerDay:  100,
			},
			ids:           make(map[string]bool),
			tokens:        make(map[string]bool),
			wantErr:       true,
			expectedError: "'messages_per_hour' must be greater than 0",
		},
		{
			name: "Zero MessagePerDay",
			config: BotConfig{
				ID:             "bot123",
				TelegramToken:  "token123",
				Model:          "claude-v1",
				MessagePerHour: 10,
				MessagePerDay:  0,
			},
			ids:           make(map[string]bool),
			tokens:        make(map[string]bool),
			wantErr:       true,
			expectedError: "'messages_per_day' must be greater than 0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateConfig(&tt.config, tt.ids, tt.tokens)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateConfig() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr && err != nil && tt.expectedError != "" {
				if !contains(err.Error(), tt.expectedError) {
					t.Errorf("validateConfig() error = %v, expected to contain %v", err, tt.expectedError)
				}
			}
		})
	}
}

// A config whose model is spaces alone is refused at load (HC2-2 round 4),
// with the error a config with no model gets ("missing 'model' field"):
// loadConfigDir logs it, holds the bot's identifier (configsNotRun) and
// runs the other configs; validateConfig refuses it.
func TestValidateConfig_AModelOfSpacesIsMissing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	info := captureInfoLocked(t)
	for _, model := range []string{"   ", " \t\n", "\u00a0"} {
		config := BotConfig{ID: "blank_model", TelegramToken: "t-blank", Model: model, MessagePerHour: 5, MessagePerDay: 10}
		if err := validateConfig(&config, map[string]bool{}, map[string]bool{}); err == nil || err.Error() != "missing 'model' field" {
			t.Errorf("validateConfig(model %q) = %v, want missing 'model' field", model, err)
		}
	}

	dir := t.TempDir()
	files := map[string]string{
		"blank.json": `{"id":"blank_model","active":true,"telegram_token":"t-blank","owner_telegram_id":123,"model":"   ",` +
			`"memory_size":10,"messages_per_hour":5,"messages_per_day":10,"temp_ban_duration":"1h"}`,
		"other.json": `{"id":"other_bot","active":true,"telegram_token":"t-other","owner_telegram_id":123,"model":"claude-x",` +
			`"memory_size":10,"messages_per_hour":5,"messages_per_day":10,"temp_ban_duration":"1h"}`,
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	configs, notRun, err := loadConfigDir(dir)
	if err != nil || len(configs) != 1 || configs[0].ID != "other_bot" {
		t.Fatalf("loadConfigDir = %d configs, %v; want other_bot alone", len(configs), err)
	}
	if !notRun.held["blank_model"] {
		t.Errorf("blank_model is not held: %v", notRun.held)
	}
	if want := "blank.json: missing 'model' field"; !strings.Contains(info.String(), want) {
		t.Errorf("the log does not say %q: %q", want, info.String())
	}

	if err := os.Remove(filepath.Join(dir, "other.json")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadConfigDir(dir); err == nil || err.Error() != "no valid configs found" {
		t.Errorf("loadConfigDir with the blank config alone = %v, want no valid configs found", err)
	}
}

// I-5, R2-1 (h), R3-4: a model with a space at its ends, or holding a
// control character (Unicode's Cc: ESC, CR, LF, DEL, the C1 control
// U+009B), a line or paragraph separator (Zl: U+2028; Zp: U+2029), a
// format character (Cf: U+200B, the soft hyphen U+00AD), a variation
// selector (Variation_Selector: U+FE0F, U+180B, U+E0100) or another
// default-ignorable code point (Other_Default_Ignorable_Code_Point:
// U+3164, the Hangul filler, which is no Cf), is refused at load, the
// error naming the model quoted, why, and the character. Model IDs as the
// API, Vertex, Bedrock and a gateway write them pass, and so does a model
// holding the Braille blank U+2800, which shows as nothing but is none of
// these.
func TestValidateConfig_AModelThatShowsAsAnotherIsRefused(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const kinds = "a control, line-separator, paragraph-separator, format, variation-selector or default-ignorable character"
	for _, c := range []struct{ model, why string }{
		{"claude-x ", "a space at its ends"},
		{" claude-x", "a space at its ends"},
		{"\u200bclaude-x", kinds + " (U+200B)"},
		{"\u3164", kinds + " (U+3164)"},
		{"claude-\u00adx", kinds + " (U+00AD)"},
		{"claude-haiku-4-5\x1b[2K\rclaude-opus-5", kinds + " (U+001B)"},
		{"claude\rx", kinds + " (U+000D)"},
		{"claude\nINFO: forged", kinds + " (U+000A)"},
		{"claude\x7fx", kinds + " (U+007F)"},
		{"claude\u009b2Kx", kinds + " (U+009B)"},
		{"claude-haiku-4-5\ufe0f", kinds + " (U+FE0F)"},
		{"claude\u180bhaiku", kinds + " (U+180B)"},
		{"claude\U000e0100haiku", kinds + " (U+E0100)"},
		{"claude-haiku-4-5\u2028INFO: forged", kinds + " (U+2028)"},
		{"claude\u2029x", kinds + " (U+2029)"},
	} {
		config := BotConfig{ID: "edge_model", TelegramToken: "t-edge", Model: c.model, MessagePerHour: 5, MessagePerDay: 10}
		err := validateConfig(&config, map[string]bool{}, map[string]bool{})
		if want := fmt.Sprintf("invalid 'model' value %q: %s", c.model, c.why); err == nil || err.Error() != want {
			t.Errorf("validateConfig(model %q) = %v, want %s", c.model, err, want)
		}
	}
	for _, model := range []string{"claude-haiku-4-5", "claude-3-5-sonnet@20240620", "anthropic.claude-3-5-sonnet-20240620-v1:0",
		"us.anthropic.claude-sonnet-4-20250514-v1:0", "openrouter/anthropic/claude-3.5-sonnet", "claude-haiku-4-5\u2800"} {
		config := BotConfig{ID: "plain_model", TelegramToken: "t-plain", Model: model, MessagePerHour: 5, MessagePerDay: 10}
		if err := validateConfig(&config, map[string]bool{}, map[string]bool{}); err != nil {
			t.Errorf("validateConfig(model %q) = %v, want nil", model, err)
		}
	}
}

func TestLoadAllConfigs(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "load_all_configs_test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer func() {
		if err := os.RemoveAll(tempDir); err != nil {
			t.Errorf("Failed to remove temp directory: %v", err)
		}
	}()

	tests := []struct {
		name           string
		setupFiles     map[string]string
		expectConfigs  int
		expectError    bool
		expectErrorMsg string
	}{
		{
			name: "Load All Valid Configs",
			setupFiles: map[string]string{
				"valid_config.json": `{
					"id": "bot123",
					"telegram_token": "token123",
					"memory_size": 1024,
					"messages_per_hour": 10,
					"messages_per_day": 100,
					"temp_ban_duration": "1h",
					"model": "claude-v1",
					"temperature": 0.7,
					"system_prompts": {"welcome": "Hello!"},
					"active": true,
					"owner_telegram_id": 123456789,
					"anthropic_api_key": "api_key_123"
				}`,
			},
			expectConfigs: 1,
			expectError:   false,
		},
		{
			name: "Skip Inactive Config",
			setupFiles: map[string]string{
				"valid_config.json": `{
					"id": "bot123",
					"telegram_token": "token123",
					"memory_size": 1024,
					"messages_per_hour": 10,
					"messages_per_day": 100,
					"temp_ban_duration": "1h",
					"model": "claude-v1",
					"system_prompts": {"welcome": "Hello!"},
					"active": true,
					"owner_telegram_id": 123456789,
					"anthropic_api_key": "api_key_123"
				}`,
				"inactive_config.json": `{
					"id": "bot124",
					"telegram_token": "token124",
					"memory_size": 512,
					"messages_per_hour": 5,
					"messages_per_day": 50,
					"temp_ban_duration": "30m",
					"model": "claude-v2",
					"temperature": 0.5,
					"system_prompts": {"welcome": "Hi!"},
					"active": false,
					"owner_telegram_id": 987654321,
					"anthropic_api_key": "api_key_124"
				}`,
			},
			expectConfigs: 1,
			expectError:   false,
		},
		{
			name: "Duplicate Bot ID",
			setupFiles: map[string]string{
				"valid_config.json": `{
					"id": "bot123",
					"telegram_token": "token123",
					"memory_size": 1024,
					"messages_per_hour": 10,
					"messages_per_day": 100,
					"temp_ban_duration": "1h",
					"model": "claude-v1",
					"system_prompts": {"welcome": "Hello!"},
					"active": true,
					"owner_telegram_id": 123456789,
					"anthropic_api_key": "api_key_123"
				}`,
				"duplicate_id_config.json": `{
					"id": "bot123",
					"telegram_token": "token125",
					"memory_size": 256,
					"messages_per_hour": 2,
					"messages_per_day": 20,
					"temp_ban_duration": "15m",
					"model": "claude-v3",
					"temperature": 0.3,
					"system_prompts": {"welcome": "Hey!"},
					"active": true,
					"owner_telegram_id": 1122334455,
					"anthropic_api_key": "api_key_125"
				}`,
			},
			expectConfigs: 1,
			expectError:   false,
		},
		{
			name: "Duplicate Telegram Token",
			setupFiles: map[string]string{
				"valid_config.json": `{
					"id": "bot123",
					"telegram_token": "token123",
					"memory_size": 1024,
					"messages_per_hour": 10,
					"messages_per_day": 100,
					"temp_ban_duration": "1h",
					"model": "claude-v1",
					"system_prompts": {"welcome": "Hello!"},
					"active": true,
					"owner_telegram_id": 123456789,
					"anthropic_api_key": "api_key_123"
				}`,
				"duplicate_token_config.json": `{
					"id": "bot126",
					"telegram_token": "token123",
					"memory_size": 128,
					"messages_per_hour": 1,
					"messages_per_day": 10,
					"temp_ban_duration": "5m",
					"model": "claude-v4",
					"temperature": 0.2,
					"system_prompts": {"welcome": "Greetings!"},
					"active": true,
					"owner_telegram_id": 5566778899,
					"anthropic_api_key": "api_key_126"
				}`,
			},
			expectConfigs: 1,
			expectError:   false,
		},
		{
			name: "Invalid Config",
			setupFiles: map[string]string{
				"valid_config.json": `{
					"id": "bot123",
					"telegram_token": "token123",
					"memory_size": 1024,
					"messages_per_hour": 10,
					"messages_per_day": 100,
					"temp_ban_duration": "1h",
					"model": "claude-v1",
					"system_prompts": {"welcome": "Hello!"},
					"active": true,
					"owner_telegram_id": 123456789,
					"anthropic_api_key": "api_key_123"
				}`,
				"invalid_config.json": `{
					"id": "bot127",
					"telegram_token": "token127",
					"model": "",
					"active": true
				}`,
			},
			expectConfigs: 1,
			expectError:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := os.RemoveAll(tempDir); err != nil {
				t.Fatalf("Failed to remove temp dir: %v", err)
			}
			if err := os.MkdirAll(tempDir, 0755); err != nil {
				t.Fatalf("Failed to create temp dir: %v", err)
			}

			for filename, content := range tt.setupFiles {
				err := os.WriteFile(filepath.Join(tempDir, filename), []byte(content), 0644)
				if err != nil {
					t.Fatalf("Failed to write file %s: %v", filename, err)
				}
			}

			configs, err := loadAllConfigs(tempDir)
			if (err != nil) != tt.expectError {
				t.Errorf("loadAllConfigs() error = %v, wantErr %v", err, tt.expectError)
				return
			}
			if len(configs) != tt.expectConfigs {
				t.Errorf("Expected %d configs, got %d", tt.expectConfigs, len(configs))
			}
		})
	}
}

func TestBotConfig_Reload(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	tempDir, err := os.MkdirTemp("", "reload_test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer func() {
		if err := os.RemoveAll(tempDir); err != nil {
			t.Errorf("Failed to remove temp directory: %v", err)
		}
	}()

	config1 := `{
		"id": "bot123",
		"telegram_token": "token123",
		"memory_size": 1024,
		"messages_per_hour": 10,
		"messages_per_day": 100,
		"temp_ban_duration": "1h",
		"model": "claude-v1",
		"temperature": 0.7,
		"system_prompts": {"welcome": "Hello!"},
		"active": true,
		"owner_telegram_id": 123456789,
		"anthropic_api_key": "api_key_123"
	}`
	configPath := filepath.Join(tempDir, "config.json")
	if err := os.WriteFile(configPath, []byte(config1), 0644); err != nil {
		t.Fatalf("Failed to write initial config: %v", err)
	}

	var config BotConfig
	if err := config.Reload(tempDir, "config.json"); err != nil {
		t.Fatalf("Failed to reload config: %v", err)
	}

	if config.ID != "bot123" {
		t.Errorf("Expected ID 'bot123', got '%s'", config.ID)
	}
	if config.Model != "claude-v1" {
		t.Errorf("Expected Model 'claude-v1', got '%s'", config.Model)
	}

	config2 := `{
		"id": "bot123",
		"telegram_token": "token123_updated",
		"memory_size": 2048,
		"messages_per_hour": 20,
		"messages_per_day": 200,
		"temp_ban_duration": "2h",
		"model": "claude-v2",
		"temperature": 0.3,
		"system_prompts": {"welcome": "Hi there!"},
		"active": true,
		"owner_telegram_id": 987654321,
		"anthropic_api_key": "api_key_456"
	}`
	if err := os.WriteFile(configPath, []byte(config2), 0644); err != nil {
		t.Fatalf("Failed to write updated config: %v", err)
	}

	if err := config.Reload(tempDir, "config.json"); err != nil {
		t.Fatalf("Failed to reload updated config: %v", err)
	}

	if config.TelegramToken != "token123_updated" {
		t.Errorf("Expected TelegramToken 'token123_updated', got '%s'", config.TelegramToken)
	}
	if config.MemorySize != 2048 {
		t.Errorf("Expected MemorySize 2048, got %d", config.MemorySize)
	}
	if config.Model != "claude-v2" {
		t.Errorf("Expected Model 'claude-v2', got '%s'", config.Model)
	}
	if config.OwnerTelegramID != 987654321 {
		t.Errorf("Expected OwnerTelegramID 987654321, got %d", config.OwnerTelegramID)
	}
}

func TestBotConfig_UnmarshalJSON_Invalid(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	jsonData := `{
		"id": "bot123",
		"telegram_token": "token123",
		"memory_size": 1024,
		"messages_per_hour": 10,
		"messages_per_day": 100,
		"temp_ban_duration": "1h",
		"model": "",
		"temperature": 0.7,
		"system_prompts": {"welcome": "Hello!"},
		"active": true,
		"owner_telegram_id": 123456789,
		"anthropic_api_key": "api_key_123"
	}`

	var config BotConfig
	err := json.Unmarshal([]byte(jsonData), &config)
	if err != nil {
		t.Fatalf("Failed to unmarshal JSON: %v", err)
	}

	if config.Model != "" {
		t.Errorf("Expected empty model, got %s", config.Model)
	}
}

func contains(s, substr string) bool {
	return strings.Contains(s, substr)
}

func TestTemperatureConfig(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "temperature_test")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer func() {
		if err := os.RemoveAll(tempDir); err != nil {
			t.Errorf("Failed to remove temp directory: %v", err)
		}
	}()

	configWithTemp := `{
		"id": "bot123",
		"telegram_token": "token123",
		"memory_size": 1024,
		"messages_per_hour": 10,
		"messages_per_day": 100,
		"temp_ban_duration": "1h",
		"model": "claude-v1",
		"temperature": 0.42,
		"system_prompts": {"welcome": "Hello!"},
		"active": true,
		"owner_telegram_id": 123456789,
		"anthropic_api_key": "api_key_123"
	}`

	configWithoutTemp := `{
		"id": "bot124",
		"telegram_token": "token124",
		"memory_size": 1024,
		"messages_per_hour": 10,
		"messages_per_day": 100,
		"temp_ban_duration": "1h",
		"model": "claude-v1",
		"system_prompts": {"welcome": "Hello!"},
		"active": true,
		"owner_telegram_id": 123456789,
		"anthropic_api_key": "api_key_123"
	}`

	withTempPath := filepath.Join(tempDir, "with_temp.json")
	if err := os.WriteFile(withTempPath, []byte(configWithTemp), 0644); err != nil {
		t.Fatalf("Failed to write config with temperature: %v", err)
	}

	withoutTempPath := filepath.Join(tempDir, "without_temp.json")
	if err := os.WriteFile(withoutTempPath, []byte(configWithoutTemp), 0644); err != nil {
		t.Fatalf("Failed to write config without temperature: %v", err)
	}

	configWithTempObj, err := loadConfig(withTempPath)
	if err != nil {
		t.Fatalf("Failed to load config with temperature: %v", err)
	}

	if configWithTempObj.Temperature == nil {
		t.Errorf("Expected Temperature to be set, got nil")
	} else if *configWithTempObj.Temperature != 0.42 {
		t.Errorf("Expected Temperature 0.42, got %f", *configWithTempObj.Temperature)
	}

	configWithoutTempObj, err := loadConfig(withoutTempPath)
	if err != nil {
		t.Fatalf("Failed to load config without temperature: %v", err)
	}

	if configWithoutTempObj.Temperature != nil {
		t.Errorf("Expected Temperature to be nil, got %f", *configWithoutTempObj.Temperature)
	}
}

func thinkingTestConfig(id string) BotConfig {
	return BotConfig{
		ID:              id,
		TelegramToken:   "token-" + id,
		MemorySize:      10,
		MessagePerHour:  10,
		MessagePerDay:   100,
		TempBanDuration: "1h",
		Model:           "claude-test",
	}
}

func TestThinkingConfig(t *testing.T) {
	cases := []struct {
		name     string
		thinking string
		display  string
		wantErr  string
	}{
		{"absent", "", "", ""},
		{"adaptive", ThinkingModeAdaptive, "", ""},
		{"disabled", ThinkingModeDisabled, "", ""},
		{"adaptive summarized", ThinkingModeAdaptive, ThinkingDisplaySummarized, ""},
		{"adaptive omitted", ThinkingModeAdaptive, ThinkingDisplayOmitted, ""},
		{"adaptive updates", ThinkingModeAdaptive, ThinkingDisplayUpdates, ""},
		{"updates without thinking", "", ThinkingDisplayUpdates, "'thinking_display' requires"},
		{"updates with disabled", ThinkingModeDisabled, ThinkingDisplayUpdates, "'thinking_display' requires"},
		{"legacy enabled rejected", "enabled", "", "invalid 'thinking'"},
		{"case sensitive", "Adaptive", "", "invalid 'thinking'"},
		{"unknown display", ThinkingModeAdaptive, "verbose", "invalid 'thinking_display'"},
		{"display without thinking", "", ThinkingDisplaySummarized, "'thinking_display' requires"},
		{"display with disabled", ThinkingModeDisabled, ThinkingDisplayOmitted, "'thinking_display' requires"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := thinkingTestConfig(fmt.Sprintf("bot-think-%d", i))
			cfg.Thinking = tc.thinking
			cfg.ThinkingDisplay = tc.display
			err := validateConfig(&cfg, map[string]bool{}, map[string]bool{})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("validateConfig(thinking=%q display=%q) = %v, want nil", tc.thinking, tc.display, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("validateConfig(thinking=%q display=%q) = nil, want error containing %q", tc.thinking, tc.display, tc.wantErr)
			}
			if !contains(err.Error(), tc.wantErr) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestMaxTokensConfig(t *testing.T) {
	var withValue BotConfig
	if err := json.Unmarshal([]byte(`{"max_tokens": 4000}`), &withValue); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if withValue.MaxTokens != 4000 {
		t.Errorf("MaxTokens = %d, want 4000", withValue.MaxTokens)
	}

	var withoutValue BotConfig
	if err := json.Unmarshal([]byte(`{}`), &withoutValue); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if withoutValue.MaxTokens != 0 {
		t.Errorf("MaxTokens = %d, want 0 when absent", withoutValue.MaxTokens)
	}

	neg := thinkingTestConfig("bot-maxtok-neg")
	neg.MaxTokens = -1
	if err := validateConfig(&neg, map[string]bool{}, map[string]bool{}); err == nil {
		t.Error("validateConfig(max_tokens=-1) = nil, want error")
	}
	zero := thinkingTestConfig("bot-maxtok-zero")
	zero.MaxTokens = 0
	if err := validateConfig(&zero, map[string]bool{}, map[string]bool{}); err != nil {
		t.Errorf("validateConfig(max_tokens=0) = %v, want nil", err)
	}
}

func TestThinkingConfigLoad(t *testing.T) {
	jsonData := `{
		"id": "bot-think-load",
		"thinking": "adaptive",
		"thinking_display": "omitted",
		"max_tokens": 4096
	}`
	var cfg BotConfig
	if err := json.Unmarshal([]byte(jsonData), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if cfg.Thinking != ThinkingModeAdaptive {
		t.Errorf("Thinking = %q, want %q", cfg.Thinking, ThinkingModeAdaptive)
	}
	if cfg.ThinkingDisplay != ThinkingDisplayOmitted {
		t.Errorf("ThinkingDisplay = %q, want %q", cfg.ThinkingDisplay, ThinkingDisplayOmitted)
	}
	if cfg.MaxTokens != 4096 {
		t.Errorf("MaxTokens = %d, want 4096", cfg.MaxTokens)
	}
}

func TestWebSearchConfig(t *testing.T) {
	t.Run("absent leaves nil", func(t *testing.T) {
		var cfg BotConfig
		if err := json.Unmarshal([]byte(`{}`), &cfg); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if cfg.WebSearch != nil {
			t.Errorf("WebSearch = %+v, want nil when absent", cfg.WebSearch)
		}
	})

	t.Run("loads allowlist", func(t *testing.T) {
		jsonData := `{
			"web_search": {
				"allowed_domains": ["example.com/hc", "docs.example.com"],
				"max_uses": 3,
				"fetch": true,
				"max_content_tokens": 50000
			}
		}`
		var cfg BotConfig
		if err := json.Unmarshal([]byte(jsonData), &cfg); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if cfg.WebSearch == nil {
			t.Fatalf("WebSearch = nil, want populated")
		}
		if len(cfg.WebSearch.AllowedDomains) != 2 {
			t.Errorf("AllowedDomains = %v, want 2 entries", cfg.WebSearch.AllowedDomains)
		}
		if cfg.WebSearch.MaxUses != 3 {
			t.Errorf("MaxUses = %d, want 3", cfg.WebSearch.MaxUses)
		}
		if !cfg.WebSearch.Fetch {
			t.Error("Fetch = false, want true")
		}
		if cfg.WebSearch.MaxContentTokens != 50000 {
			t.Errorf("MaxContentTokens = %d, want 50000", cfg.WebSearch.MaxContentTokens)
		}
	})

	cases := []struct {
		name    string
		ws      *WebSearchConfig
		wantErr string
	}{
		{"nil ok", nil, ""},
		{"allowlist ok", &WebSearchConfig{AllowedDomains: []string{"example.com"}, MaxUses: 3}, ""},
		{"blocklist ok", &WebSearchConfig{BlockedDomains: []string{"evil.com"}}, ""},
		{"empty ok", &WebSearchConfig{}, ""},
		{"both allow and block rejected",
			&WebSearchConfig{AllowedDomains: []string{"a.com"}, BlockedDomains: []string{"b.com"}},
			"cannot set both allowed_domains and blocked_domains"},
		{"negative max_uses rejected",
			&WebSearchConfig{AllowedDomains: []string{"a.com"}, MaxUses: -1},
			"'web_search.max_uses' must be greater than 0"},
		{"negative max_content_tokens rejected",
			&WebSearchConfig{AllowedDomains: []string{"a.com"}, MaxContentTokens: -1},
			"'web_search.max_content_tokens' must be greater than 0"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := thinkingTestConfig(fmt.Sprintf("bot-web-%d", i))
			cfg.WebSearch = tc.ws
			err := validateConfig(&cfg, map[string]bool{}, map[string]bool{})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("validateConfig(web_search=%+v) = %v, want nil", tc.ws, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("validateConfig(web_search=%+v) = nil, want error containing %q", tc.ws, tc.wantErr)
			}
			if !contains(err.Error(), tc.wantErr) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestValidateConfig_Video(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	// Each key: lower bound, upper bound, and the values just outside them.
	keys := []struct {
		name     string
		set      func(*VideoConfig, int)
		lo, hi   int
		overHigh int
	}{
		{"max_duration_seconds", func(v *VideoConfig, n int) { v.MaxDurationSeconds = n }, 1, 3600, 3601},
		{"sheet_frames", func(v *VideoConfig, n int) { v.SheetFrames = n }, 4, 20, 21},
		{"max_lookups", func(v *VideoConfig, n int) { v.MaxLookups = n }, 1, 20, 21},
		{"max_frames_per_lookup", func(v *VideoConfig, n int) { v.MaxFramesPerLookup = n }, 1, 20, 21},
		{"retention_hours", func(v *VideoConfig, n int) { v.RetentionHours = n }, 1, 720, 721},
	}

	validate := func(v *VideoConfig) error {
		cfg := thinkingTestConfig("bot-video")
		cfg.Video = v
		return validateConfig(&cfg, map[string]bool{}, map[string]bool{})
	}

	t.Run("absent and empty are ok", func(t *testing.T) {
		if err := validate(nil); err != nil {
			t.Errorf("validateConfig(video absent) = %v, want nil", err)
		}
		if err := validate(&VideoConfig{}); err != nil {
			t.Errorf("validateConfig(video={}) = %v, want nil", err)
		}
	})

	t.Run("font_file needs no validation", func(t *testing.T) {
		if err := validate(&VideoConfig{FontFile: "/usr/share/fonts/x.ttf"}); err != nil {
			t.Errorf("validateConfig(video.font_file) = %v, want nil", err)
		}
	})

	for _, k := range keys {
		t.Run(k.name, func(t *testing.T) {
			// 0 means "use the default"; both bounds are inclusive.
			for _, ok := range []int{0, k.lo, k.hi} {
				var v VideoConfig
				k.set(&v, ok)
				if err := validate(&v); err != nil {
					t.Errorf("validateConfig(%s=%d) = %v, want nil", k.name, ok, err)
				}
			}
			bad := []int{-1, k.overHigh}
			if k.lo > 1 {
				bad = append(bad, k.lo-1)
			}
			for _, n := range bad {
				var v VideoConfig
				k.set(&v, n)
				err := validate(&v)
				if err == nil {
					t.Fatalf("validateConfig(%s=%d) = nil, want error", k.name, n)
				}
				want := "'video." + k.name + "'"
				if !contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err.Error(), want)
				}
			}
		})
	}

	t.Run("loads from JSON", func(t *testing.T) {
		var cfg BotConfig
		if err := json.Unmarshal([]byte(`{"video": {"max_duration_seconds": 90, "font_file": "f.ttf"}}`), &cfg); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if cfg.Video == nil || cfg.Video.MaxDurationSeconds != 90 || cfg.Video.FontFile != "f.ttf" {
			t.Errorf("Video = %+v, want max_duration_seconds 90 and font_file f.ttf", cfg.Video)
		}
		if cfg.Video.AllowUnsandboxed {
			t.Error("allow_unsandboxed defaults to false: no sandbox, no video")
		}
	})

	t.Run("allow_unsandboxed loads, needs no bounds and survives the defaults", func(t *testing.T) {
		var cfg BotConfig
		if err := json.Unmarshal([]byte(`{"video": {"allow_unsandboxed": true}}`), &cfg); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if cfg.Video == nil || !cfg.Video.AllowUnsandboxed {
			t.Fatalf("Video = %+v, want allow_unsandboxed true", cfg.Video)
		}
		if err := validate(cfg.Video); err != nil {
			t.Errorf("validateConfig(video.allow_unsandboxed) = %v, want nil", err)
		}
		if !cfg.Video.withDefaults().AllowUnsandboxed {
			t.Error("withDefaults dropped allow_unsandboxed")
		}
	})
}

func TestVideoConfig_WithDefaults(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	want := VideoConfig{MaxDurationSeconds: 600, SheetFrames: 12, MaxLookups: 6, MaxFramesPerLookup: 12, RetentionHours: 24}
	if got := (VideoConfig{}).withDefaults(); !reflect.DeepEqual(got, want) {
		t.Errorf("VideoConfig{}.withDefaults() = %+v, want %+v", got, want)
	}

	set := VideoConfig{MaxDurationSeconds: 30, SheetFrames: 8, MaxLookups: 2, MaxFramesPerLookup: 4, RetentionHours: 1, FontFile: "f.ttf",
		AcceptToolVersion: acceptedVersions{"6.1.1-3ubuntu5"}}
	if got := set.withDefaults(); !reflect.DeepEqual(got, set) {
		t.Errorf("withDefaults() = %+v, want the set values %+v kept", got, set)
	}

	partial := VideoConfig{SheetFrames: 8}.withDefaults()
	if partial.SheetFrames != 8 || partial.MaxLookups != 6 {
		t.Errorf("withDefaults() = %+v, want sheet_frames kept and the rest defaulted", partial)
	}
}

// HC2-80 (I-4): the load says nothing of video, with a video block or
// without: whether video is on is the gate's, at the bot's creation, which
// logs "video watching on" once it has succeeded with video on
// (TestNewBot_VideoWatchingOnIsLoggedOnceTheGateTurnsItOn).
func TestLogConfigAdvisories_Video(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var logged bytes.Buffer
	prev := InfoLogger
	InfoLogger = log.New(&logged, "", 0)
	t.Cleanup(func() { InfoLogger = prev })

	cfg := thinkingTestConfig("bot-video-adv")
	logConfigAdvisories(&cfg)
	cfg.Video = &VideoConfig{}
	logConfigAdvisories(&cfg)
	if strings.Contains(logged.String(), "video watching on") {
		t.Errorf("the load advised video watching on: %q", logged.String())
	}
}
