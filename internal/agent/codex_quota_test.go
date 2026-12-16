package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"infohub/internal/config"
	"infohub/internal/localscan"
)

type stubCodexFallback struct {
	calls  int
	limits localscan.RateLimits
	ok     bool
	status string
	err    error
}

func (s *stubCodexFallback) FetchRateLimits(context.Context) (localscan.RateLimits, bool, error) {
	s.calls++
	return s.limits, s.ok, s.err
}

func (s *stubCodexFallback) LastStatus() string {
	return s.status
}

func TestParseCodexAppServerRateLimitsWeeklyOnlyPro(t *testing.T) {
	account := map[string]any{
		"account": map[string]any{
			"type":     "chatgpt",
			"email":    "QQCyan@gmail.com",
			"planType": "pro",
		},
	}
	rateLimits := map[string]any{
		"rateLimits": map[string]any{
			"limitId": "codex",
			"primary": map[string]any{
				"usedPercent":        4,
				"windowDurationMins": 10080,
				"resetsAt":           1797922615,
			},
			"secondary": nil,
		},
	}

	limits, ok := parseCodexAppServerRateLimits(account, rateLimits)
	if !ok {
		t.Fatal("expected rate limits to parse")
	}
	if limits.Email != "qqcyan@gmail.com" {
		t.Fatalf("email = %q, want qqcyan@gmail.com", limits.Email)
	}
	if limits.FiveHour.OK {
		t.Fatalf("pro weekly-only window must not populate 5H: %+v", limits.FiveHour)
	}
	if !limits.Week.OK || limits.Week.UsedPercent != 4 || limits.Week.ResetAt == "" {
		t.Fatalf("unexpected week limit: %+v", limits.Week)
	}
}

func TestCodexQuotaClientAppServerCacheAndResetRefresh(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	rpcCalls := 0
	fallback := &stubCodexFallback{}

	client := NewCodexQuotaClient(config.LocalCodexOnlineConfig{
		QuotaIntervalSeconds: 1200,
	}, nil)
	client.now = func() time.Time { return now }
	client.fallback = fallback
	client.findCLI = func() string { return "/opt/homebrew/bin/codex" }
	client.runRPC = func(context.Context, string) (localscan.RateLimits, error) {
		rpcCalls++
		return localscan.RateLimits{
			Email: "qqcyan@gmail.com",
			Week: localscan.QuotaObservation{
				OK:          true,
				UsedPercent: float64(rpcCalls * 5),
				ResetAt:     now.Add(10 * time.Minute).Format(time.RFC3339),
			},
		}, nil
	}

	// 首次请求走 app-server。
	got, ok, err := client.FetchRateLimits(context.Background())
	if err != nil || !ok || got.Email != "qqcyan@gmail.com" || got.Week.UsedPercent != 5 {
		t.Fatalf("first fetch = %+v ok=%v err=%v", got, ok, err)
	}
	if rpcCalls != 1 || fallback.calls != 0 {
		t.Fatalf("rpcCalls=%d fallback=%d", rpcCalls, fallback.calls)
	}

	// 缓存窗口内且未过重置时间，复用缓存不触发 RPC。
	now = now.Add(5 * time.Minute)
	got, ok, err = client.FetchRateLimits(context.Background())
	if err != nil || !ok || got.Week.UsedPercent != 5 {
		t.Fatalf("cached fetch = %+v ok=%v err=%v", got, ok, err)
	}
	if rpcCalls != 1 {
		t.Fatalf("expected cache hit, rpcCalls=%d", rpcCalls)
	}

	// 即使仍在 20 分钟缓存窗口内，只要窗口重置时间已到即刷新。
	now = now.Add(6 * time.Minute)
	got, ok, err = client.FetchRateLimits(context.Background())
	if err != nil || !ok || got.Week.UsedPercent != 10 {
		t.Fatalf("reset refresh fetch = %+v ok=%v err=%v", got, ok, err)
	}
	if rpcCalls != 2 {
		t.Fatalf("expected refresh after reset, rpcCalls=%d", rpcCalls)
	}
}

func TestCodexQuotaClientFallsBackToWhamAndCooldownsOnTotalFailure(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	rpcCalls := 0
	fallback := &stubCodexFallback{
		ok:     true,
		status: "ok",
		limits: localscan.RateLimits{
			Email: "qqcyan@gmail.com",
			Week:  localscan.QuotaObservation{OK: true, UsedPercent: 12},
		},
	}

	client := NewCodexQuotaClient(config.LocalCodexOnlineConfig{
		QuotaIntervalSeconds: 1200,
	}, nil)
	client.now = func() time.Time { return now }
	client.fallback = fallback
	client.findCLI = func() string { return "/opt/homebrew/bin/codex" }
	client.runRPC = func(context.Context, string) (localscan.RateLimits, error) {
		rpcCalls++
		return localscan.RateLimits{}, errors.New("app-server failed")
	}

	got, ok, err := client.FetchRateLimits(context.Background())
	if err != nil || !ok || got.Week.UsedPercent != 12 {
		t.Fatalf("fallback fetch = %+v ok=%v err=%v", got, ok, err)
	}
	if rpcCalls != 1 || fallback.calls != 1 {
		t.Fatalf("rpcCalls=%d fallback=%d", rpcCalls, fallback.calls)
	}

	// 两者均失败时进入冷却，窗口内不再重复触发。
	now = now.Add(25 * time.Minute)
	fallback.ok = false
	fallback.status = "unauthorized"
	if _, ok, _ := client.FetchRateLimits(context.Background()); ok {
		t.Fatal("expected failure when both app-server and fallback fail")
	}
	if client.LastStatus() != "unauthorized" {
		t.Fatalf("status = %q, want unauthorized", client.LastStatus())
	}
	beforeCalls := rpcCalls
	now = now.Add(2 * time.Minute)
	if _, ok, _ := client.FetchRateLimits(context.Background()); ok {
		t.Fatal("expected cooldown short-circuit")
	}
	if rpcCalls != beforeCalls {
		t.Fatalf("cooldown failed to suppress rpc calls: %d -> %d", beforeCalls, rpcCalls)
	}
}

func TestCodexQuotaClientStdioSubprocessRoundTrip(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub requires unix")
	}
	script := filepath.Join(t.TempDir(), "fake-codex")
	body := `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"id":1'*) echo '{"jsonrpc":"2.0","id":1,"result":{"userAgent":"fake"}}' ;;
    *'"id":2'*) echo '{"jsonrpc":"2.0","id":2,"result":{"account":{"type":"chatgpt","email":"qqcyan@gmail.com","planType":"pro"}}}' ;;
    *'"id":3'*) echo '{"jsonrpc":"2.0","id":3,"result":{"rateLimits":{"limitId":"codex","primary":{"usedPercent":4,"windowDurationMins":10080,"resetsAt":1797922615},"secondary":null}}}' ;;
  esac
done
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write fake codex: %v", err)
	}

	client := NewCodexQuotaClient(config.LocalCodexOnlineConfig{
		CLIPath:        script,
		TimeoutSeconds: 5,
	}, nil)
	client.fallback = &stubCodexFallback{}

	got, ok, err := client.FetchRateLimits(context.Background())
	if err != nil || !ok {
		t.Fatalf("subprocess fetch ok=%v err=%v", ok, err)
	}
	if got.Email != "qqcyan@gmail.com" || got.FiveHour.OK || !got.Week.OK || got.Week.UsedPercent != 4 {
		t.Fatalf("unexpected subprocess limits: %+v", got)
	}
}
