package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"infohub/internal/collector"
	"infohub/internal/config"
	"infohub/internal/model"
)

// PrintLocalUsage scans the local JSONL files (and online quota, when
// enabled) exactly like the server-side builtin collectors would, then
// writes the result to w. It never talks to the infohub server.
func PrintLocalUsage(ctx context.Context, cfg Config, logger *slog.Logger, w io.Writer, asJSON bool) error {
	results := map[string][]model.DataItem{}

	for _, source := range []string{"claude_local", "codex_local"} {
		sourceCfg, ok := cfg.Sources[source]
		if !ok || !sourceCfg.Enabled {
			continue
		}

		localCfg := config.LocalCollectorConfig{Paths: sourceCfg.Paths, Mode: "builtin"}
		var localCollector *collector.LocalUsageCollector
		if source == "claude_local" {
			localCollector = collector.NewClaudeLocalCollector(localCfg, logger)
			if cfg.ClaudeQuota.Enabled {
				localCollector.SetClaudeOnlineQuotaClient(collector.NewClaudeOnlineQuotaClient(cfg.ClaudeQuota, logger))
			}
		} else {
			localCollector = collector.NewCodexLocalCollector(localCfg, logger)
			if cfg.CodexQuota.Enabled {
				localCollector.SetCodexOnlineQuotaClient(collector.NewCodexOnlineQuotaClient(cfg.CodexQuota, logger))
			}
		}

		collectStart := time.Now()
		items, err := localCollector.Collect(ctx)
		if err != nil {
			if logger != nil {
				logger.Warn("local usage scan failed", "source", source, "error", err)
			}
			continue
		}
		if logger != nil {
			logger.Info("local usage scan complete", "source", source, "items", len(items), "duration", time.Since(collectStart))
		}
		results[source] = items
	}
	if cfg.Antigravity.Enabled {
		if items := collectLocalAntigravityItems(ctx, cfg.Antigravity); len(items) > 0 {
			results[antigravitySource] = items
		}
	}

	if len(results) == 0 {
		return fmt.Errorf("no local usage data found (check sources.*.paths)")
	}

	if asJSON {
		encoder := json.NewEncoder(w)
		encoder.SetIndent("", "  ")
		return encoder.Encode(results)
	}

	for _, source := range []string{"claude_local", "codex_local", antigravitySource} {
		items, ok := results[source]
		if !ok {
			continue
		}
		printSourceItems(w, source, items)
	}
	return nil
}

func collectLocalAntigravityItems(ctx context.Context, cfg AntigravityConfig) []model.DataItem {
	fetcher := NewAntigravityFetcher(cfg, nil)
	now := time.Now()
	fetchedAt := now.Unix()
	var items []model.DataItem

	if usageFetcher, ok := fetcher.(groupUsageFetcher); ok {
		if records, err := usageFetcher.FetchUsageRecords(ctx); err == nil && len(records) > 0 {
			local := now.In(model.ShanghaiLocation)
			today, weekStart := model.UsageDates(local)
			dayStart, _ := time.ParseInLocation("2006-01-02", today, model.ShanghaiLocation)
			weekBegin, _ := time.ParseInLocation("2006-01-02", weekStart, model.ShanghaiLocation)
			var dayTokens, weekTokens float64
			for _, record := range records {
				if record.At.Before(weekBegin) {
					continue
				}
				weekTokens += record.Total
				if !record.At.Before(dayStart) {
					dayTokens += record.Total
				}
			}
			items = append(items,
				model.DataItem{
					Source: antigravitySource, Category: "token_usage_product", Title: "Antigravity 今日 Token 用量",
					Value: strconv.FormatFloat(dayTokens, 'f', -1, 64), FetchedAt: fetchedAt,
					Extra: map[string]any{"scope": "product", "product": "antigravity", "start_date": today, "end_date": today, "timezone": "Asia/Shanghai"},
				},
				model.DataItem{
					Source: antigravitySource, Category: "token_usage_product_week", Title: "Antigravity 本周 Token 用量",
					Value: strconv.FormatFloat(weekTokens, 'f', -1, 64), FetchedAt: fetchedAt,
					Extra: map[string]any{"product": "antigravity", "start_date": weekStart, "end_date": today, "timezone": "Asia/Shanghai"},
				},
			)
		}
	}
	if groups, err := fetcher.FetchGroups(ctx); err == nil {
		for _, group := range groups {
			label := group.Name
			if group.Email != "" {
				label = group.Email + " / " + group.Name
			}
			if group.FiveHour.OK {
				rem := max(0.0, 100.0-group.FiveHour.UsedPercent)
				extra := map[string]any{"window": "5H", "used_percent": group.FiveHour.UsedPercent, "remaining_percent": rem, "reset_at": group.FiveHour.ResetAt, "quota_source": "agent_quota_summary", "group": group.Name}
				if group.Email != "" {
					extra["email"] = group.Email
				}
				items = append(items, model.DataItem{
					Source: antigravitySource, Category: "quota", Title: fmt.Sprintf("账号 %s 5H 额度", label),
					Value: fmt.Sprintf("%.0f%%", rem), FetchedAt: fetchedAt,
					Extra: extra,
				})
			}
			if group.Week.OK {
				rem := max(0.0, 100.0-group.Week.UsedPercent)
				extra := map[string]any{"window": "Week", "used_percent": group.Week.UsedPercent, "remaining_percent": rem, "reset_at": group.Week.ResetAt, "quota_source": "agent_quota_summary", "group": group.Name}
				if group.Email != "" {
					extra["email"] = group.Email
				}
				items = append(items, model.DataItem{
					Source: antigravitySource, Category: "quota", Title: fmt.Sprintf("账号 %s Week 额度", label),
					Value: fmt.Sprintf("%.0f%%", rem), FetchedAt: fetchedAt,
					Extra: extra,
				})
			}
		}
	}
	return items
}

func printSourceItems(w io.Writer, source string, items []model.DataItem) {
	title := "Claude Local"
	switch source {
	case "codex_local":
		title = "Codex Local"
	case antigravitySource:
		title = "Antigravity"
	}
	fmt.Fprintf(w, "%s (%s)\n", title, source)

	for _, item := range items {
		switch {
		case item.Category == "token_usage":
			fmt.Fprintf(w, "  今日 Token 用量: %s  (请求 %s)\n", groupDigits(item.Value), formatExtraNumber(item.Extra["daily_requests"]))
			fmt.Fprintf(w, "    input %s | output %s | cache_read %s | cache_creation %s | reasoning %s\n",
				formatExtraNumber(item.Extra["input"]),
				formatExtraNumber(item.Extra["output"]),
				formatExtraNumber(item.Extra["cache_read"]),
				formatExtraNumber(item.Extra["cache_creation"]),
				formatExtraNumber(item.Extra["reasoning"]),
			)
		case item.Category == "token_usage_product" && source == antigravitySource:
			fmt.Fprintf(w, "  今日 Token 用量: %s\n", groupDigits(item.Value))
		case item.Category == "token_usage_product_week":
			fmt.Fprintf(w, "  本周 Token 用量: %s  (%s ~ %s)\n", groupDigits(item.Value), formatExtraNumber(item.Extra["start_date"]), formatExtraNumber(item.Extra["end_date"]))
		case item.Category == "quota" && hasWindowLabel(item.Extra):
			window, _ := item.Extra["window"].(string)
			prefix := ""
			if email, ok := item.Extra["email"].(string); ok && email != "" {
				prefix = email + " "
			}
			line := fmt.Sprintf("  %s%s 额度剩余: %s", prefix, window, item.Value)
			if source, ok := item.Extra["quota_source"].(string); ok && source != "" {
				line += fmt.Sprintf("  [%s]", source)
			}
			if approx, ok := item.Extra["approx"].(bool); ok && approx {
				line += "  (估算)"
			}
			if resetAt, ok := item.Extra["reset_at"].(string); ok && resetAt != "" {
				line += fmt.Sprintf("  重置 %s", resetAt)
			}
			fmt.Fprintln(w, line)
		case item.Category == "quota":
			fmt.Fprintf(w, "  %s: %s tokens\n", item.Title, groupDigits(strings.TrimSuffix(item.Value, " tokens")))
		case item.Title == "model_top1":
			share := formatExtraNumber(item.Extra["share_percent"])
			fmt.Fprintf(w, "  Top 模型: %s (%s tokens, %s%%)\n", item.Value, formatExtraNumber(item.Extra["tokens"]), share)
		case item.Title == "cache_hit":
			fmt.Fprintf(w, "  缓存命中率: %s\n", item.Value)
		case item.Title == "reasoning_share":
			fmt.Fprintf(w, "  推理占比: %s\n", item.Value)
		}
	}
	fmt.Fprintln(w)
}

func hasWindowLabel(extra map[string]any) bool {
	window, _ := extra["window"].(string)
	return window == "5H" || window == "Week"
}

func formatExtraNumber(value any) string {
	switch typed := value.(type) {
	case float64:
		return groupDigits(strconv.FormatFloat(typed, 'f', -1, 64))
	case int64:
		return groupDigits(strconv.FormatInt(typed, 10))
	case int:
		return groupDigits(strconv.Itoa(typed))
	case json.Number:
		return groupDigits(typed.String())
	case nil:
		return "0"
	default:
		return fmt.Sprintf("%v", typed)
	}
}

// groupDigits inserts thousands separators into the integer part of a
// non-negative decimal string; anything else is returned unchanged.
func groupDigits(value string) string {
	value = strings.TrimSpace(value)
	intPart, fracPart, hasFrac := strings.Cut(value, ".")
	if intPart == "" || !isDigits(intPart) || (hasFrac && !isDigits(fracPart)) {
		return value
	}
	var out strings.Builder
	for index, digit := range intPart {
		if index > 0 && (len(intPart)-index)%3 == 0 {
			out.WriteByte(',')
		}
		out.WriteRune(digit)
	}
	if hasFrac {
		out.WriteString("." + fracPart)
	}
	return out.String()
}

func isDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}
