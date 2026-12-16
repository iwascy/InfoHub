package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"infohub/internal/collector"
	"infohub/internal/config"
	"infohub/internal/localscan"
)

const (
	defaultCodexQuotaTimeout         = 15 * time.Second
	defaultCodexQuotaIntervalSeconds = 1200
	codexQuotaErrorCooldown          = 10 * time.Minute
)

var defaultCodexCLIPaths = []string{
	"/opt/homebrew/bin/codex",
	"/usr/local/bin/codex",
	"/Applications/ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex",
	"/Applications/Codex.app/Contents/Resources/codex",
}

type codexOnlineFallback interface {
	FetchRateLimits(context.Context) (localscan.RateLimits, bool, error)
	LastStatus() string
}

// CodexQuotaClient 优先通过官方 `codex app-server --stdio` JSON-RPC 读取当前登录账号与限额，
// 内置低频缓存与窗口重置感知，并在 app-server 不可用时降级到 wham/usage HTTP 兜底。
type CodexQuotaClient struct {
	cfg      config.LocalCodexOnlineConfig
	logger   *slog.Logger
	now      func() time.Time
	fallback codexOnlineFallback
	runRPC   func(ctx context.Context, cliPath string) (localscan.RateLimits, error)
	findCLI  func() string

	mu            sync.Mutex
	cached        localscan.RateLimits
	cachedAt      time.Time
	cooldownUntil time.Time
	lastStatus    string
}

func NewCodexQuotaClient(cfg config.LocalCodexOnlineConfig, logger *slog.Logger) *CodexQuotaClient {
	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = int(defaultCodexQuotaTimeout / time.Second)
	}
	if cfg.QuotaIntervalSeconds <= 0 {
		cfg.QuotaIntervalSeconds = defaultCodexQuotaIntervalSeconds
	}
	if cfg.StaleAfterSec <= 0 {
		cfg.StaleAfterSec = cfg.QuotaIntervalSeconds
	}

	client := &CodexQuotaClient{
		cfg:        cfg,
		logger:     logger,
		now:        time.Now,
		fallback:   collector.NewCodexOnlineQuotaClient(cfg, logger),
		lastStatus: "disabled",
	}
	client.runRPC = client.fetchViaAppServer
	client.findCLI = client.resolveCLIPath
	return client
}

// FetchRateLimits 返回官方 Codex 账号邮箱与 5H/周限额观测，遵循低频缓存与失败冷却。
func (c *CodexQuotaClient) FetchRateLimits(ctx context.Context) (localscan.RateLimits, bool, error) {
	if c == nil {
		return localscan.RateLimits{}, false, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	if interval := c.cfg.QuotaInterval(); interval > 0 && !c.cachedAt.IsZero() && c.cached.HasAny() {
		if now.Sub(c.cachedAt) < interval && !codexRateLimitsResetPassed(c.cached, now) {
			c.lastStatus = "ok"
			return c.cached, true, nil
		}
	}
	if !c.cooldownUntil.IsZero() && now.Before(c.cooldownUntil) {
		return localscan.RateLimits{}, false, nil
	}

	var appServerErr error
	if !c.cfg.DisableAppServer {
		cliPath := strings.TrimSpace(c.findCLI())
		if cliPath != "" {
			limits, err := c.runRPC(ctx, cliPath)
			if err == nil && limits.HasAny() {
				c.cached = limits
				c.cachedAt = now
				c.cooldownUntil = time.Time{}
				c.lastStatus = "ok"
				if c.logger != nil {
					c.logger.Debug("codex app-server quota fetched",
						"email", limits.Email,
						"has_5h", limits.FiveHour.OK,
						"has_week", limits.Week.OK,
					)
				}
				return limits, true, nil
			}
			appServerErr = err
			if c.logger != nil && err != nil {
				c.logger.Warn("codex app-server quota failed; falling back to wham/usage", "cli", cliPath, "error", err)
			}
		} else {
			appServerErr = errors.New("codex CLI binary not found")
			if c.logger != nil {
				c.logger.Debug("codex CLI binary not found; falling back to wham/usage")
			}
		}
	}

	if c.fallback != nil {
		limits, ok, err := c.fallback.FetchRateLimits(ctx)
		if err == nil && ok && limits.HasAny() {
			c.cached = limits
			c.cachedAt = now
			c.cooldownUntil = time.Time{}
			c.lastStatus = "ok"
			return limits, true, nil
		}
		if status := strings.TrimSpace(c.fallback.LastStatus()); status != "" {
			c.lastStatus = status
		} else {
			c.lastStatus = "transport_error"
		}
		if err != nil && c.logger != nil {
			c.logger.Warn("codex wham/usage fallback failed", "error", err)
		}
	} else if appServerErr != nil {
		c.lastStatus = "transport_error"
	}

	c.cooldownUntil = now.Add(codexQuotaErrorCooldown)
	return localscan.RateLimits{}, false, nil
}

func (c *CodexQuotaClient) LastStatus() string {
	if c == nil {
		return "disabled"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if strings.TrimSpace(c.lastStatus) == "" {
		return "disabled"
	}
	return c.lastStatus
}

func (c *CodexQuotaClient) resolveCLIPath() string {
	if configured := expandHome(c.cfg.CLIPath); configured != "" {
		if info, err := os.Stat(configured); err == nil && !info.IsDir() {
			return configured
		}
	}
	if path, err := exec.LookPath("codex"); err == nil && strings.TrimSpace(path) != "" {
		return path
	}
	for _, candidate := range defaultCodexCLIPaths {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

func (c *CodexQuotaClient) fetchViaAppServer(ctx context.Context, cliPath string) (localscan.RateLimits, error) {
	timeout := c.cfg.Timeout()
	if timeout <= 0 {
		timeout = defaultCodexQuotaTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, cliPath, "app-server", "--stdio")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return localscan.RateLimits{}, fmt.Errorf("codex app-server stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return localscan.RateLimits{}, fmt.Errorf("codex app-server stdout pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return localscan.RateLimits{}, fmt.Errorf("start codex app-server: %w", err)
	}

	cleanup := func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}

	requests := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"infohub-agent","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","method":"initialized","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"account/read","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"account/rateLimits/read","params":{}}`,
	}
	for _, line := range requests {
		if _, err := io.WriteString(stdin, line+"\n"); err != nil {
			cleanup()
			return localscan.RateLimits{}, fmt.Errorf("write codex app-server rpc: %w", err)
		}
	}

	var (
		accountResult    map[string]any
		rateLimitsResult map[string]any
		gotAccount       bool
		gotRateLimits    bool
		rpcErr           error
	)

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		id, result, errMsg, ok := decodeCodexRPCResponse(line)
		if !ok {
			continue
		}
		switch id {
		case 2:
			gotAccount = true
			if errMsg != "" {
				rpcErr = fmt.Errorf("account/read: %s", errMsg)
			} else {
				accountResult = result
			}
		case 3:
			gotRateLimits = true
			if errMsg != "" {
				rpcErr = fmt.Errorf("account/rateLimits/read: %s", errMsg)
			} else {
				rateLimitsResult = result
			}
		}
		if gotAccount && gotRateLimits {
			break
		}
	}
	scanErr := scanner.Err()
	cleanup()

	if rpcErr != nil {
		return localscan.RateLimits{}, rpcErr
	}
	if !gotRateLimits {
		if runCtx.Err() != nil {
			return localscan.RateLimits{}, fmt.Errorf("codex app-server timeout: %w", runCtx.Err())
		}
		if scanErr != nil {
			return localscan.RateLimits{}, fmt.Errorf("read codex app-server stdout: %w", scanErr)
		}
		detail := strings.TrimSpace(stderr.String())
		if len(detail) > 200 {
			detail = detail[:200]
		}
		if detail != "" {
			return localscan.RateLimits{}, fmt.Errorf("codex app-server exited before rateLimits response: %s", detail)
		}
		return localscan.RateLimits{}, errors.New("codex app-server exited before rateLimits response")
	}

	limits, ok := parseCodexAppServerRateLimits(accountResult, rateLimitsResult)
	if !ok {
		return localscan.RateLimits{}, errors.New("codex app-server response missing rate limits")
	}
	return limits, nil
}

func decodeCodexRPCResponse(line string) (int, map[string]any, string, bool) {
	var payload map[string]any
	decoder := json.NewDecoder(strings.NewReader(line))
	decoder.UseNumber()
	if err := decoder.Decode(&payload); err != nil {
		return 0, nil, "", false
	}
	idVal, ok := localscan.FloatValue(payload["id"])
	if !ok {
		return 0, nil, "", false
	}
	if errObj, ok := payload["error"].(map[string]any); ok {
		msg := strings.TrimSpace(localscan.FirstNestedString(errObj, "message"))
		if msg == "" {
			msg = "rpc error"
		}
		return int(idVal), nil, msg, true
	}
	result, _ := payload["result"].(map[string]any)
	return int(idVal), result, "", true
}

// parseCodexAppServerRateLimits 从 account/read 与 account/rateLimits/read 响应解析邮箱与 5H/周限额。
func parseCodexAppServerRateLimits(accountResult, rateLimitsResult map[string]any) (localscan.RateLimits, bool) {
	if len(rateLimitsResult) == 0 {
		return localscan.RateLimits{}, false
	}
	rateLimitsMap, ok := localscan.FirstNestedMap(rateLimitsResult,
		"rateLimits",
		"rateLimitsByLimitId.codex",
		"rate_limits",
		"rate_limit",
	)
	if !ok {
		return localscan.RateLimits{}, false
	}
	limits := localscan.ExtractCodexRateLimitsMap(rateLimitsMap)
	if !limits.HasAny() {
		return localscan.RateLimits{}, false
	}
	if len(accountResult) > 0 {
		limits.Email = strings.ToLower(strings.TrimSpace(localscan.FirstNestedString(accountResult,
			"account.email",
			"email",
		)))
	}
	return limits, true
}

func codexRateLimitsResetPassed(limits localscan.RateLimits, now time.Time) bool {
	for _, obs := range []localscan.QuotaObservation{limits.FiveHour, limits.Week} {
		if !obs.OK || strings.TrimSpace(obs.ResetAt) == "" {
			continue
		}
		if resetAt, ok := localscan.ParseEventTime(obs.ResetAt); ok && !resetAt.After(now) {
			return true
		}
	}
	return false
}
