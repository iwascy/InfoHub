package api

import (
	"html/template"
	"strings"

	"infohub/internal/model"
)

const (
	trioCodexLocalSource  = "codex_local"
	trioAntigravitySource = "antigravity"
	trioTokensLabel       = "今日"
	trioNoFiveHour        = "无限制"
	trioLowQuotaThreshold = 20
)

// trioTemplateFuncs 为方案 A 双栏墨水屏 HTML 模板提供纯展示辅助函数。
var trioTemplateFuncs = template.FuncMap{
	"upper": strings.ToUpper,
	"emailPrefix": func(value string) string {
		if idx := strings.IndexByte(value, '@'); idx > 0 {
			return value[:idx]
		}
		return value
	},
	"emailDomain": func(value string) string {
		if idx := strings.IndexByte(value, '@'); idx > 0 {
			return value[idx:]
		}
		return ""
	},
	"trimWeekPrefix": func(note string) string {
		trimmed := strings.TrimSpace(note)
		trimmed = strings.TrimPrefix(trimmed, "本周 ")
		trimmed = strings.TrimPrefix(trimmed, "本周")
		trimmed = strings.TrimSpace(trimmed)
		if trimmed == "" {
			return "--"
		}
		return trimmed
	},
	"isLowCell": func(cell einkPercentCell) bool {
		return !cell.NotApplicable && cell.Text != "--" && cell.Percent >= 0 && cell.Percent <= trioLowQuotaThreshold
	},
	"isLowRow": func(row einkQuotaRow) bool {
		fiveLow := !row.FiveHour.NotApplicable && row.FiveHour.Text != "--" && row.FiveHour.Percent >= 0 && row.FiveHour.Percent <= trioLowQuotaThreshold
		weekLow := !row.Week.NotApplicable && row.Week.Text != "--" && row.Week.Percent >= 0 && row.Week.Percent <= trioLowQuotaThreshold
		return fiveLow || weekLow
	},
	"platformLowCount": func(p einkPlatform) int {
		count := 0
		for _, row := range p.Rows {
			fiveLow := !row.FiveHour.NotApplicable && row.FiveHour.Text != "--" && row.FiveHour.Percent >= 0 && row.FiveHour.Percent <= trioLowQuotaThreshold
			weekLow := !row.Week.NotApplicable && row.Week.Text != "--" && row.Week.Percent >= 0 && row.Week.Percent <= trioLowQuotaThreshold
			if fiveLow || weekLow {
				count++
			}
		}
		return count
	},
	// quotaSegments 将剩余百分比拆为 10 段，每段返回 0~100 的段内填充比例。
	"quotaSegments": func(cell einkPercentCell) []int {
		segs := make([]int, 10)
		if cell.NotApplicable || cell.Text == "--" {
			return segs
		}
		pct := cell.Percent
		if pct < 0 {
			pct = 0
		}
		if pct > 100 {
			pct = 100
		}
		for i := 0; i < 10; i++ {
			rem := pct - i*10
			if rem >= 10 {
				segs[i] = 100
			} else if rem > 0 {
				segs[i] = rem * 10
			}
		}
		return segs
	},
}

// einkPlatform 表示墨水屏面板中的一个平台区块：包含今日/本周 Token 用量以及各账号额度行。
type einkPlatform struct {
	Key        string         `json:"key"`
	Name       string         `json:"name"`
	Today      string         `json:"today"`
	TodayLabel string         `json:"today_label"`
	UsageNote  string         `json:"usage_note"`
	Rows       []einkQuotaRow `json:"rows"`
}

func buildTrioPlatforms(snapshots map[string]model.SourceSnapshot, device einkDevicePayload, antigravityAccounts ...[]string) []einkPlatform {
	var configuredAG []string
	if len(antigravityAccounts) > 0 {
		configuredAG = antigravityAccounts[0]
	}

	antigravity := snapshots[trioAntigravitySource]
	antigravityToday := buildProductDashboard(antigravity, "antigravity", "Antigravity 今日消耗")
	antigravityWeek := buildProductWeek(antigravity.Items, "antigravity", "Antigravity 本周用量")
	return []einkPlatform{
		{
			Key:        "codex",
			Name:       "Codex",
			Today:      device.Codex.DisplayValue,
			TodayLabel: trioTokensLabel,
			UsageNote:  trioWeekNote(device.CodexWeek.DisplayValue),
			Rows:       trioCompactRows(markMissingFiveHour(device.CodexAccounts)),
		},
		{
			Key:        "antigravity",
			Name:       "Antigravity",
			Today:      trioTokenText(antigravityToday),
			TodayLabel: trioTokensLabel,
			UsageNote:  trioWeekNote(antigravityWeek.DisplayValue),
			Rows:       trioCompactRows(markMissingFiveHour(buildAntigravityTrioRows(antigravity, configuredAG))),
		},
	}
}

// buildAntigravityTrioRows 按配置邮箱顺序匹配 Antigravity 账号额度行；
// 未上报的邮箱保留占位行显示 "--"，若同一邮箱存在多个模型分组则优先展示主池 Gemini Models。
func buildAntigravityTrioRows(snapshot model.SourceSnapshot, accounts []string) []einkQuotaRow {
	quotaAccounts, _, _ := buildQuotaAccounts(snapshot.Items, trioAntigravitySource)
	configured := dashboardAntigravityAccounts(accounts)
	if len(configured) == 0 {
		return fallbackAntigravityRows(quotaAccounts)
	}

	rows := make([]einkQuotaRow, 0, len(configured))
	seen := map[string]bool{}
	for _, rawEmail := range configured {
		email := strings.ToLower(strings.TrimSpace(rawEmail))
		if email == "" || seen[email] {
			continue
		}
		seen[email] = true

		var matches []quotaAccount
		for _, acc := range quotaAccounts {
			accEmail := strings.TrimSpace(acc.Email)
			if strings.EqualFold(accEmail, email) || (accEmail == "" && strings.EqualFold(strings.TrimSpace(acc.Name), email)) {
				matches = append(matches, acc)
			}
		}
		row := selectAntigravityRow(matches)
		row.Account = email
		row.Email = email
		rows = append(rows, row)
	}
	return rows
}

func selectAntigravityRow(matches []quotaAccount) einkQuotaRow {
	if len(matches) == 0 {
		return emptyQuotaRow()
	}
	var primary []einkQuotaRow
	var fullWindow []einkQuotaRow
	all := make([]einkQuotaRow, 0, len(matches))
	for _, acc := range matches {
		row := buildQuotaRow(acc)
		all = append(all, row)
		if strings.EqualFold(strings.TrimSpace(acc.Group), "Gemini Models") {
			primary = append(primary, row)
		}
		if !acc.FiveHour.Unknown && !acc.Week.Unknown {
			fullWindow = append(fullWindow, row)
		}
	}
	if len(primary) > 0 {
		return pickFocusQuotaRow(primary)
	}
	if len(fullWindow) > 0 {
		return pickFocusQuotaRow(fullWindow)
	}
	return pickFocusQuotaRow(all)
}

func fallbackAntigravityRows(accounts []quotaAccount) []einkQuotaRow {
	rows := make([]einkQuotaRow, 0, len(accounts))
	for _, account := range accounts {
		row := buildQuotaRow(account)
		if email := strings.TrimSpace(row.Email); email != "" {
			row.Account = email
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		row := emptyQuotaRow()
		row.Account = "Gemini"
		rows = append(rows, row)
	}
	return rows
}

// markMissingFiveHour 为仅含周限额的账号/分组标记“无限制”，无任何窗口数据时保持 "--"。
func markMissingFiveHour(rows []einkQuotaRow) []einkQuotaRow {
	for index := range rows {
		if rows[index].FiveHour.Text == "--" && rows[index].Week.Text != "--" {
			rows[index].FiveHour = einkPercentCell{Text: trioNoFiveHour, ResetAt: "--", ResetShort: "--", NotApplicable: true}
		}
	}
	return rows
}

// trioCompactRows 复制行并将 5H 重置时间压缩为当日时分（HH:MM）。
func trioCompactRows(rows []einkQuotaRow) []einkQuotaRow {
	result := append([]einkQuotaRow(nil), rows...)
	for index := range result {
		reset := result[index].FiveHour.ResetShort
		if at := strings.LastIndex(reset, " "); at >= 0 {
			result[index].FiveHour.ResetShort = reset[at+1:]
		}
	}
	return result
}

func trioTokenText(overview sourceOverview) string {
	if overview.Card.Value == "--" {
		return "--"
	}
	if overview.TokenValue == 0 {
		return "0.0M"
	}
	return formatTokenMillions(overview.TokenValue)
}

func trioWeekNote(week string) string {
	return "本周 " + week
}

func trioUpdatedAt(snapshots map[string]model.SourceSnapshot, sources DashboardSources) int64 {
	selected := map[string]model.SourceSnapshot{}
	for _, key := range []string{sources.Sub2APIKey(), trioAntigravitySource} {
		if snapshot, ok := snapshots[key]; ok && key != "" {
			selected[key] = snapshot
		}
	}
	if snapshot, ok := snapshots[trioCodexLocalSource]; ok && len(snapshot.Items) > 0 {
		selected[trioCodexLocalSource] = snapshot
	}
	return maxSnapshotDataUpdatedAt(selected)
}

func mockTrioPlatforms(device einkDevicePayload, antigravityAccounts ...[]string) []einkPlatform {
	var configuredAG []string
	if len(antigravityAccounts) > 0 {
		configuredAG = antigravityAccounts[0]
	}
	accounts := dashboardAntigravityAccounts(configuredAG)
	quota := func(account string, five, week int, fiveReset, weekReset string) einkQuotaRow {
		row := einkQuotaRow{Account: account, Email: account, Status: "--"}
		row.FiveHour = einkPercentCell{Percent: five, Text: formatPercentText(five), ResetShort: fiveReset}
		row.Week = einkPercentCell{Percent: week, Text: formatPercentText(week), ResetShort: weekReset}
		if five < 0 {
			row.FiveHour = einkPercentCell{Text: "--", ResetAt: "--", ResetShort: "--"}
		}
		return row
	}
	presets := []struct {
		five      int
		week      int
		fiveReset string
		weekReset string
	}{
		{97, 94, "04/24 21:31", "04/26 16:58"},
		{88, 76, "04/24 22:10", "04/27 11:39"},
	}
	agRows := make([]einkQuotaRow, 0, len(accounts))
	for i, email := range accounts {
		preset := presets[i%len(presets)]
		agRows = append(agRows, quota(email, preset.five, preset.week, preset.fiveReset, preset.weekReset))
	}
	if len(agRows) == 0 {
		agRows = []einkQuotaRow{
			quota("zwcycy@gmail.com", 97, 94, "04/24 21:31", "04/26 16:58"),
			quota("cycyzg@gmail.com", 88, 76, "04/24 22:10", "04/27 11:39"),
		}
	}
	return []einkPlatform{
		{Key: "codex", Name: "Codex", Today: device.Codex.DisplayValue, TodayLabel: trioTokensLabel, UsageNote: trioWeekNote(device.CodexWeek.DisplayValue),
			Rows: trioCompactRows(markMissingFiveHour(device.CodexAccounts))},
		{Key: "antigravity", Name: "Antigravity", Today: "287.4M", TodayLabel: trioTokensLabel, UsageNote: trioWeekNote("404.6M"),
			Rows: trioCompactRows(markMissingFiveHour(agRows))},
	}
}
