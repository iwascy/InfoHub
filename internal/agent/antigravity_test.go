package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAntigravityQuotaClientRefreshesAndFilters(t *testing.T) {
	now := time.Date(2026, 10, 20, 8, 0, 0, 0, time.UTC)
	var refreshes, summaries int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			_ = r.ParseForm()
			if r.Form.Get("refresh_token") != "rt" || r.Form.Get("grant_type") != "refresh_token" {
				t.Errorf("bad refresh form: %v", r.Form)
			}
			refreshes++
			_, _ = w.Write([]byte(`{"access_token":"fresh","expires_in":3600}`))
		case r.Header.Get("Authorization") != "Bearer fresh":
			w.WriteHeader(http.StatusUnauthorized)
		case strings.HasSuffix(r.URL.Path, ":loadCodeAssist"):
			_, _ = w.Write([]byte(`{"cloudaicompanionProject":"proj-1"}`))
		case strings.HasPrefix(r.URL.Path, "/daily/") && strings.HasSuffix(r.URL.Path, ":retrieveUserQuotaSummary"):
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["project"] != "proj-1" {
				t.Errorf("project = %q", body["project"])
			}
			summaries++
			_, _ = w.Write([]byte(`{"groups":[
				{"displayName":"Gemini Models","buckets":[{"window":"weekly","remainingFraction":0.75,"resetTime":"2026-10-26T08:58:54Z"},{"window":"5h","resetTime":"2026-10-20T13:31:08Z"}]},
				{"displayName":"Claude and GPT models","buckets":[{"window":"5h","remainingFraction":1}]},
				{"displayName":"Gemini 4 Argon","buckets":[{"window":"weekly","remainingFraction":0.5}]}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	tokenPath := filepath.Join(t.TempDir(), "token.json")
	original := `{"token":{"access_token":"old","refresh_token":"rt","expiry":"2026-10-20T07:00:00Z"}}`
	if err := os.WriteFile(tokenPath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	filter := "gemini"
	client := NewAntigravityQuotaClient(AntigravityConfig{TokenPath: tokenPath, TimeoutSeconds: 5, GroupFilter: &filter, ClientID: "cid", ClientSecret: "csecret"})
	client.hosts = []string{server.URL + "/daily", server.URL + "/prod"}
	client.tokenURL = server.URL + "/token"
	client.now = func() time.Time { return now }

	groups, err := client.FetchGroups(context.Background())
	if err != nil {
		t.Fatalf("FetchGroups: %v", err)
	}
	if len(groups) != 2 || groups[0].Name != "Gemini Models" || groups[1].Name != "Gemini 4 Argon" {
		t.Fatalf("groups = %+v", groups)
	}
	if groups[0].Week.UsedPercent != 25 || !groups[0].FiveHour.OK || groups[0].FiveHour.UsedPercent != 100 || groups[1].FiveHour.OK {
		t.Fatalf("windows = %+v", groups)
	}
	if _, err := client.FetchGroups(context.Background()); err != nil {
		t.Fatalf("second FetchGroups: %v", err)
	}
	if refreshes != 1 || summaries != 2 {
		t.Fatalf("refreshes=%d summaries=%d", refreshes, summaries)
	}
	if content, _ := os.ReadFile(tokenPath); string(content) != original {
		t.Fatal("token file was rewritten")
	}
}

func TestAntigravitySwitchStatsAndQuotaFallback(t *testing.T) {
	now := time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC)
	filter := "gemini"
	client := NewAntigravityQuotaClient(AntigravityConfig{
		TokenPath:   filepath.Join(t.TempDir(), "missing-token.json"),
		GroupFilter: &filter,
	})
	client.now = func() time.Time { return now }
	client.runSwitch = func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "stats":
			return []byte(`{
				"today":{"input_tokens":900,"output_tokens":100,"cached_tokens":2000,"total_tokens":3000},
				"daily":[
					{"date":"2026-09-01","total_tokens":999999},
					{"date":"2026-10-19","input_tokens":400,"output_tokens":50,"cached_tokens":550,"total_tokens":1000},
					{"date":"2026-10-20","input_tokens":800,"output_tokens":100,"cached_tokens":1600,"total_tokens":2500}
				]
			}`), nil
		case "quota":
			return []byte(`{
				"schema_version":1,
				"quota":{
					"last_updated":1792490000,
					"is_forbidden":false,
					"quota_groups":[
						{"display_name":"Gemini Models","buckets":[
							{"window":"5h","remaining_fraction":0.9,"remaining_fraction_known":true,"reset_time":"2026-10-20T15:30:16Z"},
							{"window":"weekly","remaining_fraction":0.7,"remaining_fraction_known":true,"reset_time":"2026-10-27T10:30:16Z"}
						]},
						{"display_name":"Claude and GPT models","buckets":[
							{"window":"5h","remaining_fraction":1.0,"remaining_fraction_known":true}
						]}
					]
				}
			}`), nil
		default:
			t.Fatalf("unexpected args: %v", args)
			return nil, nil
		}
	}

	records, err := client.FetchUsageRecords(context.Background())
	if err != nil || len(records) != 2 {
		t.Fatalf("records = %+v, err = %v", records, err)
	}
	if records[0].FilePath != "agy-switch:2026-10-19" || records[0].Total != 1000 || records[1].FilePath != "agy-switch:2026-10-20" || records[1].Total != 3000 {
		t.Fatalf("unexpected records: %+v", records)
	}

	groups, err := client.FetchGroups(context.Background())
	if err != nil || len(groups) != 1 || groups[0].Name != "Gemini Models" || int(groups[0].FiveHour.UsedPercent+0.5) != 10 || int(groups[0].Week.UsedPercent+0.5) != 30 {
		t.Fatalf("fallback groups = %+v, err = %v", groups, err)
	}
}

func TestAntigravityQuotaClientCachesWithinIntervalAndRetriesWithoutProject(t *testing.T) {
	now := time.Date(2026, 11, 19, 3, 0, 0, 0, time.UTC)
	var summaryCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ":loadCodeAssist"):
			_, _ = w.Write([]byte(`{"cloudaicompanionProject":"forbidden-proj"}`))
		case strings.HasSuffix(r.URL.Path, ":retrieveUserQuotaSummary"):
			summaryCalls++
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["project"] != "" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"project forbidden"}`))
				return
			}
			_, _ = w.Write([]byte(`{"groups":[{"displayName":"Gemini Models","buckets":[
				{"window":"5h","remainingFraction":0.8,"resetTime":"2026-11-19T08:00:00Z"},
				{"window":"weekly","remainingFraction":0.6,"resetTime":"2026-11-26T00:00:00Z"}
			]}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	tokenPath := filepath.Join(t.TempDir(), "antigravity-token.json")
	validToken := `{"managed_by":"infohub-agent","token":{"access_token":"ok","refresh_token":"rt","expiry":"2026-11-19T05:00:00Z"}}`
	if err := os.WriteFile(tokenPath, []byte(validToken), 0o600); err != nil {
		t.Fatal(err)
	}

	filter := "gemini"
	client := NewAntigravityQuotaClient(AntigravityConfig{
		TokenPath:            tokenPath,
		QuotaIntervalSeconds: 1200,
		DisableSwitchQuota:   true,
		GroupFilter:          &filter,
	})
	client.hosts = []string{server.URL}
	client.now = func() time.Time { return now }

	groups, err := client.FetchGroups(context.Background())
	if err != nil || len(groups) != 1 {
		t.Fatalf("first FetchGroups = %+v, err = %v", groups, err)
	}
	// 首次携带 project 收到 403 后自动用空请求体重试成功（共 2 次请求），并清空缓存的 project。
	if summaryCalls != 2 {
		t.Fatalf("expected 2 summary calls on 403 retry, got %d", summaryCalls)
	}

	// 5 分钟后再次调用：命中 20 分钟内存缓存，不发起任何网络请求。
	now = now.Add(5 * time.Minute)
	if _, err := client.FetchGroups(context.Background()); err != nil {
		t.Fatalf("cached FetchGroups: %v", err)
	}
	if summaryCalls != 2 {
		t.Fatalf("expected cached call without network traffic, got %d", summaryCalls)
	}

	// 25 分钟后超过间隔：重新发起 1 次无 project 请求。
	now = now.Add(20 * time.Minute)
	if _, err := client.FetchGroups(context.Background()); err != nil {
		t.Fatalf("refreshed FetchGroups: %v", err)
	}
	if summaryCalls != 3 {
		t.Fatalf("expected 3 summary calls after interval elapsed, got %d", summaryCalls)
	}
}

func TestAntigravityDisableSwitchQuota(t *testing.T) {
	filter := "gemini"
	client := NewAntigravityQuotaClient(AntigravityConfig{
		TokenPath:          filepath.Join(t.TempDir(), "missing.json"),
		DisableSwitchQuota: true,
		GroupFilter:        &filter,
	})
	client.runSwitch = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "quota" {
			t.Fatal("agy-switch quota should not be called when DisableSwitchQuota is true")
		}
		return []byte(`{"today":{"total_tokens":500},"daily":[]}`), nil
	}
	if _, err := client.FetchGroups(context.Background()); err == nil {
		t.Fatal("expected error when token missing and switch quota disabled")
	}
	records, err := client.FetchUsageRecords(context.Background())
	if err != nil || len(records) != 1 || records[0].Total != 500 {
		t.Fatalf("expected offline stats to remain available, got %+v, err=%v", records, err)
	}
}

func TestLoginAntigravityWithManualInputWritesManagedToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			if r.Form.Get("code") != "auth-code-123" || r.Form.Get("grant_type") != "authorization_code" {
				t.Errorf("unexpected token form: %v", r.Form)
			}
			_, _ = w.Write([]byte(`{"access_token":"at-new","refresh_token":"rt-new","expires_in":3600}`))
		case "/userinfo":
			_, _ = w.Write([]byte(`{"email":"pro@example.com"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	tokenPath := filepath.Join(t.TempDir(), "antigravity-token.json")
	var out bytes.Buffer
	err := LoginAntigravityWithOptions(context.Background(), AntigravityConfig{
		TokenPath:    tokenPath,
		ClientID:     "cid",
		ClientSecret: "csecret",
	}, &out, AntigravityLoginOptions{
		AuthEndpoint:     server.URL + "/auth",
		TokenEndpoint:    server.URL + "/token",
		UserInfoEndpoint: server.URL + "/userinfo",
		ListenAddr:       "127.0.0.1:0",
		RedirectURI:      "http://localhost:51121/oauth-callback",
		Stdin:            strings.NewReader("auth-code-123\n"),
		SkipBrowser:      true,
		SkipVerify:       true,
	})
	if err != nil {
		t.Fatalf("LoginAntigravityWithOptions: %v", err)
	}

	info, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("stat token file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions, got %v", info.Mode().Perm())
	}
	raw, _ := os.ReadFile(tokenPath)
	var saved antigravityTokenFile
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("unmarshal saved token: %v", err)
	}
	if saved.ManagedBy != antigravityManagedBy || saved.Email != "pro@example.com" || saved.Token.RefreshToken != "rt-new" {
		t.Fatalf("unexpected saved token: %+v", saved)
	}
}

func TestAntigravityMultiClientPropagatesEmailAndToleratesPartialFailure(t *testing.T) {
	now := time.Date(2026, 11, 27, 7, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ":loadCodeAssist"):
			_, _ = w.Write([]byte(`{"cloudaicompanionProject":"proj-1"}`))
		case strings.HasSuffix(r.URL.Path, ":retrieveUserQuotaSummary"):
			switch r.Header.Get("Authorization") {
			case "Bearer tok-zw":
				_, _ = w.Write([]byte(`{"groups":[{"displayName":"Gemini Models","buckets":[{"window":"5h","remainingFraction":0.97},{"window":"weekly","remainingFraction":0.94}]}]}`))
			case "Bearer tok-cy":
				_, _ = w.Write([]byte(`{"groups":[{"displayName":"Gemini Models","buckets":[{"window":"5h","remainingFraction":0.80},{"window":"weekly","remainingFraction":0.60}]}]}`))
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	tokZW := filepath.Join(dir, "token-zw.json")
	tokCY := filepath.Join(dir, "token-cy.json")
	_ = os.WriteFile(tokZW, []byte(`{"managed_by":"infohub-agent","email":"zwcycy@gmail.com","token":{"access_token":"tok-zw","refresh_token":"rt1","expiry":"2026-11-27T09:00:00Z"}}`), 0o600)
	_ = os.WriteFile(tokCY, []byte(`{"managed_by":"infohub-agent","email":"cycyzg@gmail.com","token":{"access_token":"tok-cy","refresh_token":"rt2","expiry":"2026-11-27T09:00:00Z"}}`), 0o600)

	filter := "gemini"
	fetcher := NewAntigravityFetcher(AntigravityConfig{
		Enabled:            true,
		DisableSwitchQuota: true,
		GroupFilter:        &filter,
		Accounts: []AntigravityAccountConfig{
			{TokenPath: tokZW},
			{Email: "cycyzg@gmail.com", TokenPath: tokCY},
			{Email: "missing@gmail.com", TokenPath: filepath.Join(dir, "missing.json")},
		},
	}, nil)
	multi, ok := fetcher.(*AntigravityMultiClient)
	if !ok || len(multi.clients) != 3 {
		t.Fatalf("expected AntigravityMultiClient with 3 subclients, got %T", fetcher)
	}
	for _, c := range multi.clients {
		c.hosts = []string{server.URL}
		c.now = func() time.Time { return now }
	}

	groups, err := multi.FetchGroups(context.Background())
	if err != nil {
		t.Fatalf("FetchGroups: %v", err)
	}
	if len(groups) != 2 {
		t.Fatalf("expected 2 groups from valid accounts, got %+v", groups)
	}
	if groups[0].Email != "zwcycy@gmail.com" || int(groups[0].FiveHour.UsedPercent+0.5) != 3 {
		t.Fatalf("group 0 = %+v", groups[0])
	}
	if groups[1].Email != "cycyzg@gmail.com" || int(groups[1].Week.UsedPercent+0.5) != 40 {
		t.Fatalf("group 1 = %+v", groups[1])
	}
}

func TestResolveLoginTokenPath(t *testing.T) {
	cfg := AntigravityConfig{
		TokenPath: "/etc/infohub-agent/antigravity-token.json",
		Accounts: []AntigravityAccountConfig{
			{Email: "zwcycy@gmail.com", TokenPath: "/etc/infohub-agent/antigravity-token.json"},
			{Email: "cycyzg@gmail.com", TokenPath: "/etc/infohub-agent/antigravity-token-cycyzg.json"},
		},
	}
	if got := cfg.ResolveLoginTokenPath("/etc/infohub-agent/config.yaml", "cycyzg@gmail.com", ""); got != "/etc/infohub-agent/antigravity-token-cycyzg.json" {
		t.Fatalf("matched account path = %q", got)
	}
	if got := cfg.ResolveLoginTokenPath("/etc/infohub-agent/config.yaml", "other@gmail.com", ""); got != "/etc/infohub-agent/antigravity-token-other.json" {
		t.Fatalf("derived account path = %q", got)
	}
	if got := cfg.ResolveLoginTokenPath("/etc/infohub-agent/config.yaml", "cycyzg@gmail.com", "/tmp/custom.json"); got != "/tmp/custom.json" {
		t.Fatalf("explicit token path = %q", got)
	}
}

func TestAntigravityAggregatesSwitchAndT3Usage(t *testing.T) {
	// 2026-12-08 周二（上海时区），本周起于 2026-12-07，近期窗口下界 cutoff 为 2026-11-30。
	now := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	t3Root := t.TempDir()

	conv1Logs := filepath.Join(t3Root, "inst-a", "antigravity-acp", "brain", "conv-1", ".system_generated", "logs")
	conv2Logs := filepath.Join(t3Root, "inst-b", "antigravity-acp", "brain", "conv-2", ".system_generated", "logs")
	for _, dir := range []string{conv1Logs, conv2Logs, filepath.Join(conv1Logs, "chunks")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	conv1Content := strings.Join([]string{
		`{"step_index":0,"type":"USER_INPUT","created_at":"2026-12-07T02:00:00Z","input_tokens":99999}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-01T02:00:00Z","model":"gemini-4-carbon","input_tokens":50000,"cache_read_tokens":10000,"output_tokens":1000}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-07T03:00:00Z","model":"gemini-4-carbon","input_tokens":1000,"cache_read_tokens":4000,"output_tokens":200}`,
		`{"step_index":3,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T05:00:00Z","model":"gemini-4-carbon","input_tokens":2000,"cache_read_tokens":8000,"output_tokens":500}`,
		`{"step_index":4,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T05:01:00Z","model":"gemini-4-carbon","input_tokens":0,"cache_read_tokens":0,"output_tokens":0}`,
	}, "\n") + "\n"
	conv1Transcript := filepath.Join(conv1Logs, "transcript.jsonl")
	if err := os.WriteFile(conv1Transcript, []byte(conv1Content), 0o600); err != nil {
		t.Fatal(err)
	}
	// 同目录下的 transcript_full.jsonl 与 chunks 子目录文件必须被忽略，避免双倍计数。
	if err := os.WriteFile(filepath.Join(conv1Logs, "transcript_full.jsonl"), []byte(conv1Content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(conv1Logs, "chunks", "transcript.jsonl"), []byte(conv1Content), 0o600); err != nil {
		t.Fatal(err)
	}

	// 第二个账号实例在同一天（上海时区 2026-12-08 01:30）也有消耗，应跨实例按日合并。
	conv2Content := `{"step_index":1,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-07T17:30:00Z","model":"gemini-4-neon-high","input_tokens":300,"cache_read_tokens":700,"output_tokens":100}` + "\n"
	if err := os.WriteFile(filepath.Join(conv2Logs, "transcript.jsonl"), []byte(conv2Content), 0o600); err != nil {
		t.Fatal(err)
	}

	client := NewAntigravityQuotaClient(AntigravityConfig{
		T3Paths: []string{t3Root},
	})
	client.now = func() time.Time { return now }
	client.runSwitch = func(ctx context.Context, args ...string) ([]byte, error) {
		return []byte(`{
			"today":{"input_tokens":500,"output_tokens":100,"cached_tokens":400,"total_tokens":1000},
			"daily":[
				{"date":"2026-12-08","input_tokens":500,"output_tokens":100,"cached_tokens":400,"total_tokens":1000}
			]
		}`), nil
	}

	records, err := client.FetchUsageRecords(context.Background())
	if err != nil {
		t.Fatalf("FetchUsageRecords: %v", err)
	}
	byKey := map[string]float64{}
	for _, rec := range records {
		byKey[rec.FilePath] = rec.Total
	}
	if len(records) != 3 {
		t.Fatalf("expected 3 records (1 switch + 2 t3 days), got %+v", records)
	}
	if byKey["agy-switch:2026-12-08"] != 1000 {
		t.Fatalf("switch 2026-12-08 = %v, want 1000", byKey["agy-switch:2026-12-08"])
	}
	if byKey["t3-antigravity:2026-12-07"] != 5200 {
		t.Fatalf("t3 2026-12-07 = %v, want 5200", byKey["t3-antigravity:2026-12-07"])
	}
	// 2026-12-08 汇总 conv-1 (2000+8000+500=10500) 与 conv-2 (300+700+100=1100) = 11600。
	if byKey["t3-antigravity:2026-12-08"] != 11600 {
		t.Fatalf("t3 2026-12-08 = %v, want 11600", byKey["t3-antigravity:2026-12-08"])
	}

	// 向 conv-1 追加新响应且 agy-switch 不可用时，缓存应感知文件大小变化并独立上报 T3 用量。
	appended := conv1Content + `{"step_index":5,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T06:00:00Z","model":"gemini-4-carbon","input_tokens":400,"cache_read_tokens":500,"output_tokens":100}` + "\n"
	if err := os.WriteFile(conv1Transcript, []byte(appended), 0o600); err != nil {
		t.Fatal(err)
	}
	client.runSwitch = func(ctx context.Context, args ...string) ([]byte, error) {
		return nil, os.ErrNotExist
	}
	recordsAfter, err := client.FetchUsageRecords(context.Background())
	if err != nil {
		t.Fatalf("FetchUsageRecords after append: %v", err)
	}
	byKeyAfter := map[string]float64{}
	for _, rec := range recordsAfter {
		byKeyAfter[rec.FilePath] = rec.Total
	}
	if byKeyAfter["t3-antigravity:2026-12-08"] != 12600 {
		t.Fatalf("t3 2026-12-08 after append = %v, want 12600", byKeyAfter["t3-antigravity:2026-12-08"])
	}
}
