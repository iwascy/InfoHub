package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"infohub/internal/model"
	"infohub/internal/store"
)

func trioSnapshots() map[string]model.SourceSnapshot {
	sub := sub2apiDashboardItems()
	for _, item := range sub {
		if item.Category == "quota" {
			item.Extra["email"] = "qqcyan@gmail.com"
		}
	}
	return map[string]model.SourceSnapshot{
		"sub2api": {Items: sub},
		"cpa": {Items: []model.DataItem{
			{Category: "token_usage_product", Value: "12300000", FetchedAt: 1776766400, Extra: map[string]any{"product": "claude"}},
			{Category: "token_usage_product_week", Value: "88100000", Extra: map[string]any{"product": "claude", "start_date": "2026-04-20", "end_date": "2026-04-21"}},
			{Category: "quota", Title: "账号 Claude Pro 5H 额度", Extra: map[string]any{"window": "5H", "remaining_percent": 95, "email": "pro@example.com", "account_id": "cpa:c1", "reset_at": "2026-04-24T15:00:00+08:00"}},
			{Category: "quota", Title: "账号 Claude Pro Week 额度", Extra: map[string]any{"window": "Week", "remaining_percent": 83, "email": "pro@example.com", "account_id": "cpa:c1"}},
		}},
		"antigravity": {Items: []model.DataItem{
			{Category: "token_usage_product", Value: "287400000", FetchedAt: 1776766400, Extra: map[string]any{"product": "antigravity"}},
			{Category: "token_usage_product_week", Value: "404600000", Extra: map[string]any{"product": "antigravity", "start_date": "2026-04-20", "end_date": "2026-04-21"}},
			{Category: "quota", Title: "账号 zwcycy@gmail.com 5H 额度", Extra: map[string]any{"window": "5H", "remaining_percent": 99, "email": "zwcycy@gmail.com", "group": "Gemini Models", "account_id": "antigravity:zwcycy@gmail.com|Gemini Models"}},
			{Category: "quota", Title: "账号 zwcycy@gmail.com Week 额度", Extra: map[string]any{"window": "Week", "remaining_percent": 68, "email": "zwcycy@gmail.com", "group": "Gemini Models", "account_id": "antigravity:zwcycy@gmail.com|Gemini Models"}},
			{Category: "quota", Title: "账号 zwcycy@gmail.com Gemini 4 Argon Week 额度", Extra: map[string]any{"window": "Week", "remaining_percent": 40, "email": "zwcycy@gmail.com", "group": "Gemini 4 Argon", "account_id": "antigravity:zwcycy@gmail.com|Gemini 4 Argon"}},
			{Category: "quota", Title: "账号 cycyzg@gmail.com Week 额度", Extra: map[string]any{"window": "Week", "remaining_percent": 83, "email": "cycyzg@gmail.com", "group": "Gemini Models", "account_id": "antigravity:cycyzg@gmail.com|Gemini Models"}},
		}},
	}
}

func TestTrioPlatforms(t *testing.T) {
	snapshots := trioSnapshots()
	page := buildEInkDashboardPage(snapshots, 600, DashboardSources{Sub2API: "sub2api"})
	page.Device.CodexAccounts = filterCodexAccounts(page.Device.CodexRows, dashboardAccounts(nil))
	platforms := buildTrioPlatforms(snapshots, page.Device)
	if len(platforms) != 2 {
		t.Fatalf("platforms = %d, want 2", len(platforms))
	}
	codex, ag := platforms[0], platforms[1]
	if codex.Key != "codex" || codex.Today != "54.5M" || len(codex.Rows) != 1 || codex.Rows[0].Account != "qqcyan@gmail.com" || codex.Rows[0].FiveHour.Text != "56%" {
		t.Fatalf("codex = %+v", codex)
	}
	if ag.Key != "antigravity" || len(ag.Rows) != 2 || ag.Today != "287.4M" || ag.UsageNote != "本周 404.6M" {
		t.Fatalf("antigravity = %+v", ag)
	}
	if ag.Rows[0].Account != "zwcycy@gmail.com" || ag.Rows[0].FiveHour.Text != "99%" || ag.Rows[0].Week.Text != "68%" {
		t.Fatalf("antigravity row 0 = %+v", ag.Rows[0])
	}
	if ag.Rows[1].Account != "cycyzg@gmail.com" || ag.Rows[1].FiveHour.Text != "无限制" || !ag.Rows[1].FiveHour.NotApplicable || ag.Rows[1].Week.Text != "83%" {
		t.Fatalf("antigravity row 1 = %+v", ag.Rows[1])
	}
}

func TestTrioPlaceholdersWithoutData(t *testing.T) {
	platforms := buildTrioPlatforms(map[string]model.SourceSnapshot{}, buildEInkDevicePayload(nil, 600, DashboardSources{}))
	if len(platforms) != 2 {
		t.Fatalf("platforms = %d, want 2", len(platforms))
	}
	if platforms[0].Key != "codex" {
		t.Fatalf("first platform = %+v", platforms[0])
	}
	if platforms[1].Today != "--" || len(platforms[1].Rows) != 2 ||
		platforms[1].Rows[0].Account != "zwcycy@gmail.com" || platforms[1].Rows[0].FiveHour.Text != "--" ||
		platforms[1].Rows[1].Account != "cycyzg@gmail.com" || platforms[1].Rows[1].Week.Text != "--" {
		t.Fatalf("antigravity placeholder = %+v", platforms[1])
	}
}

func TestTrioIsDefaultTemplate(t *testing.T) {
	dataStore := store.NewMemoryStore()
	for source, snapshot := range trioSnapshots() {
		mustSaveSnapshot(t, dataStore, source, snapshot.Items)
	}
	h := NewHandlerWithOptions(dataStore, nil, nil, HandlerOptions{DashboardSources: DashboardSources{Sub2API: "sub2api"}})
	rec := httptest.NewRecorder()
	h.EInkDashboard(rec, httptest.NewRequest(http.MethodGet, "/dashboard/eink", nil))
	body := rec.Body.String()
	for _, want := range []string{"AI 额度", "Codex", "Antigravity", "zwcycy", "cycyzg", "qqcyan", "@gmail.com", "54.5M", "287.4M", "无限制", "trio-card", "trio-seg-bar"} {
		if !strings.Contains(body, want) {
			t.Fatalf("trio page missing %q", want)
		}
	}
	for _, forbidden := range []string{"Claude Pro", "Claude Code", "pro@example.com", "告警", "关注", "DeepSeek", "仅额度", "重置", "刷新", "trio-na-bar", "无窗口限制"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("trio page renders %q", forbidden)
		}
	}

	rec = httptest.NewRecorder()
	h.EInkDeviceData(rec, httptest.NewRequest(http.MethodGet, "/dashboard/eink/device.json", nil))
	var device einkDevicePayload
	if err := json.Unmarshal(rec.Body.Bytes(), &device); err != nil {
		t.Fatal(err)
	}
	if device.Template != "trio" || len(device.Platforms) != 2 || device.UpdatedAtUnix <= 0 {
		t.Fatalf("device = template %q platforms %d updated %d", device.Template, len(device.Platforms), device.UpdatedAtUnix)
	}

	// 旧版布局仍可通过 query 参数切换，且不附带 trio 平台数组。
	rec = httptest.NewRecorder()
	h.EInkDeviceData(rec, httptest.NewRequest(http.MethodGet, "/dashboard/eink/device.json?template=codex", nil))
	device = einkDevicePayload{}
	_ = json.Unmarshal(rec.Body.Bytes(), &device)
	if device.Template != "codex" || len(device.Platforms) != 0 {
		t.Fatalf("codex device = %q %d", device.Template, len(device.Platforms))
	}
}

func TestTrioMockPage(t *testing.T) {
	h := NewHandlerWithOptions(store.NewMemoryStore(), nil, nil, HandlerOptions{DashboardMockEnabled: true})
	rec := httptest.NewRecorder()
	h.EInkDashboard(rec, httptest.NewRequest(http.MethodGet, "/dashboard/eink", nil))
	var out bytes.Buffer
	out.WriteString(rec.Body.String())
	for _, want := range []string{"zwcycy", "cycyzg", "qqcyan", "@gmail.com", "287.4M", "trio-card"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("mock trio missing %q", want)
		}
	}
	for _, forbidden := range []string{"Claude Pro", "Claude Code"} {
		if strings.Contains(out.String(), forbidden) {
			t.Fatalf("mock trio renders %q", forbidden)
		}
	}
}

func TestTrioCompactRowsShortensFiveHourReset(t *testing.T) {
	rows := []einkQuotaRow{{FiveHour: einkPercentCell{ResetShort: "04/24 21:20"}, Week: einkPercentCell{ResetShort: "04/26 15:00"}}, {FiveHour: einkPercentCell{ResetShort: "--"}}}
	compact := trioCompactRows(rows)
	if compact[0].FiveHour.ResetShort != "21:20" || compact[0].Week.ResetShort != "04/26 15:00" || compact[1].FiveHour.ResetShort != "--" {
		t.Fatalf("compact = %+v", compact)
	}
	if rows[0].FiveHour.ResetShort != "04/24 21:20" {
		t.Fatalf("input mutated: %+v", rows[0])
	}
}

func TestTrioIncludesLocalCodexUsageAndOmitsClaude(t *testing.T) {
	snapshots := trioSnapshots()
	snapshots["claude_local"] = model.SourceSnapshot{Items: []model.DataItem{
		{Category: "token_usage_product", Value: "5600000", Extra: map[string]any{"product": "claude", "start_date": "2026-04-24", "end_date": "2026-04-24"}},
		{Category: "token_usage_product_week", Value: "136100000", Extra: map[string]any{"product": "claude", "start_date": "2026-04-20", "end_date": "2026-04-24"}},
		{Category: "quota", Title: "账号 Claude Local 5H 额度", Extra: map[string]any{"window": "5H", "remaining_percent": 88, "quota_source": "claude_oauth_usage", "account_id": "claude_local", "reset_at": "2026-04-24T18:00:00+08:00"}},
		{Category: "quota", Title: "账号 Claude Local Week 额度", Extra: map[string]any{"window": "Week", "remaining_percent": 91, "quota_source": "claude_oauth_usage", "account_id": "claude_local", "reset_at": "2026-04-28T00:00:00+08:00"}},
	}}
	snapshots["codex_local"] = model.SourceSnapshot{Items: []model.DataItem{
		{Category: "token_usage_product", Value: "33400000", Extra: map[string]any{"product": "codex", "start_date": "2026-04-24", "end_date": "2026-04-24"}},
		{Category: "token_usage_product_week", Value: "86500000", Extra: map[string]any{"product": "codex", "start_date": "2026-04-20", "end_date": "2026-04-24"}},
	}}

	page := buildEInkDashboardPage(snapshots, 600, DashboardSources{Sub2API: "sub2api"})
	platforms := buildTrioPlatforms(snapshots, page.Device)
	if len(platforms) != 2 || platforms[0].Key != "codex" || platforms[1].Key != "antigravity" {
		t.Fatalf("unexpected platforms = %+v", platforms)
	}
	if platforms[0].Today != "87.9M" || platforms[0].UsageNote != "本周 86.5M" {
		t.Fatalf("codex with local usage = %+v", platforms[0])
	}
}

func TestTrioCodexLocalTakeoverWeeklyOnlyShowsUnlimitedWithoutEmptyBar(t *testing.T) {
	dataStore := store.NewMemoryStore()
	mustSaveSnapshot(t, dataStore, "codex_local", []model.DataItem{
		{Category: "token_usage_product", Value: "15200000", FetchedAt: 1797408000, Extra: map[string]any{"product": "codex", "start_date": "2026-12-16", "end_date": "2026-12-16"}},
		{Category: "token_usage_product_week", Value: "98600000", FetchedAt: 1797408000, Extra: map[string]any{"product": "codex", "start_date": "2026-12-14", "end_date": "2026-12-16"}},
		{Category: "quota", Title: "账号 qqcyan@gmail.com Week 额度", FetchedAt: 1797408000, Extra: map[string]any{
			"window":            "Week",
			"email":             "qqcyan@gmail.com",
			"account_id":        "codex:qqcyan@gmail.com",
			"remaining_percent": 96,
			"used_percent":      4,
			"reset_at":          "2026-12-22T15:56:55+08:00",
			"quota_source":      "codex_wham_usage",
		}},
	})
	h := NewHandlerWithOptions(dataStore, nil, nil, HandlerOptions{
		DashboardSources: DashboardSources{Sub2API: "codex_local"},
		Dashboard: DashboardOptions{
			Template: "trio",
			Accounts: []string{"qqcyan@gmail.com"},
		},
	})

	rec := httptest.NewRecorder()
	h.EInkDeviceData(rec, httptest.NewRequest(http.MethodGet, "/dashboard/eink/device.json", nil))
	var device einkDevicePayload
	if err := json.Unmarshal(rec.Body.Bytes(), &device); err != nil {
		t.Fatal(err)
	}
	if len(device.Platforms) != 2 || len(device.Platforms[0].Rows) != 1 {
		t.Fatalf("unexpected platforms: %+v", device.Platforms)
	}
	row := device.Platforms[0].Rows[0]
	if row.Account != "qqcyan@gmail.com" || !row.FiveHour.NotApplicable || row.FiveHour.Text != "无限制" || row.Week.Text != "96%" {
		t.Fatalf("unexpected codex row: %+v", row)
	}

	htmlRec := httptest.NewRecorder()
	h.EInkDashboard(htmlRec, httptest.NewRequest(http.MethodGet, "/dashboard/eink", nil))
	body := htmlRec.Body.String()
	for _, want := range []string{"qqcyan", "@gmail.com", "15.2M", "98.6M", "无限制", "96%"} {
		if !strings.Contains(body, want) {
			t.Fatalf("trio html missing %q", want)
		}
	}
	for _, forbidden := range []string{"trio-na-bar", "无窗口限制"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("trio html must not render %q", forbidden)
		}
	}
}

func TestFormatHeaderTimeAlwaysUsesShanghaiTimezone(t *testing.T) {
	// 1797412408 = 2026-12-16T09:13:28Z = 2026-12-16 17:13 (Asia/Shanghai)
	if got := formatHeaderTime(1797412408); got != "2026-12-16 17:13" {
		t.Fatalf("formatHeaderTime = %q, want 2026-12-16 17:13", got)
	}
	if got := formatResetFooter("2026-12-22T06:56:55Z"); got != "2026-12-22 14:56" {
		t.Fatalf("formatResetFooter = %q, want 2026-12-22 14:56", got)
	}
}
