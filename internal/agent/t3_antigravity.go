package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"infohub/internal/localscan"
	"infohub/internal/model"
	"infohub/internal/store"
)

type t3TranscriptLine struct {
	Type            string  `json:"type"`
	CreatedAt       string  `json:"created_at"`
	InputTokens     float64 `json:"input_tokens"`
	OutputTokens    float64 `json:"output_tokens"`
	CacheReadTokens float64 `json:"cache_read_tokens"`
	TotalTokens     float64 `json:"total_tokens"`
}

// fetchT3UsageRecords 使用固定 Glob 模式匹配 T3 Code 中 Antigravity 的 transcript.jsonl，
// 按上海时区自然日聚合近期 Token 消耗，生成 t3-antigravity:<date> 记录与原生 Antigravity 汇总上报。
func (c *AntigravityQuotaClient) fetchT3UsageRecords(ctx context.Context) ([]store.LocalUsageRecord, error) {
	roots := localscan.ExpandPaths(c.cfg.T3Paths)
	if len(roots) == 0 {
		return nil, nil
	}

	now := c.now().In(model.ShanghaiLocation)
	_, weekStart := model.UsageDates(now)
	weekBegin, _ := time.ParseInLocation("2006-01-02", weekStart, model.ShanghaiLocation)
	cutoff := weekBegin.AddDate(0, 0, -7)

	seen := map[string]bool{}
	daily := map[string]agySwitchTokenBucket{}

	for _, root := range roots {
		patterns := []string{
			filepath.Join(root, "*", "antigravity-acp", "brain", "*", ".system_generated", "logs", "transcript.jsonl"),
			filepath.Join(root, "brain", "*", ".system_generated", "logs", "transcript.jsonl"),
		}
		for _, pattern := range patterns {
			matches, _ := filepath.Glob(pattern)
			for _, path := range matches {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				clean := filepath.Clean(path)
				if seen[clean] {
					continue
				}
				seen[clean] = true

				info, err := os.Stat(clean)
				if err != nil || info.IsDir() || info.ModTime().Before(cutoff) {
					continue
				}
				accumulateT3Transcript(clean, daily)
			}
		}
	}

	if len(daily) == 0 {
		return nil, nil
	}

	dates := make([]string, 0, len(daily))
	for date := range daily {
		dates = append(dates, date)
	}
	sort.Strings(dates)

	records := make([]store.LocalUsageRecord, 0, len(dates))
	for _, date := range dates {
		dayAt, err := time.ParseInLocation("2006-01-02", date, model.ShanghaiLocation)
		if err != nil || dayAt.Before(cutoff) {
			continue
		}
		bucket := daily[date]
		if bucket.total() <= 0 {
			continue
		}
		records = append(records, dailyAntigravityUsageRecord("t3-antigravity", date, dayAt, bucket))
	}
	return records, nil
}

// accumulateT3Transcript 逐行读取单个 transcript.jsonl 中的 PLANNER_RESPONSE 并按日累加 Token。
func accumulateT3Transcript(path string, daily map[string]agySwitchTokenBucket) {
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer file.Close()

	reader := bufio.NewReaderSize(file, 64*1024)
	for {
		rawLine, readErr := reader.ReadString('\n')
		if trimmed := strings.TrimSpace(rawLine); trimmed != "" {
			var line t3TranscriptLine
			if json.Unmarshal([]byte(trimmed), &line) == nil && line.Type == "PLANNER_RESPONSE" {
				bucket := agySwitchTokenBucket{
					InputTokens:  max(0, line.InputTokens),
					OutputTokens: max(0, line.OutputTokens),
					CachedTokens: max(0, line.CacheReadTokens),
					TotalTokens:  max(0, line.TotalTokens),
				}
				if total := bucket.total(); total > 0 {
					if at, ok := localscan.ParseEventTime(line.CreatedAt); ok {
						date := at.In(model.ShanghaiLocation).Format("2006-01-02")
						acc := daily[date]
						acc.InputTokens += bucket.InputTokens
						acc.OutputTokens += bucket.OutputTokens
						acc.CachedTokens += bucket.CachedTokens
						acc.TotalTokens += total
						daily[date] = acc
					}
				}
			}
		}
		if readErr == nil {
			continue
		}
		if errors.Is(readErr, io.EOF) {
			return
		}
		return
	}
}
