package config

import (
	"bufio"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	defaultHost                   = "127.0.0.1"
	defaultPort                   = 8080
	defaultReadTimeoutSeconds     = 10
	defaultWriteTimeoutSeconds    = 10
	defaultShutdownTimeoutSeconds = 10
	defaultStoreType              = "sqlite"
	defaultSQLitePath             = "./data/infohub.db"
	defaultLogLevel               = "info"
	defaultCollectorTimeout       = 15
	defaultCodexOnlineTimeout     = 8
	defaultCodexOnlineStaleAfter  = 60
	defaultRemoteQuotaStale       = 1800
)

type Config struct {
	Server     ServerConfig     `yaml:"server"`
	Dashboard  DashboardConfig  `yaml:"dashboard"`
	Collectors CollectorsConfig `yaml:"collectors"`
	Store      StoreConfig      `yaml:"store"`
	Log        LogConfig        `yaml:"log"`
}

type ServerConfig struct {
	Host                   string `yaml:"host"`
	Port                   int    `yaml:"port"`
	AuthToken              string `yaml:"auth_token"`
	DashboardToken         string `yaml:"dashboard_token"`
	IngestToken            string `yaml:"ingest_token"`
	MockEnabled            bool   `yaml:"mock_enabled"`
	ReadTimeoutSeconds     int    `yaml:"read_timeout_seconds"`
	WriteTimeoutSeconds    int    `yaml:"write_timeout_seconds"`
	ShutdownTimeoutSeconds int    `yaml:"shutdown_timeout_seconds"`
}

// EffectiveIngestToken returns the token agents must present on the ingest
// endpoint, falling back to the API auth token when no dedicated one is set.
func (s ServerConfig) EffectiveIngestToken() string {
	if token := strings.TrimSpace(s.IngestToken); token != "" {
		return token
	}
	return strings.TrimSpace(s.AuthToken)
}

type DashboardConfig struct {
	Sources             DashboardSourceConfig `yaml:"sources"`
	Template            string                `yaml:"template"`
	Accounts            []string              `yaml:"accounts"`
	AntigravityAccounts []string              `yaml:"antigravity_accounts"`
}

type DashboardSourceConfig struct {
	Sub2API string `yaml:"sub2api"`
	Codex   string `yaml:"codex"` // Deprecated alias for sub2api.
}

type CollectorsConfig struct {
	ClaudeRelay HTTPCollectorConfig   `yaml:"claude_relay"`
	Sub2API     HTTPCollectorConfig   `yaml:"sub2api"`
	Feishu      FeishuCollectorConfig `yaml:"feishu"`
	ClaudeLocal LocalCollectorConfig  `yaml:"claude_local"`
	CodexLocal  LocalCollectorConfig  `yaml:"codex_local"`
	CPA         CPACollectorConfig    `yaml:"cpa"`
	Antigravity AntigravityConfig     `yaml:"antigravity"`
}

// CPACollectorConfig reads a CLIProxyAPI (CPA) management API: Claude quota
// through its api-call proxy and per-request usage drained from its usage
// queue, which the collector caches in the sqlite store.
type CPACollectorConfig struct {
	Enabled        bool   `yaml:"enabled"`
	Cron           string `yaml:"cron"`
	TimeoutSeconds int    `yaml:"timeout_seconds"`
	BaseURL        string `yaml:"base_url"`
	ManagementKey  string `yaml:"management_key"`
	// Provider selects the CPA credentials and usage records to report.
	Provider string `yaml:"provider"`
	// Account optionally pins one credential by email; empty uses the first active one.
	Account string `yaml:"account"`
	// DisplayName labels the account row on the dashboard.
	DisplayName string `yaml:"display_name"`
	// QuotaIntervalSeconds throttles upstream quota lookups; usage is drained every run.
	QuotaIntervalSeconds int `yaml:"quota_interval_seconds"`
}

func (c CPACollectorConfig) Timeout() time.Duration {
	return time.Duration(c.TimeoutSeconds) * time.Second
}

func (c CPACollectorConfig) QuotaInterval() time.Duration {
	return time.Duration(c.QuotaIntervalSeconds) * time.Second
}

// AntigravityConfig serves Antigravity quota groups reported by infohub-agent.
type AntigravityConfig struct {
	Enabled        bool   `yaml:"enabled"`
	Cron           string `yaml:"cron"`
	TimeoutSeconds int    `yaml:"timeout_seconds"`
	// StaleSeconds bounds how old an agent observation may be before it is hidden.
	StaleSeconds int `yaml:"stale_seconds"`
}

func (c AntigravityConfig) Timeout() time.Duration {
	return time.Duration(c.TimeoutSeconds) * time.Second
}

func (c AntigravityConfig) Stale() time.Duration {
	return time.Duration(c.StaleSeconds) * time.Second
}

type HTTPCollectorConfig struct {
	Enabled        bool              `yaml:"enabled"`
	Cron           string            `yaml:"cron"`
	Service        HTTPServiceConfig `yaml:"service"`
	Auth           HTTPAuthConfig    `yaml:"auth"`
	Targets        []Sub2APITarget   `yaml:"targets"`
	BaseURL        string            `yaml:"base_url"`
	Endpoint       string            `yaml:"endpoint"`
	APIKey         string            `yaml:"api_key"`
	TimeoutSeconds int               `yaml:"timeout_seconds"`
	Headers        map[string]string `yaml:"headers"`
}

type Sub2APITarget struct {
	Type         string `yaml:"type"`
	ID           string `yaml:"id"`
	Name         string `yaml:"name"`
	Match        string `yaml:"match"`
	Email        string `yaml:"email"`
	IncludeUsage bool   `yaml:"include_usage"`
	IncludeQuota bool   `yaml:"include_quota"`
}

type HTTPServiceConfig struct {
	BaseURL   string            `yaml:"base_url"`
	Headers   map[string]string `yaml:"headers"`
	Endpoints map[string]string `yaml:"endpoints"`
}

type HTTPAuthConfig struct {
	Type          string            `yaml:"type"`
	HeaderName    string            `yaml:"header_name"`
	TokenPrefix   string            `yaml:"token_prefix"`
	Token         string            `yaml:"token"`
	Headers       map[string]string `yaml:"headers"`
	LoginEndpoint string            `yaml:"login_endpoint"`
	Method        string            `yaml:"method"`
	TokenPath     string            `yaml:"token_path"`
	Credentials   map[string]string `yaml:"credentials"`
}

type FeishuCollectorConfig struct {
	Enabled        bool              `yaml:"enabled"`
	Cron           string            `yaml:"cron"`
	BaseURL        string            `yaml:"base_url"`
	Endpoint       string            `yaml:"endpoint"`
	AppID          string            `yaml:"app_id"`
	AppSecret      string            `yaml:"app_secret"`
	ProjectKey     string            `yaml:"project_key"`
	TimeoutSeconds int               `yaml:"timeout_seconds"`
	Headers        map[string]string `yaml:"headers"`
}

type LocalCollectorConfig struct {
	Enabled        bool                   `yaml:"enabled"`
	Cron           string                 `yaml:"cron"`
	TimeoutSeconds int                    `yaml:"timeout_seconds"`
	Paths          []string               `yaml:"paths"`
	Mode           string                 `yaml:"mode"` // builtin | ccusage | remote
	CCUsageBin     string                 `yaml:"ccusage_bin"`
	CCUsageArgs    []string               `yaml:"ccusage_args"`
	Quota          LocalQuotaConfig       `yaml:"quota"`
	Online         LocalCodexOnlineConfig `yaml:"online"`
	// RemoteQuotaStaleSeconds bounds how old an agent-reported quota
	// observation may be before remote mode stops trusting it.
	RemoteQuotaStaleSeconds int `yaml:"remote_quota_stale_seconds"`
}

func (c LocalCollectorConfig) IsRemote() bool {
	return strings.EqualFold(strings.TrimSpace(c.Mode), "remote")
}

func (c LocalCollectorConfig) RemoteQuotaStale() time.Duration {
	return time.Duration(c.RemoteQuotaStaleSeconds) * time.Second
}

type LocalQuotaConfig struct {
	Plan           string  `yaml:"plan"`
	FiveHourCap    float64 `yaml:"five_hour_msg_cap"`
	WeeklyCap      float64 `yaml:"weekly_msg_cap"`
	MonthlyCap     float64 `yaml:"monthly_msg_cap"`
	WeeklyTokenCap float64 `yaml:"weekly_token_cap"`
}

type LocalCodexOnlineConfig struct {
	Enabled              bool   `yaml:"enabled"`
	CLIPath              string `yaml:"cli_path"`
	DisableAppServer     bool   `yaml:"disable_app_server"`
	QuotaIntervalSeconds int    `yaml:"quota_interval_seconds"`
	AuthPath             string `yaml:"auth_path"`
	BaseURL              string `yaml:"base_url"`
	TimeoutSeconds       int    `yaml:"timeout_seconds"`
	UserAgent            string `yaml:"user_agent"`
	StaleAfterSec        int    `yaml:"stale_after_seconds"`
}

type StoreConfig struct {
	Type       string `yaml:"type"`
	SQLitePath string `yaml:"sqlite_path"`
}

type LogConfig struct {
	Level string `yaml:"level"`
}

type CollectorSchedule struct {
	Enabled bool
	Cron    string
	Timeout time.Duration
}

type ScheduleConfig map[string]CollectorSchedule

func Load(path string) (Config, error) {
	var cfg Config

	if err := loadDotEnv(path); err != nil {
		return cfg, err
	}

	content, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read config file: %w", err)
	}
	expanded := os.ExpandEnv(string(content))
	if err := yaml.Unmarshal([]byte(expanded), &cfg); err != nil {
		return cfg, fmt.Errorf("parse config yaml: %w", err)
	}

	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return cfg, err
	}

	return cfg, nil
}

func (c Config) ScheduleConfig() ScheduleConfig {
	return ScheduleConfig{
		"claude_relay": {
			Enabled: c.Collectors.ClaudeRelay.Enabled,
			Cron:    c.Collectors.ClaudeRelay.Cron,
			Timeout: c.Collectors.ClaudeRelay.Timeout(),
		},
		"sub2api": {
			Enabled: c.Collectors.Sub2API.Enabled,
			Cron:    c.Collectors.Sub2API.Cron,
			Timeout: c.Collectors.Sub2API.Timeout(),
		},
		"feishu": {
			Enabled: c.Collectors.Feishu.Enabled,
			Cron:    c.Collectors.Feishu.Cron,
			Timeout: c.Collectors.Feishu.Timeout(),
		},
		"claude_local": {
			Enabled: c.Collectors.ClaudeLocal.Enabled,
			Cron:    c.Collectors.ClaudeLocal.Cron,
			Timeout: c.Collectors.ClaudeLocal.Timeout(),
		},
		"codex_local": {
			Enabled: c.Collectors.CodexLocal.Enabled,
			Cron:    c.Collectors.CodexLocal.Cron,
			Timeout: c.Collectors.CodexLocal.Timeout(),
		},
		"cpa": {
			Enabled: c.Collectors.CPA.Enabled,
			Cron:    c.Collectors.CPA.Cron,
			Timeout: c.Collectors.CPA.Timeout(),
		},
		"antigravity": {
			Enabled: c.Collectors.Antigravity.Enabled,
			Cron:    c.Collectors.Antigravity.Cron,
			Timeout: c.Collectors.Antigravity.Timeout(),
		},
	}
}

func (s ServerConfig) Address() string {
	host := strings.TrimSpace(s.Host)
	if host == "" {
		host = defaultHost
	}
	return net.JoinHostPort(host, strconv.Itoa(s.Port))
}

func (s ServerConfig) ReadTimeout() time.Duration {
	return time.Duration(s.ReadTimeoutSeconds) * time.Second
}

func (s ServerConfig) WriteTimeout() time.Duration {
	return time.Duration(s.WriteTimeoutSeconds) * time.Second
}

func (s ServerConfig) ShutdownTimeout() time.Duration {
	return time.Duration(s.ShutdownTimeoutSeconds) * time.Second
}

func (c HTTPCollectorConfig) Timeout() time.Duration {
	return time.Duration(c.TimeoutSeconds) * time.Second
}

func (c FeishuCollectorConfig) Timeout() time.Duration {
	return time.Duration(c.TimeoutSeconds) * time.Second
}

func (c LocalCollectorConfig) Timeout() time.Duration {
	return time.Duration(c.TimeoutSeconds) * time.Second
}

func (c LocalCodexOnlineConfig) Timeout() time.Duration {
	return time.Duration(c.TimeoutSeconds) * time.Second
}

func (c LocalCodexOnlineConfig) StaleAfter() time.Duration {
	return time.Duration(c.StaleAfterSec) * time.Second
}

func (c LocalCodexOnlineConfig) QuotaInterval() time.Duration {
	if c.QuotaIntervalSeconds <= 0 {
		return 0
	}
	return time.Duration(c.QuotaIntervalSeconds) * time.Second
}

func (c *Config) applyDefaults() {
	if c.Dashboard.Template == "" {
		c.Dashboard.Template = "trio"
	}
	if strings.TrimSpace(c.Server.Host) == "" {
		if envHost := strings.TrimSpace(os.Getenv("SERVER_HOST")); envHost != "" {
			c.Server.Host = envHost
		} else if envHost := strings.TrimSpace(os.Getenv("HOST")); envHost != "" {
			c.Server.Host = envHost
		} else {
			c.Server.Host = defaultHost
		}
	}
	if c.Server.Port == 0 {
		c.Server.Port = defaultPort
	}
	if c.Server.ReadTimeoutSeconds == 0 {
		c.Server.ReadTimeoutSeconds = defaultReadTimeoutSeconds
	}
	if c.Server.WriteTimeoutSeconds == 0 {
		c.Server.WriteTimeoutSeconds = defaultWriteTimeoutSeconds
	}
	if c.Server.ShutdownTimeoutSeconds == 0 {
		c.Server.ShutdownTimeoutSeconds = defaultShutdownTimeoutSeconds
	}
	if c.Store.Type == "" {
		c.Store.Type = defaultStoreType
	}
	if c.Store.SQLitePath == "" {
		c.Store.SQLitePath = defaultSQLitePath
	}
	if c.Log.Level == "" {
		c.Log.Level = defaultLogLevel
	}

	c.Collectors.ClaudeRelay.applyDefaults()
	c.Collectors.Sub2API.applyDefaults()
	c.Collectors.Feishu.applyDefaults()
	c.Collectors.ClaudeLocal.applyDefaults("claude_local")
	c.Collectors.CodexLocal.applyDefaults("codex_local")
	c.Collectors.CPA.applyDefaults()
	c.Collectors.Antigravity.applyDefaults()
}

// DashboardTemplates lists the selectable dashboard layouts.
var DashboardTemplates = []string{"trio", "codex", "deepseek-codex"}

func IsDashboardTemplate(name string) bool {
	for _, candidate := range DashboardTemplates {
		if name == candidate {
			return true
		}
	}
	return false
}

func (c Config) validate() error {
	if !IsDashboardTemplate(c.Dashboard.Template) {
		return fmt.Errorf("unsupported dashboard template %q", c.Dashboard.Template)
	}
	switch strings.ToLower(c.Store.Type) {
	case "memory", "sqlite":
	default:
		return fmt.Errorf("unsupported store type %q", c.Store.Type)
	}

	if c.Server.Port <= 0 || c.Server.Port > 65535 {
		return fmt.Errorf("invalid server port %d", c.Server.Port)
	}

	// Remote mode aggregates agent-pushed records, which only the sqlite
	// store can persist.
	if !strings.EqualFold(c.Store.Type, "sqlite") {
		if c.Collectors.ClaudeLocal.Enabled && c.Collectors.ClaudeLocal.IsRemote() {
			return fmt.Errorf("claude_local mode \"remote\" requires store.type \"sqlite\"")
		}
		if c.Collectors.CodexLocal.Enabled && c.Collectors.CodexLocal.IsRemote() {
			return fmt.Errorf("codex_local mode \"remote\" requires store.type \"sqlite\"")
		}
		if c.Collectors.CPA.Enabled {
			return fmt.Errorf("cpa collector requires store.type \"sqlite\"")
		}
		if c.Collectors.Antigravity.Enabled {
			return fmt.Errorf("antigravity collector requires store.type \"sqlite\"")
		}
	}
	if c.Collectors.CPA.Enabled && (strings.TrimSpace(c.Collectors.CPA.BaseURL) == "" || strings.TrimSpace(c.Collectors.CPA.ManagementKey) == "") {
		return fmt.Errorf("cpa collector requires base_url and management_key")
	}

	return nil
}

func (c *HTTPCollectorConfig) applyDefaults() {
	if c.TimeoutSeconds == 0 {
		c.TimeoutSeconds = defaultCollectorTimeout
	}
	if c.Headers == nil {
		c.Headers = map[string]string{}
	}

	if c.Service.BaseURL == "" {
		c.Service.BaseURL = strings.TrimSpace(c.BaseURL)
	}
	if c.Service.Headers == nil {
		if len(c.Headers) > 0 {
			c.Service.Headers = cloneStringMap(c.Headers)
		} else {
			c.Service.Headers = map[string]string{}
		}
	}
	if c.Service.Endpoints == nil {
		c.Service.Endpoints = map[string]string{}
	}
	if len(c.Service.Endpoints) == 0 && strings.TrimSpace(c.Endpoint) != "" {
		c.Service.Endpoints["default"] = strings.TrimSpace(c.Endpoint)
	}

	if c.Auth.Headers == nil {
		c.Auth.Headers = map[string]string{}
	}
	if c.Auth.Credentials == nil {
		c.Auth.Credentials = map[string]string{}
	}
	if c.Auth.Token == "" && strings.TrimSpace(c.APIKey) != "" {
		c.Auth.Token = strings.TrimSpace(c.APIKey)
	}

	switch strings.ToLower(strings.TrimSpace(c.Auth.Type)) {
	case "":
		if strings.TrimSpace(c.Auth.Token) != "" {
			c.Auth.Type = "bearer"
		} else {
			c.Auth.Type = "none"
		}
	case "none", "bearer", "login_json":
	default:
		c.Auth.Type = strings.TrimSpace(c.Auth.Type)
	}

	if c.Auth.Type != "none" && c.Auth.HeaderName == "" {
		c.Auth.HeaderName = "Authorization"
	}
	if c.Auth.Type != "none" && c.Auth.TokenPrefix == "" {
		c.Auth.TokenPrefix = "Bearer "
	}
	if strings.EqualFold(c.Auth.Type, "login_json") {
		if c.Auth.Method == "" {
			c.Auth.Method = "POST"
		}
		if c.Auth.TokenPath == "" {
			c.Auth.TokenPath = "token"
		}
	}
}

func (c *CPACollectorConfig) applyDefaults() {
	if c.TimeoutSeconds == 0 {
		c.TimeoutSeconds = defaultCollectorTimeout
	}
	if c.Cron == "" {
		// CPA keeps usage records for redis-usage-queue-retention-seconds
		// (default 60s), so drain well inside that window.
		c.Cron = "@every 30s"
	}
	c.BaseURL = strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	c.ManagementKey = strings.TrimSpace(c.ManagementKey)
	if c.Provider == "" {
		c.Provider = "claude"
	}
	if c.DisplayName == "" {
		c.DisplayName = "Claude Pro"
	}
	if c.QuotaIntervalSeconds == 0 {
		c.QuotaIntervalSeconds = 300
	}
}

func (c *AntigravityConfig) applyDefaults() {
	if c.TimeoutSeconds == 0 {
		c.TimeoutSeconds = defaultCollectorTimeout
	}
	if c.Cron == "" {
		c.Cron = "*/5 * * * *"
	}
	if c.StaleSeconds == 0 {
		c.StaleSeconds = defaultRemoteQuotaStale
	}
}

func (c *FeishuCollectorConfig) applyDefaults() {
	if c.TimeoutSeconds == 0 {
		c.TimeoutSeconds = defaultCollectorTimeout
	}
	if c.BaseURL == "" {
		c.BaseURL = "https://open.feishu.cn"
	}
	if c.Headers == nil {
		c.Headers = map[string]string{}
	}
}

func (c *LocalCollectorConfig) applyDefaults(source string) {
	if c.TimeoutSeconds == 0 {
		c.TimeoutSeconds = defaultCollectorTimeout
	}
	if c.Cron == "" {
		c.Cron = "*/5 * * * *"
	}
	if c.Mode == "" {
		c.Mode = "builtin"
	}
	if c.RemoteQuotaStaleSeconds == 0 {
		c.RemoteQuotaStaleSeconds = defaultRemoteQuotaStale
	}
	if source == "claude_local" {
		if len(c.Paths) == 0 {
			c.Paths = []string{
				"${HOME}/.config/claude/projects",
				"${HOME}/.claude/projects",
			}
		}
		if c.CCUsageBin == "" {
			c.CCUsageBin = "npx"
		}
		if len(c.CCUsageArgs) == 0 {
			c.CCUsageArgs = []string{"ccusage@latest", "--json"}
		}
		return
	}
	if source == "codex_local" {
		if len(c.Paths) == 0 {
			c.Paths = []string{"${HOME}/.codex/sessions"}
		}
		c.Online.applyDefaults()
	}
}

func (c *LocalCodexOnlineConfig) applyDefaults() {
	if c.AuthPath == "" {
		if strings.TrimSpace(os.Getenv("CODEX_HOME")) != "" {
			c.AuthPath = "${CODEX_HOME}/auth.json"
		} else {
			c.AuthPath = "${HOME}/.codex/auth.json"
		}
	}
	if c.BaseURL == "" {
		c.BaseURL = "https://chatgpt.com"
	}
	if c.TimeoutSeconds == 0 {
		c.TimeoutSeconds = defaultCodexOnlineTimeout
	}
	if c.UserAgent == "" {
		c.UserAgent = "infohub-codex-quota/1.0"
	}
	if c.StaleAfterSec == 0 {
		c.StaleAfterSec = defaultCodexOnlineStaleAfter
	}
}

func ParseLogLevel(level string) slog.Level {
	switch strings.ToLower(level) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func cloneStringMap(source map[string]string) map[string]string {
	if len(source) == 0 {
		return map[string]string{}
	}

	cloned := make(map[string]string, len(source))
	for key, value := range source {
		cloned[key] = value
	}
	return cloned
}

// LoadDotEnv loads a .env file located next to the given config file into
// the process environment (existing variables win). Exposed for the
// infohub-agent binary, which shares the same config conventions.
func LoadDotEnv(configPath string) error {
	return loadDotEnv(configPath)
}

func loadDotEnv(configPath string) error {
	dotEnvPath := filepath.Join(filepath.Dir(configPath), ".env")
	content, err := os.ReadFile(dotEnvPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read .env file: %w", err)
	}

	scanner := bufio.NewScanner(strings.NewReader(string(content)))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}

		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}

		key = strings.TrimSpace(key)
		if key == "" || os.Getenv(key) != "" {
			continue
		}

		value = strings.TrimSpace(value)
		if unquoted, ok := unquoteEnvValue(value); ok {
			value = unquoted
		}
		if err := os.Setenv(key, value); err != nil {
			return fmt.Errorf("set env %s: %w", key, err)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scan .env file: %w", err)
	}

	return nil
}

func unquoteEnvValue(value string) (string, bool) {
	if len(value) < 2 {
		return value, false
	}
	if (strings.HasPrefix(value, "\"") && strings.HasSuffix(value, "\"")) ||
		(strings.HasPrefix(value, "'") && strings.HasSuffix(value, "'")) {
		return value[1 : len(value)-1], true
	}
	return value, false
}
