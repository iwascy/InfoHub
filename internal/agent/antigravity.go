package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"infohub/internal/localscan"
	"infohub/internal/model"
	"infohub/internal/store"
)

const (
	antigravitySource        = "antigravity"
	antigravityManagedBy     = "infohub-agent"
	antigravityUserAgent     = "antigravity/hub/2.23.0 darwin/arm64"
	antigravityTokenURL      = "https://oauth2.googleapis.com/token"
	antigravityTokenRefresh  = 2 * time.Minute
	antigravitySwitchMaxAge  = 30 * time.Minute
	antigravityAuthCooldown  = 30 * time.Minute
	antigravityErrorCooldown = 10 * time.Minute
)

// The daily host serves Antigravity traffic and reports live quota; the prod
// host is a fallback that may return a static 100%.
var defaultAntigravityHosts = []string{
	"https://daily-cloudcode-pa.googleapis.com",
	"https://cloudcode-pa.googleapis.com",
}

// QuotaGroup 表示单个账号下的独立限额模型池。
type QuotaGroup struct {
	Email    string
	Name     string
	FiveHour localscan.QuotaObservation
	Week     localscan.QuotaObservation
}

// AntigravityQuotaClient 读取 OAuth token 文件并低频查询 Cloud Code 额度汇总。
// 对于外部（如客户端自带）token 文件始终只读不写；仅对 infohub-agent 自管的独立授权文件在轮换时更新。
type AntigravityQuotaClient struct {
	cfg        AntigravityConfig
	httpClient *http.Client
	hosts      []string
	tokenURL   string
	now        func() time.Time
	runSwitch  func(ctx context.Context, args ...string) ([]byte, error)

	mu            sync.Mutex
	accountEmail  string
	accessToken   string
	expiresAt     time.Time
	project       string
	projectLoaded bool

	cachedGroups  []QuotaGroup
	cachedAt      time.Time
	cooldownUntil time.Time
	cooldownErr   error
}

type antigravityTokenFile struct {
	ManagedBy string `json:"managed_by,omitempty"`
	Email     string `json:"email,omitempty"`
	Token     struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		Expiry       string `json:"expiry"`
	} `json:"token"`
}

func NewAntigravityQuotaClient(cfg AntigravityConfig) *AntigravityQuotaClient {
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	return &AntigravityQuotaClient{
		cfg:          cfg,
		httpClient:   &http.Client{Timeout: timeout},
		hosts:        defaultAntigravityHosts,
		tokenURL:     antigravityTokenURL,
		now:          time.Now,
		accountEmail: strings.ToLower(strings.TrimSpace(cfg.Email)),
	}
}

// AntigravityMultiClient 聚合同一台机器上的多个 Antigravity 账号客户端，
// 每个账号独立维护 token、project 与缓存冷却，单账号失败不影响其他账号上报。
type AntigravityMultiClient struct {
	clients []*AntigravityQuotaClient
	logger  *slog.Logger
}

// NewAntigravityFetcher 按配置返回单账号或多账号 Antigravity 采集客户端。
func NewAntigravityFetcher(cfg AntigravityConfig, logger *slog.Logger) groupFetcher {
	accounts := cfg.resolvedAccounts()
	if len(accounts) <= 1 {
		singleCfg := cfg
		if len(accounts) == 1 {
			singleCfg.Email = accounts[0].Email
			singleCfg.TokenPath = accounts[0].TokenPath
		}
		return NewAntigravityQuotaClient(singleCfg)
	}
	clients := make([]*AntigravityQuotaClient, 0, len(accounts))
	for _, acc := range accounts {
		subCfg := cfg
		subCfg.Email = acc.Email
		subCfg.TokenPath = acc.TokenPath
		subCfg.Accounts = nil
		clients = append(clients, NewAntigravityQuotaClient(subCfg))
	}
	return &AntigravityMultiClient{clients: clients, logger: logger}
}

func (m *AntigravityMultiClient) FetchGroups(ctx context.Context) ([]QuotaGroup, error) {
	var (
		all  []QuotaGroup
		errs []string
	)
	for _, client := range m.clients {
		groups, err := client.FetchGroups(ctx)
		if err != nil {
			label := firstNonEmptyStr(client.cfg.Email, client.cfg.TokenPath)
			errs = append(errs, fmt.Sprintf("%s: %v", label, err))
			if m.logger != nil {
				m.logger.Warn("antigravity account quota fetch failed", "account", label, "error", err)
			}
			continue
		}
		all = append(all, groups...)
	}
	if len(all) > 0 {
		return all, nil
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil, nil
}

func (m *AntigravityMultiClient) FetchUsageRecords(ctx context.Context) ([]store.LocalUsageRecord, error) {
	if len(m.clients) == 0 {
		return nil, nil
	}
	return m.clients[0].FetchUsageRecords(ctx)
}

func (c *AntigravityQuotaClient) FetchGroups(ctx context.Context) ([]QuotaGroup, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	if interval := c.cfg.quotaInterval(); interval > 0 {
		if !c.cachedAt.IsZero() && now.Sub(c.cachedAt) < interval && !anyGroupWindowResetPassed(c.cachedGroups, now) {
			return append([]QuotaGroup(nil), c.cachedGroups...), nil
		}
		if !c.cooldownUntil.IsZero() && now.Before(c.cooldownUntil) && c.cooldownErr != nil {
			return nil, c.cooldownErr
		}
	}

	token, err := c.token(ctx)
	if err != nil {
		if groups, switchErr := c.fallbackSwitchGroups(ctx); switchErr == nil && len(groups) > 0 {
			return groups, nil
		}
		c.recordFailure(now, err)
		return nil, err
	}
	if !c.projectLoaded {
		project, projErr := c.loadProject(ctx, token)
		if projErr == nil {
			c.project = project
			c.projectLoaded = true
		} else if strings.Contains(projErr.Error(), "no cloudaicompanionProject") {
			// 个人 Google AI 订阅账号可能不返回 cloudaicompanionProject，允许空请求体查询额度。
			c.project = ""
			c.projectLoaded = true
		} else {
			if groups, switchErr := c.fallbackSwitchGroups(ctx); switchErr == nil && len(groups) > 0 {
				return groups, nil
			}
			c.recordFailure(now, projErr)
			return nil, projErr
		}
	}

	var lastErr error
	for _, host := range c.hosts {
		groups, callErr := c.fetchHostQuotaSummary(ctx, token, host)
		if callErr != nil {
			lastErr = callErr
			continue
		}
		c.cachedGroups = append([]QuotaGroup(nil), groups...)
		c.cachedAt = now
		c.cooldownUntil = time.Time{}
		c.cooldownErr = nil
		return groups, nil
	}
	if groups, switchErr := c.fallbackSwitchGroups(ctx); switchErr == nil && len(groups) > 0 {
		return groups, nil
	}
	c.recordFailure(now, lastErr)
	return nil, lastErr
}

// fetchHostQuotaSummary 请求单个上游域名的额度汇总；若携带 project 返回 403，自动以空请求体重试一次。
func (c *AntigravityQuotaClient) fetchHostQuotaSummary(ctx context.Context, token, host string) ([]QuotaGroup, error) {
	type quotaSummaryResponse struct {
		Groups []struct {
			DisplayName string `json:"displayName"`
			Buckets     []struct {
				Window            string   `json:"window"`
				RemainingFraction *float64 `json:"remainingFraction"`
				ResetTime         string   `json:"resetTime"`
				IsExhausted       bool     `json:"isExhausted"`
			} `json:"buckets"`
		} `json:"groups"`
	}

	body := map[string]string{}
	if c.project != "" {
		body["project"] = c.project
	}
	var summary quotaSummaryResponse
	err := c.call(ctx, token, host+"/v1internal:retrieveUserQuotaSummary", body, &summary)
	if err != nil && c.project != "" && strings.Contains(err.Error(), "status 403") {
		err = c.call(ctx, token, host+"/v1internal:retrieveUserQuotaSummary", map[string]string{}, &summary)
		if err == nil {
			c.project = ""
		}
	}
	if err != nil {
		return nil, err
	}

	var groups []QuotaGroup
	for _, raw := range summary.Groups {
		name := strings.TrimSpace(raw.DisplayName)
		if !c.cfg.includes(name) {
			continue
		}
		group := QuotaGroup{Email: c.accountEmail, Name: name}
		for _, bucket := range raw.Buckets {
			// Proto JSON 会省略值为 0 的 remainingFraction，缺失或标记耗尽时按 0 处理。
			remaining := 0.0
			if bucket.RemainingFraction != nil && !bucket.IsExhausted {
				remaining = *bucket.RemainingFraction
			}
			observation := localscan.QuotaObservation{OK: true, UsedPercent: clampUsed((1 - remaining) * 100), ResetAt: bucket.ResetTime}
			switch strings.ToLower(bucket.Window) {
			case "5h":
				group.FiveHour = observation
			case "weekly":
				group.Week = observation
			}
		}
		if group.FiveHour.OK || group.Week.OK {
			groups = append(groups, group)
		}
	}
	return groups, nil
}

func (c *AntigravityQuotaClient) fallbackSwitchGroups(ctx context.Context) ([]QuotaGroup, error) {
	if c.cfg.DisableSwitchQuota {
		return nil, os.ErrNotExist
	}
	return c.fetchSwitchQuotaGroups(ctx)
}

func (c *AntigravityQuotaClient) recordFailure(now time.Time, err error) {
	if err == nil || c.cfg.quotaInterval() <= 0 {
		return
	}
	msg := err.Error()
	// 本地尚未放置 token 文件时不设长冷却，授权写入后下一轮即可立即生效。
	if strings.Contains(msg, "no such file") {
		return
	}
	cooldown := antigravityErrorCooldown
	if strings.Contains(msg, "status 401") || strings.Contains(msg, "status 403") || strings.Contains(msg, "invalid_grant") {
		cooldown = antigravityAuthCooldown
	}
	c.cooldownUntil = now.Add(cooldown)
	c.cooldownErr = err
}

func anyGroupWindowResetPassed(groups []QuotaGroup, now time.Time) bool {
	for _, g := range groups {
		for _, reset := range []string{g.FiveHour.ResetAt, g.Week.ResetAt} {
			if parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(reset)); err == nil && !parsed.After(now) {
				return true
			}
		}
	}
	return false
}

type agySwitchTokenBucket struct {
	InputTokens  float64 `json:"input_tokens"`
	OutputTokens float64 `json:"output_tokens"`
	CachedTokens float64 `json:"cached_tokens"`
	TotalTokens  float64 `json:"total_tokens"`
}

func (b agySwitchTokenBucket) total() float64 {
	if b.TotalTokens > 0 {
		return b.TotalTokens
	}
	return b.InputTokens + b.OutputTokens + b.CachedTokens
}

// FetchUsageRecords 汇总读取 AntiGravity Switch（原生客户端）与 T3 Code 本地会话的每日 Token 消耗，
// 统一归入 antigravity 数据源上报给服务端进行聚合统计。
func (c *AntigravityQuotaClient) FetchUsageRecords(ctx context.Context) ([]store.LocalUsageRecord, error) {
	switchRecords, switchErr := c.fetchSwitchUsageRecords(ctx)
	t3Records, t3Err := c.fetchT3UsageRecords(ctx)

	records := make([]store.LocalUsageRecord, 0, len(switchRecords)+len(t3Records))
	records = append(records, switchRecords...)
	records = append(records, t3Records...)
	if len(records) > 0 {
		return records, nil
	}
	if switchErr != nil {
		return nil, switchErr
	}
	return nil, t3Err
}

// fetchSwitchUsageRecords 通过只读 CLI（`agy-switch stats --json`）读取原生客户端每日 Token 汇总；
// 未安装该 CLI 时返回 nil, nil，不影响 OAuth 额度与 T3 Code 用量采集。
func (c *AntigravityQuotaClient) fetchSwitchUsageRecords(ctx context.Context) ([]store.LocalUsageRecord, error) {
	output, err := c.execSwitch(ctx, "stats", "--json")
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var payload struct {
		SchemaVersion int                  `json:"schema_version"`
		Today         agySwitchTokenBucket `json:"today"`
		Daily         []struct {
			Date string `json:"date"`
			agySwitchTokenBucket
		} `json:"daily"`
	}
	if err := json.Unmarshal(output, &payload); err != nil {
		return nil, fmt.Errorf("decode agy-switch stats: %w", err)
	}
	if payload.SchemaVersion != 0 && payload.SchemaVersion != 1 {
		return nil, fmt.Errorf("unsupported agy-switch stats schema_version %d", payload.SchemaVersion)
	}

	now := c.now().In(model.ShanghaiLocation)
	today, weekStart := model.UsageDates(now)
	weekBegin, _ := time.ParseInLocation("2006-01-02", weekStart, model.ShanghaiLocation)
	cutoff := weekBegin.AddDate(0, 0, -7)

	var records []store.LocalUsageRecord
	seenToday := false
	for _, day := range payload.Daily {
		date := strings.TrimSpace(day.Date)
		dayAt, err := time.ParseInLocation("2006-01-02", date, model.ShanghaiLocation)
		if err != nil || dayAt.Before(cutoff) {
			continue
		}
		bucket := day.agySwitchTokenBucket
		if date == today {
			seenToday = true
			if payload.Today.total() > bucket.total() {
				bucket = payload.Today
			}
		}
		records = append(records, switchUsageRecord(date, dayAt, bucket))
	}
	if !seenToday && payload.Today.total() > 0 {
		if todayAt, err := time.ParseInLocation("2006-01-02", today, model.ShanghaiLocation); err == nil {
			records = append(records, switchUsageRecord(today, todayAt, payload.Today))
		}
	}
	return records, nil
}

func switchUsageRecord(date string, at time.Time, bucket agySwitchTokenBucket) store.LocalUsageRecord {
	return dailyAntigravityUsageRecord("agy-switch", date, at, bucket)
}

func dailyAntigravityUsageRecord(prefix, date string, at time.Time, bucket agySwitchTokenBucket) store.LocalUsageRecord {
	return store.LocalUsageRecord{
		FilePath:      prefix + ":" + date,
		ByteOffset:    0,
		At:            at,
		Input:         bucket.InputTokens,
		Output:        bucket.OutputTokens,
		CacheRead:     bucket.CachedTokens,
		Total:         bucket.total(),
		Quota5hUsed:   -1,
		QuotaWeekUsed: -1,
	}
}

func (c *AntigravityQuotaClient) fetchSwitchQuotaGroups(ctx context.Context) ([]QuotaGroup, error) {
	output, err := c.execSwitch(ctx, "quota", "--json")
	if err != nil {
		return nil, err
	}
	var payload struct {
		SchemaVersion int `json:"schema_version"`
		Account       struct {
			Email string `json:"email"`
		} `json:"account"`
		Email string `json:"email"`
		Quota struct {
			LastUpdated int64 `json:"last_updated"`
			IsForbidden bool  `json:"is_forbidden"`
			QuotaGroups []struct {
				DisplayName string `json:"display_name"`
				Buckets     []struct {
					Window                 string  `json:"window"`
					RemainingFraction      float64 `json:"remaining_fraction"`
					RemainingFractionKnown bool    `json:"remaining_fraction_known"`
					ResetTime              string  `json:"reset_time"`
				} `json:"buckets"`
			} `json:"quota_groups"`
		} `json:"quota"`
	}
	if err := json.Unmarshal(output, &payload); err != nil {
		return nil, fmt.Errorf("decode agy-switch quota: %w", err)
	}
	if payload.SchemaVersion != 0 && payload.SchemaVersion != 1 {
		return nil, fmt.Errorf("unsupported agy-switch quota schema_version %d", payload.SchemaVersion)
	}
	if payload.Quota.IsForbidden {
		return nil, fmt.Errorf("agy-switch quota is forbidden")
	}
	if payload.Quota.LastUpdated > 0 && c.now().Sub(time.Unix(payload.Quota.LastUpdated, 0)) > antigravitySwitchMaxAge {
		return nil, fmt.Errorf("agy-switch quota is stale")
	}
	email := strings.ToLower(firstNonEmptyStr(c.accountEmail, payload.Account.Email, payload.Email))
	var groups []QuotaGroup
	for _, raw := range payload.Quota.QuotaGroups {
		name := strings.TrimSpace(raw.DisplayName)
		if !c.cfg.includes(name) {
			continue
		}
		group := QuotaGroup{Email: email, Name: name}
		for _, bucket := range raw.Buckets {
			if !bucket.RemainingFractionKnown {
				continue
			}
			observation := localscan.QuotaObservation{OK: true, UsedPercent: clampUsed((1 - bucket.RemainingFraction) * 100), ResetAt: bucket.ResetTime}
			switch strings.ToLower(bucket.Window) {
			case "5h":
				group.FiveHour = observation
			case "weekly":
				group.Week = observation
			}
		}
		if group.FiveHour.OK || group.Week.OK {
			groups = append(groups, group)
		}
	}
	return groups, nil
}

func (c *AntigravityQuotaClient) execSwitch(ctx context.Context, args ...string) ([]byte, error) {
	if c.runSwitch != nil {
		return c.runSwitch(ctx, args...)
	}
	cli := strings.TrimSpace(expandHome(c.cfg.SwitchCLIPath))
	if cli == "" {
		return nil, os.ErrNotExist
	}
	if _, err := os.Stat(cli); err != nil {
		return nil, err
	}
	timeout := time.Duration(c.cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	output, err := exec.CommandContext(cmdCtx, cli, args...).Output()
	if err != nil {
		return nil, fmt.Errorf("run agy-switch %s: %w", strings.Join(args, " "), err)
	}
	return output, nil
}

func (c *AntigravityQuotaClient) token(ctx context.Context) (string, error) {
	now := c.now()
	if c.accessToken != "" && now.Add(antigravityTokenRefresh).Before(c.expiresAt) {
		return c.accessToken, nil
	}
	content, err := os.ReadFile(expandHome(c.cfg.TokenPath))
	if err != nil {
		return "", fmt.Errorf("read antigravity token: %w", err)
	}
	var file antigravityTokenFile
	if err := json.Unmarshal(content, &file); err != nil {
		return "", fmt.Errorf("decode antigravity token: %w", err)
	}
	if c.accountEmail == "" && strings.TrimSpace(file.Email) != "" {
		c.accountEmail = strings.ToLower(strings.TrimSpace(file.Email))
	}
	if expiry, err := time.Parse(time.RFC3339Nano, file.Token.Expiry); err == nil && file.Token.AccessToken != "" && now.Add(antigravityTokenRefresh).Before(expiry) {
		c.accessToken, c.expiresAt = file.Token.AccessToken, expiry
		return c.accessToken, nil
	}
	if file.Token.RefreshToken == "" {
		return "", fmt.Errorf("antigravity token expired and has no refresh_token; sign in to Antigravity")
	}
	if c.cfg.ClientID == "" || c.cfg.ClientSecret == "" {
		return "", fmt.Errorf("antigravity token expired; set antigravity.client_id and client_secret to refresh it")
	}

	form := url.Values{
		"client_id":     {c.cfg.ClientID},
		"client_secret": {c.cfg.ClientSecret},
		"refresh_token": {file.Token.RefreshToken},
		"grant_type":    {"refresh_token"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var refreshed struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := c.do(req, &refreshed); err != nil {
		return "", fmt.Errorf("refresh antigravity token: %w", err)
	}
	if refreshed.AccessToken == "" {
		return "", fmt.Errorf("refresh antigravity token: empty access_token")
	}
	c.accessToken = refreshed.AccessToken
	c.expiresAt = now.Add(time.Duration(refreshed.ExpiresIn) * time.Second)

	// 仅当凭据文件由 infohub-agent 自管时写回刷新结果，避免进程重启重复刷新并支持 refresh_token 轮换。
	if file.ManagedBy == antigravityManagedBy {
		file.Token.AccessToken = c.accessToken
		file.Token.Expiry = c.expiresAt.UTC().Format(time.RFC3339Nano)
		if strings.TrimSpace(refreshed.RefreshToken) != "" {
			file.Token.RefreshToken = strings.TrimSpace(refreshed.RefreshToken)
		}
		_ = writeManagedTokenFile(expandHome(c.cfg.TokenPath), file)
	}
	return c.accessToken, nil
}

func writeManagedTokenFile(path string, file antigravityTokenFile) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, encoded, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (c *AntigravityQuotaClient) loadProject(ctx context.Context, token string) (string, error) {
	var payload struct {
		Project json.RawMessage `json:"cloudaicompanionProject"`
	}
	if err := c.call(ctx, token, c.hosts[0]+"/v1internal:loadCodeAssist", map[string]any{"metadata": map[string]string{"ideType": "ANTIGRAVITY"}}, &payload); err != nil {
		return "", fmt.Errorf("load antigravity project: %w", err)
	}
	var project string
	if json.Unmarshal(payload.Project, &project) != nil {
		var object struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(payload.Project, &object)
		project = object.ID
	}
	if project == "" {
		return "", fmt.Errorf("load antigravity project: response has no cloudaicompanionProject")
	}
	return project, nil
}

func (c *AntigravityQuotaClient) call(ctx context.Context, token, endpoint string, body any, target any) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	// Upstream filters quota groups by client; this UA returns the Gemini groups.
	req.Header.Set("User-Agent", antigravityUserAgent)
	err = c.do(req, target)
	if err != nil && strings.Contains(err.Error(), "status 401") {
		c.accessToken = ""
	}
	return err
}

func (c *AntigravityQuotaClient) do(req *http.Request, target any) error {
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Google error bodies carry no secrets; keep them short in logs.
		message := strings.TrimSpace(string(payload))
		if len(message) > 200 {
			message = message[:200]
		}
		return fmt.Errorf("%s status %d: %s", req.URL.Host, resp.StatusCode, message)
	}
	return json.Unmarshal(payload, target)
}

func clampUsed(value float64) float64 {
	return min(max(value, 0), 100)
}

func expandHome(path string) string {
	path = os.ExpandEnv(path)
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return home + path[1:]
		}
	}
	return path
}
