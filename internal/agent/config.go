package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"infohub/internal/config"
)

const (
	defaultIntervalSeconds         = 120
	defaultPushTimeout             = 15
	defaultClaudeQuotaTime         = 8
	defaultCodexQuotaTime          = 15
	defaultAntigravityQuotaSeconds = 1200
)

type Config struct {
	Server          ServerConfig                  `yaml:"server"`
	MachineID       string                        `yaml:"machine_id"`
	IntervalSeconds int                           `yaml:"interval_seconds"`
	StatePath       string                        `yaml:"state_path"`
	Sources         map[string]SourceConfig       `yaml:"sources"`
	ClaudeQuota     config.LocalCodexOnlineConfig `yaml:"claude_quota"`
	CodexQuota      config.LocalCodexOnlineConfig `yaml:"codex_quota"`
	Antigravity     AntigravityConfig             `yaml:"antigravity"`
	Log             config.LogConfig              `yaml:"log"`
}

// AntigravityAccountConfig 描述单个 Antigravity 账号的独立 OAuth 凭据配置。
type AntigravityAccountConfig struct {
	Email     string `yaml:"email"`
	TokenPath string `yaml:"token_path"`
}

// AntigravityConfig 控制 Antigravity 额度分组与本地 Token 用量的采集配置。
type AntigravityConfig struct {
	Enabled       bool                       `yaml:"enabled"`
	Email         string                     `yaml:"email"`
	TokenPath     string                     `yaml:"token_path"`
	Accounts      []AntigravityAccountConfig `yaml:"accounts"`
	SwitchCLIPath string                     `yaml:"switch_cli_path"`
	// T3Paths 指定 T3 Code 中 Antigravity 会话根目录，按日统计 transcript.jsonl 并与 Antigravity 汇总上报。
	T3Paths        []string `yaml:"t3_paths"`
	TimeoutSeconds int      `yaml:"timeout_seconds"`
	// QuotaIntervalSeconds 限制在线请求 retrieveUserQuotaSummary 的最小间隔（秒），
	// 窗口期内直接复用内存缓存，避免高频调用触发上游风控。
	QuotaIntervalSeconds int `yaml:"quota_interval_seconds"`
	// DisableSwitchQuota 为 true 时，不回退调用 agy-switch quota 读取第三方账号池，
	// 仅保留 agy-switch stats 的纯离线本地 Token 统计能力。
	DisableSwitchQuota bool `yaml:"disable_switch_quota"`
	// ClientID / ClientSecret 为 Antigravity 内置 OAuth 客户端凭据，用于登录授权和刷新过期 token。
	ClientID     string `yaml:"client_id"`
	ClientSecret string `yaml:"client_secret"`
	// GroupFilter 按名称子串（忽略大小写）筛选分组；留空则保留全部分组。
	GroupFilter *string `yaml:"group_filter"`
}

func (c AntigravityConfig) resolvedAccounts() []AntigravityAccountConfig {
	if len(c.Accounts) == 0 {
		return []AntigravityAccountConfig{{
			Email:     strings.ToLower(strings.TrimSpace(c.Email)),
			TokenPath: strings.TrimSpace(c.TokenPath),
		}}
	}
	accounts := make([]AntigravityAccountConfig, 0, len(c.Accounts))
	for _, acc := range c.Accounts {
		tokenPath := strings.TrimSpace(acc.TokenPath)
		if tokenPath == "" {
			continue
		}
		accounts = append(accounts, AntigravityAccountConfig{
			Email:     strings.ToLower(strings.TrimSpace(acc.Email)),
			TokenPath: tokenPath,
		})
	}
	return accounts
}

// ResolveLoginTokenPath 根据命令行参数与配置解析本次 OAuth 登录应写入的凭据路径。
func (c AntigravityConfig) ResolveLoginTokenPath(configPath, accountFlag, tokenFlag string) string {
	if p := strings.TrimSpace(tokenFlag); p != "" {
		return p
	}
	if account := strings.ToLower(strings.TrimSpace(accountFlag)); account != "" {
		for _, acc := range c.Accounts {
			if strings.EqualFold(strings.TrimSpace(acc.Email), account) && strings.TrimSpace(acc.TokenPath) != "" {
				return strings.TrimSpace(acc.TokenPath)
			}
		}
		localPart := account
		if at := strings.Index(localPart, "@"); at > 0 {
			localPart = localPart[:at]
		}
		sanitized := strings.Map(func(r rune) rune {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
				return r
			}
			return '-'
		}, localPart)
		if sanitized == "" {
			sanitized = "account"
		}
		return filepath.Join(filepath.Dir(configPath), "antigravity-token-"+sanitized+".json")
	}
	if c.TokenPath == "" || c.TokenPath == defaultLegacyAntigravityTokenPath {
		return filepath.Join(filepath.Dir(configPath), "antigravity-token.json")
	}
	return c.TokenPath
}

func (c AntigravityConfig) quotaInterval() time.Duration {
	if c.QuotaIntervalSeconds <= 0 {
		return 0
	}
	return time.Duration(c.QuotaIntervalSeconds) * time.Second
}

func (c AntigravityConfig) includes(name string) bool {
	if name == "" {
		return false
	}
	if c.GroupFilter == nil || *c.GroupFilter == "" {
		return true
	}
	return strings.Contains(strings.ToLower(name), strings.ToLower(*c.GroupFilter))
}

type ServerConfig struct {
	BaseURL        string `yaml:"base_url"`
	IngestToken    string `yaml:"ingest_token"`
	TimeoutSeconds int    `yaml:"timeout_seconds"`
}

type SourceConfig struct {
	Enabled bool     `yaml:"enabled"`
	Paths   []string `yaml:"paths"`
}

func (c Config) Interval() time.Duration {
	return time.Duration(c.IntervalSeconds) * time.Second
}

func (s ServerConfig) Timeout() time.Duration {
	return time.Duration(s.TimeoutSeconds) * time.Second
}

func LoadConfig(path string) (Config, error) {
	cfg, err := parseConfig(path)
	if err != nil {
		return cfg, err
	}
	if err := cfg.validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// LoadPrintConfig loads configuration for local print mode, where no server
// is contacted: the config file is optional (defaults apply, with online
// quota lookups enabled) and server.base_url is not required.
func LoadPrintConfig(path string) (Config, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		var cfg Config
		cfg.ClaudeQuota.Enabled = true
		cfg.CodexQuota.Enabled = true
		cfg.applyDefaults()
		return cfg, nil
	}

	cfg, err := parseConfig(path)
	if err != nil {
		return cfg, err
	}
	if err := cfg.validateSources(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// LoadLoginConfig 加载一次性 OAuth 登录所需的配置，不强制校验 server.base_url。
func LoadLoginConfig(path string) (Config, error) {
	cfg, err := parseConfig(path)
	if err != nil {
		return cfg, err
	}
	if cfg.Antigravity.TokenPath == "" || cfg.Antigravity.TokenPath == defaultLegacyAntigravityTokenPath {
		cfg.Antigravity.TokenPath = filepath.Join(filepath.Dir(path), "antigravity-token.json")
	}
	return cfg, nil
}

const defaultLegacyAntigravityTokenPath = "~/.gemini/jetski-standalone-oauth-token"

func parseConfig(path string) (Config, error) {
	var cfg Config

	if err := config.LoadDotEnv(path); err != nil {
		return cfg, err
	}

	content, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read agent config: %w", err)
	}
	expanded := os.ExpandEnv(string(content))
	if err := yaml.Unmarshal([]byte(expanded), &cfg); err != nil {
		return cfg, fmt.Errorf("parse agent config yaml: %w", err)
	}

	if strings.TrimSpace(cfg.Antigravity.TokenPath) == "" {
		siblingToken := filepath.Join(filepath.Dir(path), "antigravity-token.json")
		if _, err := os.Stat(siblingToken); err == nil {
			cfg.Antigravity.TokenPath = siblingToken
		}
	}

	cfg.applyDefaults()
	return cfg, nil
}

func (c *Config) applyDefaults() {
	if c.MachineID == "" {
		if hostname, err := os.Hostname(); err == nil {
			c.MachineID = hostname
		}
	}
	if c.IntervalSeconds == 0 {
		c.IntervalSeconds = defaultIntervalSeconds
	}
	if c.Server.TimeoutSeconds == 0 {
		c.Server.TimeoutSeconds = defaultPushTimeout
	}
	if c.StatePath == "" {
		c.StatePath = defaultStatePath()
	}
	if c.Sources == nil {
		c.Sources = map[string]SourceConfig{}
	}
	if _, ok := c.Sources["claude_local"]; !ok {
		c.Sources["claude_local"] = SourceConfig{Enabled: true}
	}
	if _, ok := c.Sources["codex_local"]; !ok {
		c.Sources["codex_local"] = SourceConfig{Enabled: true}
	}
	if source := c.Sources["claude_local"]; len(source.Paths) == 0 {
		source.Paths = []string{
			"${HOME}/.config/claude/projects",
			"${HOME}/.claude/projects",
		}
		c.Sources["claude_local"] = source
	}
	if source := c.Sources["codex_local"]; len(source.Paths) == 0 {
		source.Paths = []string{"${HOME}/.codex/sessions"}
		c.Sources["codex_local"] = source
	}
	if c.ClaudeQuota.TimeoutSeconds == 0 {
		c.ClaudeQuota.TimeoutSeconds = defaultClaudeQuotaTime
	}
	if c.CodexQuota.TimeoutSeconds == 0 {
		c.CodexQuota.TimeoutSeconds = defaultCodexQuotaTime
	}
	if c.CodexQuota.QuotaIntervalSeconds == 0 {
		c.CodexQuota.QuotaIntervalSeconds = defaultCodexQuotaIntervalSeconds
	}
	if c.Antigravity.TokenPath == "" {
		c.Antigravity.TokenPath = defaultLegacyAntigravityTokenPath
	}
	if c.Antigravity.SwitchCLIPath == "" {
		c.Antigravity.SwitchCLIPath = "/Applications/AntiGravity Switch.app/Contents/MacOS/agy-switch"
	}
	if len(c.Antigravity.T3Paths) == 0 {
		c.Antigravity.T3Paths = []string{"${HOME}/.t3/userdata/providers/antigravity"}
	}
	if c.Antigravity.TimeoutSeconds == 0 {
		c.Antigravity.TimeoutSeconds = defaultClaudeQuotaTime
	}
	if c.Antigravity.QuotaIntervalSeconds == 0 {
		c.Antigravity.QuotaIntervalSeconds = defaultAntigravityQuotaSeconds
	}
	if c.Antigravity.GroupFilter == nil {
		filter := "gemini"
		c.Antigravity.GroupFilter = &filter
	}
}

func (c Config) validate() error {
	if strings.TrimSpace(c.Server.BaseURL) == "" {
		return fmt.Errorf("server.base_url is required")
	}
	if strings.TrimSpace(c.MachineID) == "" {
		return fmt.Errorf("machine_id is required (hostname lookup failed)")
	}
	return c.validateSources()
}

func (c Config) validateSources() error {
	for name := range c.Sources {
		if name != "claude_local" && name != "codex_local" {
			return fmt.Errorf("unsupported source %q (claude_local / codex_local)", name)
		}
	}
	return nil
}

func defaultStatePath() string {
	if stateHome := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); stateHome != "" {
		return filepath.Join(stateHome, "infohub-agent", "state.json")
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "state", "infohub-agent", "state.json")
	}
	return filepath.Join(".", "infohub-agent-state.json")
}
