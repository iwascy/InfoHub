package collector

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"infohub/internal/config"
	"infohub/internal/model"
	"infohub/internal/store"
)

// AntigravitySourcePrefix 为 agent_quota_observations 表中 Antigravity 额度分组的命名空间前缀。
// 带邮箱时格式为 "antigravity:<email>|<group>"，兼容无邮箱旧格式 "antigravity:<group>"。
const AntigravitySourcePrefix = "antigravity:"

// FormatAntigravityObservationSource 将可选邮箱与模型分组名编码为存储键。
func FormatAntigravityObservationSource(email, group string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	group = strings.TrimSpace(group)
	if email != "" {
		return AntigravitySourcePrefix + email + "|" + group
	}
	return AntigravitySourcePrefix + group
}

// ParseAntigravityObservationSource 从存储键中解析邮箱与模型分组名。
func ParseAntigravityObservationSource(source string) (string, string) {
	rest := strings.TrimPrefix(source, AntigravitySourcePrefix)
	if left, right, ok := strings.Cut(rest, "|"); ok {
		return strings.ToLower(strings.TrimSpace(left)), strings.TrimSpace(right)
	}
	return "", strings.TrimSpace(rest)
}

type antigravityGroupKey struct {
	email string
	group string
}

// AntigravityCollector 将 agent 上报的 Antigravity 额度分组转换为标准配额项；服务端不持有 Google 凭据。
type AntigravityCollector struct {
	cfg   config.AntigravityConfig
	store store.AgentQuotaGroupStore
	now   func() time.Time
}

func NewAntigravityCollector(cfg config.AntigravityConfig, groupStore store.AgentQuotaGroupStore) *AntigravityCollector {
	return &AntigravityCollector{cfg: cfg, store: groupStore, now: time.Now}
}

func (c *AntigravityCollector) Name() string {
	return "antigravity"
}

func (c *AntigravityCollector) Collect(ctx context.Context) ([]model.DataItem, error) {
	if c.store == nil {
		return nil, fmt.Errorf("antigravity collector requires the sqlite store")
	}
	observations, err := c.store.ListAgentQuotaObservations(AntigravitySourcePrefix)
	if err != nil {
		return nil, err
	}
	now := c.now()
	// 多台机器可能上报同一账号与分组，保留最新一条观测。
	latest := map[antigravityGroupKey]store.AgentQuotaObservation{}
	for _, obs := range observations {
		if c.cfg.Stale() > 0 && now.Sub(obs.ObservedAt) > c.cfg.Stale() {
			continue
		}
		email, group := ParseAntigravityObservationSource(obs.Source)
		if group == "" {
			continue
		}
		key := antigravityGroupKey{email: email, group: group}
		if current, ok := latest[key]; !ok || obs.ObservedAt.After(current.ObservedAt) {
			latest[key] = obs
		}
	}
	keys := make([]antigravityGroupKey, 0, len(latest))
	for key := range latest {
		keys = append(keys, key)
	}
	// 同邮箱下将主池 "Gemini Models" 排在首位，跨邮箱按字典序稳定排列。
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].email != keys[j].email {
			return keys[i].email < keys[j].email
		}
		if (keys[i].group == "Gemini Models") != (keys[j].group == "Gemini Models") {
			return keys[i].group == "Gemini Models"
		}
		return keys[i].group < keys[j].group
	})

	var items []model.DataItem
	if usageStore, ok := c.store.(store.LocalUsageStateStore); ok {
		usageItems, err := c.usageItems(usageStore, now)
		if err != nil {
			return nil, err
		}
		items = append(items, usageItems...)
	}
	for _, key := range keys {
		obs := latest[key]
		for _, window := range []struct {
			name  string
			used  float64
			reset string
		}{
			{"5H", obs.Quota5hUsed, obs.Quota5hReset},
			{"Week", obs.QuotaWeekUsed, obs.QuotaWeekReset},
		} {
			if window.used < 0 {
				continue
			}
			if resetPassed(window.reset, now) {
				// 窗口重置时间已过时先归零并保留条目，等待 agent 下一轮上报新重置时间。
				window.used, window.reset = 0, ""
			}
			accountID := FormatAntigravityObservationSource(key.email, key.group)
			label := antigravityAccountLabel(key.email, key.group)
			item := sub2apiQuotaItem(c.Name(), accountID, label, window.name, window.used, window.reset)
			item.Extra["product"] = "antigravity"
			item.Extra["group"] = key.group
			if key.email != "" {
				item.Extra["email"] = key.email
			}
			item.Extra["machine"] = obs.Machine
			item.Extra["quota_source"] = "agent_quota_summary"
			item.Extra["observed_at"] = obs.ObservedAt.Unix()
			items = append(items, item)
		}
	}
	return items, nil
}

// antigravityAccountLabel 生成配额展示名；有邮箱时主池直接展示邮箱，无邮箱时沿用分组简称。
func antigravityAccountLabel(email, group string) string {
	shortGroup := antigravityGroupLabel(group)
	if email == "" {
		return shortGroup
	}
	if group == "Gemini Models" {
		return email
	}
	return email + " " + shortGroup
}

// antigravityGroupLabel 缩短上游分组名称以适配窄列（"Gemini Models" -> "Gemini"）。
func antigravityGroupLabel(group string) string {
	if group == "Gemini Models" {
		return "Gemini"
	}
	return group
}

func resetPassed(resetAt string, now time.Time) bool {
	parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(resetAt))
	return err == nil && !parsed.After(now)
}

func (c *AntigravityCollector) usageItems(usageStore store.LocalUsageStateStore, now time.Time) ([]model.DataItem, error) {
	local := now.In(model.ShanghaiLocation)
	today, weekStart := model.UsageDates(local)
	dayStart, _ := time.ParseInLocation("2006-01-02", today, model.ShanghaiLocation)
	weekBegin, _ := time.ParseInLocation("2006-01-02", weekStart, model.ShanghaiLocation)
	records, err := usageStore.ListLocalUsageRecords(c.Name(), weekBegin, dayStart.AddDate(0, 0, 1))
	if err != nil || len(records) == 0 {
		return nil, err
	}
	var dayTokens, weekTokens float64
	for _, record := range records {
		weekTokens += record.Total
		if !record.At.Before(dayStart) {
			dayTokens += record.Total
		}
	}
	return []model.DataItem{
		{
			Source: c.Name(), Category: "token_usage_product", Title: "Antigravity 今日 Token 用量", Value: formatFloat(dayTokens),
			Extra: map[string]any{"scope": "product", "product": "antigravity", "start_date": today, "end_date": today, "timezone": "Asia/Shanghai"},
		},
		{
			Source: c.Name(), Category: "token_usage_product_week", Title: "Antigravity 本周 Token 用量", Value: formatFloat(weekTokens),
			Extra: map[string]any{"product": "antigravity", "start_date": weekStart, "end_date": today, "timezone": "Asia/Shanghai"},
		},
	}, nil
}
