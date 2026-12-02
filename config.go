package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type MCPServer struct {
	Name               string   `json:"name"`
	URL                string   `json:"url"`
	AuthorizationToken string   `json:"authorization_token,omitempty"`
	AllowedTools       []string `json:"allowed_tools,omitempty"`
}

type WebSearchConfig struct {
	AllowedDomains      []string `json:"allowed_domains,omitempty"`
	BlockedDomains      []string `json:"blocked_domains,omitempty"`
	FetchAllowedDomains []string `json:"fetch_allowed_domains,omitempty"`
	DynamicFiltering    *bool    `json:"dynamic_filtering,omitempty"`
	MaxUses             int      `json:"max_uses,omitempty"`
	Fetch               bool     `json:"fetch,omitempty"`
	MaxContentTokens    int      `json:"max_content_tokens,omitempty"`
}

// VideoConfig turns on video watching (videos, GIFs, round videos and video
// stickers) and tunes it. Its presence enables the feature; every key is
// optional, and zero means the default (see withDefaults).
type VideoConfig struct {
	MaxDurationSeconds int    `json:"max_duration_seconds,omitempty"`
	SheetFrames        int    `json:"sheet_frames,omitempty"`
	MaxLookups         int    `json:"max_lookups,omitempty"`
	MaxFramesPerLookup int    `json:"max_frames_per_lookup,omitempty"`
	RetentionHours     int    `json:"retention_hours,omitempty"`
	FontFile           string `json:"font_file,omitempty"`
	// AllowUnsandboxed runs ffmpeg without the Landlock sandbox where there is
	// none (any OS but Linux, or a kernel or seccomp profile without it).
	// Otherwise video watching stays off there. It is for development: an
	// exploit in a video could then read every bot's tokens, the chat
	// database and other chats' media.
	AllowUnsandboxed bool `json:"allow_unsandboxed,omitempty"`
	// AcceptToolVersion names, exactly as the gate's log line gives it (the
	// version -version prints, and, for libraries other than the build's,
	// "@" and each one as it runs: acceptKey), a build of ffmpeg or ffprobe
	// the gate cannot judge against the floor (a distribution's package in
	// one of the forms it knows, a build with no upstream number, a
	// pre-release) that the operator vouches carries the fixes the floor's
	// releases carry (floorFixes): a string, or a list of two when ffmpeg's
	// and ffprobe's differ; null is unset. Matched whole, never as a prefix
	// or a pattern; it never lets a release below its branch's floor run,
	// nor a build with the LCEVC decoder (checkToolVersions). The name says
	// what it does: it accepts a tool's version, one for the usual case of
	// both tools from one package.
	AcceptToolVersion acceptedVersions `json:"accept_tool_version,omitempty"`
}

// acceptedVersions is video.accept_tool_version: one version, as a JSON
// string, or several, as a JSON array of strings.
type acceptedVersions []string

// UnmarshalJSON takes a string or an array of strings; null is unset, as an
// absent key is.
func (a *acceptedVersions) UnmarshalJSON(data []byte) error {
	if string(bytes.TrimSpace(data)) == "null" {
		*a = nil
		return nil
	}
	var one string
	if err := json.Unmarshal(data, &one); err == nil {
		*a = acceptedVersions{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(data, &many); err != nil {
		return errors.New("'video.accept_tool_version' must be a string or a list of strings")
	}
	*a = many
	return nil
}

// The video block's defaults and inclusive bounds.
const (
	defaultVideoMaxDurationSeconds = 600
	defaultVideoSheetFrames        = 12
	defaultVideoMaxLookups         = 6
	defaultVideoMaxFramesPerLookup = 12
	defaultVideoRetentionHours     = 24

	maxVideoMaxDurationSeconds = 3600
	minVideoSheetFrames        = 4
	maxVideoSheetFrames        = 20
	maxVideoMaxLookups         = 20
	maxVideoMaxFramesPerLookup = 20
	maxVideoRetentionHours     = 720
)

// withDefaults returns a copy with every zero field set to its default.
func (c VideoConfig) withDefaults() VideoConfig {
	for _, f := range []struct {
		field *int
		def   int
	}{
		{&c.MaxDurationSeconds, defaultVideoMaxDurationSeconds},
		{&c.SheetFrames, defaultVideoSheetFrames},
		{&c.MaxLookups, defaultVideoMaxLookups},
		{&c.MaxFramesPerLookup, defaultVideoMaxFramesPerLookup},
		{&c.RetentionHours, defaultVideoRetentionHours},
	} {
		if *f.field == 0 {
			*f.field = f.def
		}
	}
	return c
}

// validate checks each key against its bounds; zero (the default) always passes.
func (c VideoConfig) validate() error {
	for _, f := range []struct {
		key           string
		value, lo, hi int
	}{
		{"max_duration_seconds", c.MaxDurationSeconds, 1, maxVideoMaxDurationSeconds},
		{"sheet_frames", c.SheetFrames, minVideoSheetFrames, maxVideoSheetFrames},
		{"max_lookups", c.MaxLookups, 1, maxVideoMaxLookups},
		{"max_frames_per_lookup", c.MaxFramesPerLookup, 1, maxVideoMaxFramesPerLookup},
		{"retention_hours", c.RetentionHours, 1, maxVideoRetentionHours},
	} {
		if f.value != 0 && (f.value < f.lo || f.value > f.hi) {
			return fmt.Errorf("'video.%s' of %d is out of range: must be between %d and %d (or omitted for the default)",
				f.key, f.value, f.lo, f.hi)
		}
	}
	return c.AcceptToolVersion.validate()
}

// validate checks video.accept_tool_version: at most maxAcceptedVersions
// versions, each 1 to maxAcceptedVersionLen bytes of printable ASCII with no
// space (keyCharsOK), as a version token is; the gate's hint offers no key
// it would refuse (acceptHint).
func (a acceptedVersions) validate() error {
	if len(a) > maxAcceptedVersions {
		return fmt.Errorf("'video.accept_tool_version' names %d versions: at most %d, one for ffmpeg and one for ffprobe", len(a), maxAcceptedVersions)
	}
	for _, v := range a {
		if v == "" || len(v) > maxAcceptedVersionLen || !keyCharsOK(v) {
			return fmt.Errorf("'video.accept_tool_version' entry %q is not a version as -version prints it: "+
				"1 to %d characters of printable ASCII, no space", v, maxAcceptedVersionLen)
		}
	}
	return nil
}

// validEfforts are the output_config.effort levels the API accepts. Models
// older than Claude 4.6 (Haiku 4.5, Sonnet 4.5) reject the parameter entirely.
var validEfforts = []string{"low", "medium", "high", "xhigh", "max"}

const (
	ThinkingModeAdaptive      = "adaptive"
	ThinkingModeDisabled      = "disabled"
	ThinkingDisplaySummarized = "summarized"
	ThinkingDisplayOmitted    = "omitted"
	ThinkingDisplayUpdates    = "updates"
)

// maxDebounceMs bounds debounce_ms. Beyond this the bot reads as unresponsive
// rather than deliberate, and the coalesced turn drifts far enough from the
// user's last message that the reply feels stale.
const maxDebounceMs = 30000

// DebounceWindow is the quiet period an intake buffer waits before dispatching a
// coalesced turn. Zero disables debouncing entirely (the default), matching the
// opt-in behavior of comparable gateways.
func (c *BotConfig) DebounceWindow() time.Duration {
	if c.DebounceMs <= 0 {
		return 0
	}
	return time.Duration(c.DebounceMs) * time.Millisecond
}

// DynamicFilteringEnabled reports whether the web tools may run inside code
// execution to filter results before they reach the context window. Defaults to
// true; set "dynamic_filtering": false for models older than Claude 4.6, which
// reject the tool unless it is called directly.
func (c *WebSearchConfig) DynamicFilteringEnabled() bool {
	return c == nil || c.DynamicFiltering == nil || *c.DynamicFiltering
}

// CacheHistoryEnabled reports whether a cache_control breakpoint should be placed
// on the trailing conversation block in addition to the system prompt. Defaults
// to true; set "cache_history": false to opt out.
func (c *BotConfig) CacheHistoryEnabled() bool {
	return c.CacheHistory == nil || *c.CacheHistory
}

// NotesEnabled reports whether requests ask the model for progress notes
// (thinking display "updates"). Off by default; set "thinking_display":
// "updates" together with "thinking": "adaptive" to opt in.
func (c *BotConfig) NotesEnabled() bool {
	return c.ThinkingDisplay == ThinkingDisplayUpdates
}

// BusinessConfig is a bot's Telegram Business settings.
type BusinessConfig struct {
	// AllowedConnectionUsers are the Telegram user IDs, besides the bot's
	// owner, whose business accounts may connect the bot as their Business
	// bot. An update through anyone else's connection is ignored: nothing is
	// stored or answered (B8).
	AllowedConnectionUsers []int64 `json:"allowed_connection_users,omitempty"`
	// AnswerAfterOwnerReply keeps the bot answering a customer's messages
	// that the business owner already answered by hand. Off by default: the
	// owner's hand reply answers the customer's messages before it, and the
	// bot stands down on them (user decision D1, recordOwnerMessage).
	AnswerAfterOwnerReply bool `json:"answer_after_owner_reply,omitempty"`
}

// validate checks that every allowed connection user is a Telegram user ID,
// listed once.
func (c BusinessConfig) validate() error {
	seen := make(map[int64]bool, len(c.AllowedConnectionUsers))
	for _, id := range c.AllowedConnectionUsers {
		if id <= 0 {
			return fmt.Errorf("'business.allowed_connection_users' entry %d is not a Telegram user ID (they are positive)", id)
		}
		if seen[id] {
			return fmt.Errorf("'business.allowed_connection_users' lists %d more than once", id)
		}
		seen[id] = true
	}
	return nil
}

type BotConfig struct {
	ID                string            `json:"id"`
	TelegramToken     string            `json:"telegram_token"`
	MemorySize        int               `json:"memory_size"`
	MessagePerHour    int               `json:"messages_per_hour"`
	MessagePerDay     int               `json:"messages_per_day"`
	TempBanDuration   string            `json:"temp_ban_duration"`
	Model             string            `json:"model"`
	Temperature       *float32          `json:"temperature,omitempty"` // never sent (rejected since API 2026-10-21); parsed only to flag stale configs
	MaxTokens         int               `json:"max_tokens,omitempty"`
	Thinking          string            `json:"thinking,omitempty"`
	ThinkingDisplay   string            `json:"thinking_display,omitempty"`
	Effort            string            `json:"effort,omitempty"`
	DebounceMs        int               `json:"debounce_ms,omitempty"`
	StreamDrafts      bool              `json:"stream_drafts,omitempty"`
	CacheHistory      *bool             `json:"cache_history,omitempty"`
	SystemPrompts     map[string]string `json:"system_prompts"`
	Active            bool              `json:"active"`
	OwnerTelegramID   int64             `json:"owner_telegram_id"`
	AnthropicAPIKey   string            `json:"anthropic_api_key"`
	ElevenLabsAPIKey  string            `json:"elevenlabs_api_key"`
	ElevenLabsVoiceID string            `json:"elevenlabs_voice_id"`
	ElevenLabsModel   string            `json:"elevenlabs_model"`
	DebugScreening    bool              `json:"debug_screening"`
	MCPServers        []MCPServer       `json:"mcp_servers,omitempty"`
	WebSearch         *WebSearchConfig  `json:"web_search,omitempty"`
	Video             *VideoConfig      `json:"video,omitempty"`
	Business          *BusinessConfig   `json:"business,omitempty"`
	// RetentionDays is how many days the bot keeps a message
	// (sweepRetention): nil for defaultRetentionDays, 0 to keep every
	// message for good.
	RetentionDays  *int   `json:"retention_days,omitempty"`
	ConfigFilePath string `json:"-"`
}

// defaultRetentionDays is how many days a bot keeps a message when its
// config names no retention_days (user decision, H-B1).
const defaultRetentionDays = 90

// maxRetentionDays bounds retention_days: a hundred years, far past any
// message's age (use 0 to keep them for good). It keeps the sweep's cutoff a
// date SQLite reads; a count of days near the integer's limit would wrap it
// round into the future, and sweep everything.
const maxRetentionDays = 36500

// retentionDays is how many days the bot keeps a message: retention_days,
// or defaultRetentionDays when unset; 0 keeps them for good.
func (c *BotConfig) retentionDays() int {
	if c.RetentionDays == nil {
		return defaultRetentionDays
	}
	return *c.RetentionDays
}

func validateConfigPath(configDir, filename string) (string, error) {
	configDir = filepath.Clean(configDir)
	filename = filepath.Clean(filename)

	absConfigDir, err := filepath.Abs(configDir)
	if err != nil {
		return "", fmt.Errorf("failed to get absolute path for config directory: %w", err)
	}

	fullPath := filepath.Join(absConfigDir, filename)
	absPath, err := filepath.Abs(fullPath)
	if err != nil {
		return "", fmt.Errorf("failed to get absolute path for config file: %w", err)
	}

	rel, err := filepath.Rel(absConfigDir, absPath)
	if err != nil || strings.HasPrefix(rel, "..") || strings.Contains(rel, "..") {
		return "", fmt.Errorf("invalid config path: file must be within the config directory")
	}

	if filepath.Ext(absPath) != ".json" {
		return "", fmt.Errorf("invalid file extension: must be .json")
	}

	return absPath, nil
}

func loadAllConfigs(dir string) ([]BotConfig, error) {
	configs, _, err := loadConfigDir(dir)
	return configs, err
}

// configsNotRun is what loadConfigDir found of the configs it does not
// return: the identifiers of those that are active but did not pass
// validation, or inactive with a retention_days out of range or at odds
// with another inactive config's of the same identifier (held); the
// retention_days of each inactive one (inactive: 0 keeps every message,
// unset is the default); and whether a config file could not be read at
// all (unreadable). The retention sweep of the bots not run here leaves the
// held ones alone, and sweeps the inactive ones at their own retention
// (user decision D9, orphanSweep).
type configsNotRun struct {
	held       map[string]bool
	inactive   map[string]int
	unreadable bool
}

// noteInactive records config, which is not active: its retention_days,
// range-checked (validateConfig), or held when that is out of range. A
// config with no identifier names no bot.
func (n configsNotRun) noteInactive(config BotConfig) {
	if config.ID == "" {
		return
	}
	days := config.retentionDays()
	switch prev, seen := n.inactive[config.ID]; {
	case days < 0 || days > maxRetentionDays:
		InfoLogger.Printf("[%s] inactive, with retention_days %d out of range: its messages are left alone", config.ID, days)
		n.held[config.ID] = true
	case seen && prev != days:
		InfoLogger.Printf("[%s] two inactive configs disagree on retention_days: its messages are left alone", config.ID)
		n.held[config.ID] = true
		delete(n.inactive, config.ID)
	default:
		n.inactive[config.ID] = days
	}
}

// loadConfigDir loads the active, valid configs in dir, and reports what it
// found and could not run (configsNotRun).
func loadConfigDir(dir string) ([]BotConfig, configsNotRun, error) {
	var configs []BotConfig
	notRun := configsNotRun{held: make(map[string]bool), inactive: make(map[string]int)}
	ids := make(map[string]bool)
	tokens := make(map[string]bool)

	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, notRun, fmt.Errorf("failed to read config directory: %w", err)
	}

	for _, file := range files {
		if filepath.Ext(file.Name()) == ".json" {
			validPath, err := validateConfigPath(dir, file.Name())
			if err != nil {
				InfoLogger.Printf("Invalid config path for %s: %v", file.Name(), err)
				notRun.unreadable = true
				continue
			}

			config, err := loadConfig(validPath)
			if err != nil {
				InfoLogger.Printf("Failed to load config %s: %v", validPath, err)
				notRun.unreadable = true
				continue
			}

			if !config.Active {
				InfoLogger.Printf("Skipping inactive bot: %s", config.ID)
				notRun.noteInactive(config)
				continue
			}

			if err := validateConfig(&config, ids, tokens); err != nil {
				InfoLogger.Printf("Config validation failed for %s: %v", validPath, err)
				notRun.held[config.ID] = true
				continue
			}

			logConfigAdvisories(&config)

			config.ConfigFilePath = validPath
			configs = append(configs, config)
		}
	}

	if len(configs) == 0 {
		return nil, notRun, fmt.Errorf("no valid configs found")
	}

	return configs, notRun, nil
}

// logConfigAdvisories emits non-fatal boot-time notes about settings that are
// valid but likely to surprise: silently ineffective, or costlier than intended.
func logConfigAdvisories(config *BotConfig) {
	if config.Temperature != nil {
		InfoLogger.Printf("[%s] temperature=%g is ignored: the Claude API no longer accepts sampling parameters; remove the key",
			config.ID, *config.Temperature)
	}

	if config.Thinking == ThinkingModeAdaptive && config.MaxTokens > 0 && config.MaxTokens < 4000 {
		InfoLogger.Printf("[%s] thinking=adaptive with max_tokens=%d: thinking tokens count toward max_tokens; consider >= 4000",
			config.ID, config.MaxTokens)
	}

	if config.DebounceMs > 0 {
		InfoLogger.Printf("[%s] intake debounce enabled: coalescing rapid text messages over a %dms quiet window",
			config.ID, config.DebounceMs)
	} else {
		InfoLogger.Printf("[%s] intake debounce disabled: every message dispatches its own turn (set debounce_ms to coalesce rapid follow-ups)",
			config.ID)
	}

	if config.Effort != "" {
		InfoLogger.Printf("[%s] effort=%s: caps reasoning depth and token spend; the API rejects it on models older than Claude 4.6",
			config.ID, config.Effort)
	}

	if config.NotesEnabled() {
		InfoLogger.Printf("[%s] thinking_display=updates: progress notes appear only on models that write them (Opus 5.5, Sonnet 5.5, Fable 5.x); system_prompts can ask for them",
			config.ID)
	}

	if config.StreamDrafts {
		InfoLogger.Printf("[%s] draft streaming enabled: private chats get one growing draft with a Stop button; business and group chats keep per-block messages",
			config.ID)
	}

	if config.Video != nil {
		InfoLogger.Printf("[%s] video watching on: lookups are narrated only on models that write progress notes",
			config.ID)
	}

	if days := config.retentionDays(); days == 0 {
		InfoLogger.Printf("[%s] retention_days=0: every message is kept for good", config.ID)
	} else {
		InfoLogger.Printf("[%s] retention: messages older than %d days are deleted for good, with their uploads, hourly", config.ID, days)
	}

	if ws := config.WebSearch; ws != nil && len(ws.AllowedDomains) == 0 && len(ws.BlockedDomains) == 0 {
		InfoLogger.Printf("[%s] web_search enabled with no allowed_domains/blocked_domains: the model may search the open web",
			config.ID)
	}

	if ws := config.WebSearch; ws != nil && !ws.DynamicFilteringEnabled() {
		InfoLogger.Printf("[%s] web_search dynamic_filtering disabled: results enter context unfiltered (set it true on Claude 4.6+ models to cut tokens)",
			config.ID)
	}

	if ws := config.WebSearch; ws != nil && len(ws.FetchAllowedDomains) > 0 {
		if !ws.Fetch {
			InfoLogger.Printf("[%s] web_search.fetch_allowed_domains is set but fetch is disabled: it has no effect",
				config.ID)
		}
		for _, d := range ws.FetchAllowedDomains {
			if strings.Contains(d, "/") {
				InfoLogger.Printf("[%s] web_search.fetch_allowed_domains entry %q includes a path: web_fetch matches host-only, so the whole host is fetchable",
					config.ID, d)
			}
		}
	}
}

func validateConfig(config *BotConfig, ids, tokens map[string]bool) error {
	if config.ID == "" {
		return fmt.Errorf("missing 'id' field")
	}
	if _, exists := ids[config.ID]; exists {
		return fmt.Errorf("duplicate bot id '%s'", config.ID)
	}
	ids[config.ID] = true

	if config.TelegramToken == "" {
		return fmt.Errorf("missing 'telegram_token' field")
	}
	if _, exists := tokens[config.TelegramToken]; exists {
		return fmt.Errorf("duplicate telegram_token")
	}
	tokens[config.TelegramToken] = true

	if config.Model == "" {
		return fmt.Errorf("missing 'model' field")
	}

	switch config.Thinking {
	case "", ThinkingModeAdaptive, ThinkingModeDisabled:
	default:
		return fmt.Errorf("invalid 'thinking' value %q: must be %q or %q (or omitted)",
			config.Thinking, ThinkingModeAdaptive, ThinkingModeDisabled)
	}

	switch config.ThinkingDisplay {
	case "":
	case ThinkingDisplaySummarized, ThinkingDisplayOmitted, ThinkingDisplayUpdates:
		if config.Thinking != ThinkingModeAdaptive {
			return fmt.Errorf("'thinking_display' requires 'thinking': %q (the API rejects display with thinking disabled)",
				ThinkingModeAdaptive)
		}
	default:
		return fmt.Errorf("invalid 'thinking_display' value %q: must be %q, %q or %q (or omitted)",
			config.ThinkingDisplay, ThinkingDisplaySummarized, ThinkingDisplayOmitted, ThinkingDisplayUpdates)
	}

	if config.Effort != "" && !slices.Contains(validEfforts, config.Effort) {
		return fmt.Errorf("invalid 'effort' value %q: must be one of %s (or omitted)",
			config.Effort, strings.Join(validEfforts, ", "))
	}

	if config.MaxTokens < 0 {
		return fmt.Errorf("'max_tokens' must be greater than 0 when set")
	}

	if config.DebounceMs < 0 {
		return fmt.Errorf("'debounce_ms' must be greater than 0 when set")
	}
	if config.DebounceMs > maxDebounceMs {
		return fmt.Errorf("'debounce_ms' of %d exceeds the maximum of %d (Telegram drops long-idle updates and users read silence as failure)",
			config.DebounceMs, maxDebounceMs)
	}

	if ws := config.WebSearch; ws != nil {
		if len(ws.AllowedDomains) > 0 && len(ws.BlockedDomains) > 0 {
			return fmt.Errorf("'web_search' cannot set both allowed_domains and blocked_domains (the API rejects that)")
		}
		if ws.MaxUses < 0 {
			return fmt.Errorf("'web_search.max_uses' must be greater than 0 when set")
		}
		if ws.MaxContentTokens < 0 {
			return fmt.Errorf("'web_search.max_content_tokens' must be greater than 0 when set")
		}
	}

	if config.Video != nil {
		if err := config.Video.validate(); err != nil {
			return err
		}
	}

	if config.Business != nil {
		if err := config.Business.validate(); err != nil {
			return err
		}
	}

	if config.MessagePerHour <= 0 {
		return fmt.Errorf("'messages_per_hour' must be greater than 0")
	}

	if config.MessagePerDay <= 0 {
		return fmt.Errorf("'messages_per_day' must be greater than 0")
	}

	if d := config.RetentionDays; d != nil && (*d < 0 || *d > maxRetentionDays) {
		return fmt.Errorf("'retention_days' of %d must be a whole number of days from 0 (keep every message) to %d", *d, maxRetentionDays)
	}

	return nil
}

func loadConfig(filename string) (BotConfig, error) {
	var config BotConfig
	file, err := os.OpenFile(filepath.Clean(filename), os.O_RDONLY, 0)
	if err != nil {
		return config, fmt.Errorf("failed to open config file %s: %w", filename, err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			InfoLogger.Printf("Failed to close config file: %v", err)
		}
	}()

	decoder := json.NewDecoder(file)
	if err := decoder.Decode(&config); err != nil {
		return config, fmt.Errorf("failed to decode JSON from %s: %w", filename, err)
	}

	return config, nil
}

func (c *BotConfig) Reload(configDir, filename string) error {
	validPath, err := validateConfigPath(configDir, filename)
	if err != nil {
		return fmt.Errorf("invalid config path: %w", err)
	}

	cleanPath := filepath.Clean(validPath)
	file, err := os.OpenFile(cleanPath, os.O_RDONLY, 0)
	if err != nil {
		return fmt.Errorf("failed to open config file %s: %w", cleanPath, err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			InfoLogger.Printf("Failed to close config file: %v", err)
		}
	}()

	decoder := json.NewDecoder(file)
	if err := decoder.Decode(c); err != nil {
		return fmt.Errorf("failed to decode JSON from %s: %w", validPath, err)
	}

	return nil
}

// PersistModel saves newModel as the model in c's config file, leaving the
// file's other keys as they are, rewriting the file in place
// (rewriteInPlace), or writing nothing when the file's model is newModel
// already. It reads the file's first JSON value, as loadConfig does, so a
// file that a crash between rewriteInPlace's write and its cut left (the
// new content, then the old one's tail), which the bot starts from, is
// healed by the next save rather than failing every save after it (blind
// Task 6 r4 #3, scoped F1). A file whose first value is no JSON object is
// refused, the file left as it is: an array or any other non-object fails
// to decode, and null decodes to no map at all (blind Task 6 r5 #4: it
// panicked). It changes no model in memory: a /set_model makes the bot's
// model newModel whether or not the save succeeds, and lasts until the next
// restart either way; its caller makes the two one step, one at a time
// (Bot.switchModel).
func (c *BotConfig) PersistModel(newModel string) error {
	if c.ConfigFilePath == "" {
		return fmt.Errorf("config file path not set; cannot persist model")
	}

	data, err := os.ReadFile(c.ConfigFilePath)
	if err != nil {
		return fmt.Errorf("failed to read config for update: %w", err)
	}

	var raw map[string]any
	if err := json.NewDecoder(bytes.NewReader(data)).Decode(&raw); err != nil {
		return fmt.Errorf("failed to parse config for update: %w", err)
	}
	if raw == nil {
		return errors.New("failed to parse config for update: its first JSON value is null, not an object")
	}
	if raw["model"] == newModel {
		return nil // the file holds it already: nothing to write
	}

	raw["model"] = newModel

	updated, err := json.MarshalIndent(raw, "", "\t")
	if err != nil {
		return fmt.Errorf("failed to re-encode config: %w", err)
	}

	return rewriteInPlace(c.ConfigFilePath, data, updated)
}

// rewriteInPlace makes the file at path, which holds old, hold content, in
// place: the same file, its mode and owner kept, no temp file renamed over
// it, as config/ is root's in both documented layouts (Task 8b). It opens
// the file without O_TRUNC, writes content over its start, cuts what is
// left of the old past content's end (Truncate) and syncs it (blind Task 6
// r3 #3), so the file is never empty on the way, where truncating first
// left an empty file the bot could not start from. A write that fails (a
// full disk's ENOSPC) puts old back, as far as it can (restoreConfig).
//
// What holds after a crash or a kill, and what does not: one between the
// write and the cut leaves the new content followed by the old one's tail,
// which the loader reads and the next save heals, both decoding the first
// JSON value (loadConfig, PersistModel). A SIGKILL can also cut the write
// itself short, and a power loss before the sync can leave a mix of both
// versions' blocks: either can leave a new prefix with an old suffix. That
// is mostly no JSON at all, which the bot does not start from; but a cut
// inside a value can leave valid JSON with that value mixed, half new and
// half old (a hybrid model name: the scoped Task 6 r5 review's SF5), which
// the bot starts on and keeps until the next /set_model rewrites it. The
// first-value decode heals only the whole new content followed by the old
// tail. Real atomicity would need a file the bot owns, renamed over (H-C2).
func rewriteInPlace(path string, old, content []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0) // #nosec G304 -- the config file the bot was started with
	if err != nil {
		return fmt.Errorf("failed to open config for update: %w", err)
	}
	if _, err := configWriteAt(f, content, 0); err != nil {
		err = errors.Join(err, restoreConfig(f, old))
		_ = f.Close()
		return fmt.Errorf("failed to write config: %w", err)
	}
	if err := f.Truncate(int64(len(content))); err != nil {
		_ = f.Close()
		return fmt.Errorf("failed to truncate config: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("failed to sync config: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to close config: %w", err)
	}
	return nil
}

// configWriteAt is rewriteInPlace's write: (*os.File).WriteAt, a variable
// so a test can make it fail part way. A test that swaps it must not run in
// parallel (t.Parallel): every save in the package reads it.
var configWriteAt = (*os.File).WriteAt

// restoreConfig puts old, what config file f held before a write that
// failed part way, back: written over its start, cut to its length, and
// synced. Its blocks are the file's already, so a full disk does not stop
// it (but a copy-on-write file system may). An error is returned with the
// write's.
func restoreConfig(f *os.File, old []byte) error {
	_, err := f.WriteAt(old, 0)
	if err == nil {
		err = f.Truncate(int64(len(old)))
	}
	if err == nil {
		err = f.Sync()
	}
	if err != nil {
		return fmt.Errorf("failed to restore config: %w", err)
	}
	return nil
}
