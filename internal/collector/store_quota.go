package collector

import (
	"context"
	"strings"
	"time"

	"infohub/internal/localscan"
	"infohub/internal/store"
)

// CodexAccountSourcePrefix 为 agent_quota_observations 表中 Codex 账号级额度观测的命名空间前缀，
// 格式为 "codex:<email>"，与 Antigravity 的 "antigravity:<email>|<group>" 对齐。
const CodexAccountSourcePrefix = "codex:"

// FormatCodexAccountObservationSource 将邮箱编码为 Codex 账号额度存储键。
func FormatCodexAccountObservationSource(email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return ""
	}
	return CodexAccountSourcePrefix + email
}

// ParseCodexAccountObservationSource 从存储键中解析 Codex 账号邮箱。
func ParseCodexAccountObservationSource(source string) string {
	if !strings.HasPrefix(source, CodexAccountSourcePrefix) {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(strings.TrimPrefix(source, CodexAccountSourcePrefix)))
}

// StoreQuotaFetcher serves rate limits from the latest agent-reported quota
// observation instead of calling an online API. It backs remote-mode local
// collectors on servers that hold no Claude/Codex credentials themselves.
type StoreQuotaFetcher struct {
	store      store.IngestStore
	source     string
	staleAfter time.Duration
	now        func() time.Time
	lastStatus string
}

func NewStoreQuotaFetcher(ingestStore store.IngestStore, source string, staleAfter time.Duration) *StoreQuotaFetcher {
	return &StoreQuotaFetcher{
		store:      ingestStore,
		source:     source,
		staleAfter: staleAfter,
		now:        time.Now,
		lastStatus: "no_observation",
	}
}

func (f *StoreQuotaFetcher) FetchRateLimits(ctx context.Context) (localRateLimits, bool, error) {
	obs, email, ok, err := f.latestObservation()
	if err != nil {
		f.lastStatus = "store_error"
		return localRateLimits{}, false, err
	}
	if !ok {
		f.lastStatus = "no_observation"
		return localRateLimits{}, false, nil
	}
	if f.staleAfter > 0 && f.now().Sub(obs.ObservedAt) > f.staleAfter {
		f.lastStatus = "stale"
		return localRateLimits{}, false, nil
	}

	limits := localRateLimits{
		Email:      email,
		ObservedAt: obs.ObservedAt,
		FiveHour: localQuotaObservation{
			OK:          obs.Quota5hUsed >= 0,
			UsedPercent: obs.Quota5hUsed,
			ResetAt:     obs.Quota5hReset,
		},
		Week: localQuotaObservation{
			OK:          obs.QuotaWeekUsed >= 0,
			UsedPercent: obs.QuotaWeekUsed,
			ResetAt:     obs.QuotaWeekReset,
		},
	}
	limits = localscan.DiscardExpired(limits, f.now())
	if !limits.HasAny() {
		f.lastStatus = "no_observation"
		return localRateLimits{}, false, nil
	}
	f.lastStatus = "ok"
	return limits, true, nil
}

func (f *StoreQuotaFetcher) latestObservation() (store.AgentQuotaObservation, string, bool, error) {
	var (
		latest      store.AgentQuotaObservation
		latestEmail string
		found       bool
	)
	if f.source == localCodexSource {
		if groupStore, ok := f.store.(store.AgentQuotaGroupStore); ok {
			observations, err := groupStore.ListAgentQuotaObservations(CodexAccountSourcePrefix)
			if err != nil {
				return store.AgentQuotaObservation{}, "", false, err
			}
			for _, obs := range observations {
				email := ParseCodexAccountObservationSource(obs.Source)
				if email == "" {
					continue
				}
				if !found || obs.ObservedAt.After(latest.ObservedAt) {
					latest = obs
					latestEmail = email
					found = true
				}
			}
		}
	}

	fallback, ok, err := f.store.LatestAgentQuotaObservation(f.source)
	if err != nil {
		return store.AgentQuotaObservation{}, "", false, err
	}
	if ok && (!found || fallback.ObservedAt.After(latest.ObservedAt)) {
		// 若匿名观测仅比带邮箱记录略新或相等，保留已有邮箱上下文避免丢邮箱。
		if found && !fallback.ObservedAt.After(latest.ObservedAt) {
			return latest, latestEmail, true, nil
		}
		latest = fallback
		found = true
	}
	return latest, latestEmail, found, nil
}

func (f *StoreQuotaFetcher) LastStatus() string {
	return f.lastStatus
}
