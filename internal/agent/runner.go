package agent

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"infohub/internal/collector"
	"infohub/internal/localscan"
	"infohub/internal/model"
	"infohub/internal/store"
)

const pushChunkSize = 1000

type quotaFetcher interface {
	FetchRateLimits(context.Context) (localscan.RateLimits, bool, error)
}

type groupFetcher interface {
	FetchGroups(context.Context) ([]QuotaGroup, error)
}

type groupUsageFetcher interface {
	FetchUsageRecords(context.Context) ([]store.LocalUsageRecord, error)
}

type Runner struct {
	cfg           Config
	logger        *slog.Logger
	client        *Client
	quotaFetchers map[string]quotaFetcher
	antigravity   groupFetcher
	bootstrapped  map[string]bool
	now           func() time.Time
}

func NewRunner(cfg Config, version string, logger *slog.Logger) *Runner {
	runner := &Runner{
		cfg:           cfg,
		logger:        logger,
		client:        NewClient(cfg.Server, cfg.MachineID, version),
		quotaFetchers: map[string]quotaFetcher{},
		bootstrapped:  map[string]bool{},
		now:           time.Now,
	}
	if cfg.ClaudeQuota.Enabled {
		runner.quotaFetchers["claude_local"] = collector.NewClaudeOnlineQuotaClient(cfg.ClaudeQuota, logger)
	}
	if cfg.CodexQuota.Enabled {
		runner.quotaFetchers["codex_local"] = collector.NewCodexOnlineQuotaClient(cfg.CodexQuota, logger)
	}
	if cfg.Antigravity.Enabled {
		runner.antigravity = NewAntigravityFetcher(cfg.Antigravity, logger)
	}
	return runner
}

// RunOnce scans every enabled source incrementally and pushes the new
// records. Parse state is only persisted for sources whose pushes all
// succeeded, so failed uploads are retried on the next run.
func (r *Runner) RunOnce(ctx context.Context) error {
	state, err := loadState(r.cfg.StatePath)
	if err != nil {
		return err
	}

	var (
		dirty    bool
		failures []string
	)
	for _, source := range []string{"claude_local", "codex_local"} {
		sourceCfg, ok := r.cfg.Sources[source]
		if !ok || !sourceCfg.Enabled {
			continue
		}
		if err := r.runSource(ctx, state, source, sourceCfg); err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", source, err))
			r.logger.Warn("agent source push failed", "source", source, "error", err)
			continue
		}
		dirty = true
	}
	if r.antigravity != nil {
		if err := r.runAntigravity(ctx); err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", antigravitySource, err))
			r.logger.Warn("agent antigravity push failed", "error", err)
		}
	}

	if dirty {
		if err := state.save(r.cfg.StatePath); err != nil {
			return err
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("agent run finished with errors: %s", strings.Join(failures, "; "))
	}
	return nil
}

func (r *Runner) runSource(ctx context.Context, state *stateFile, source string, sourceCfg SourceConfig) error {
	scanner := &localscan.Scanner{
		Source: source,
		Paths:  sourceCfg.Paths,
		Logger: r.logger,
		Now:    r.now,
	}

	parseStates := state.parseStates(source)
	if !r.bootstrapped[source] {
		parseStates = state.parseStatesBefore(source, recentSyncCutoff(r.now()).Unix())
	}

	scanStart := time.Now()
	nextStates, records, err := scanner.ScanIncremental(ctx, parseStates)
	if err != nil {
		return err
	}
	scanDuration := time.Since(scanStart)

	var resetFiles []string
	for _, next := range nextStates {
		if next.Reset {
			resetFiles = append(resetFiles, next.FilePath)
		}
	}

	quotaStart := time.Now()
	quota := r.fetchQuota(ctx, source)
	quotaDuration := time.Since(quotaStart)

	r.logger.Info("agent local collect complete",
		"source", source,
		"records", len(records),
		"scan_duration", scanDuration,
		"quota_duration", quotaDuration,
	)

	if len(records) == 0 && len(resetFiles) == 0 && quota == nil {
		r.markBootstrapped(source)
		r.logger.Debug("agent source up to date", "source", source)
		return nil
	}

	// First chunk carries reset_files and the quota observation; an empty
	// records push still refreshes the quota when the machine is idle.
	chunks := chunkRecords(records, pushChunkSize)
	if len(chunks) == 0 {
		chunks = [][]store.LocalUsageRecord{nil}
	}
	pushStart := time.Now()
	for index, chunk := range chunks {
		var (
			chunkResets []string
			chunkQuota  *localscan.RateLimits
		)
		if index == 0 {
			chunkResets = resetFiles
			chunkQuota = quota
		}
		if err := r.client.PushUsage(ctx, source, chunkResets, chunk, chunkQuota); err != nil {
			return err
		}
	}

	state.apply(source, nextStates)
	r.markBootstrapped(source)
	r.logger.Info("agent push complete",
		"source", source,
		"records", len(records),
		"reset_files", len(resetFiles),
		"quota_attached", quota != nil,
		"push_duration", time.Since(pushStart),
	)
	return nil
}

func (r *Runner) markBootstrapped(source string) {
	if r.bootstrapped == nil {
		r.bootstrapped = map[string]bool{}
	}
	r.bootstrapped[source] = true
}

func recentSyncCutoff(now time.Time) time.Time {
	local := now.In(model.ShanghaiLocation)
	_, weekStart := model.UsageDates(local)
	weekBegin, err := time.ParseInLocation("2006-01-02", weekStart, model.ShanghaiLocation)
	if err != nil {
		return now.AddDate(0, 0, -14)
	}
	return weekBegin.AddDate(0, 0, -7)
}

// runAntigravity reports quota groups and optional local token usage read via
// AntiGravity Switch. Nothing is pushed when both lookups fail, so the server
// keeps the previous groups until they go stale.
func (r *Runner) runAntigravity(ctx context.Context) error {
	groups, groupErr := r.antigravity.FetchGroups(ctx)
	if groupErr == nil && len(groups) == 0 {
		groupErr = fmt.Errorf("no quota groups matched")
	}
	var records []store.LocalUsageRecord
	if fetcher, ok := r.antigravity.(groupUsageFetcher); ok {
		var err error
		records, err = fetcher.FetchUsageRecords(ctx)
		if err != nil {
			r.logger.Warn("agent antigravity usage fetch failed", "error", err)
		}
	}
	if groupErr != nil && len(records) == 0 {
		return groupErr
	}
	if err := r.client.PushQuotaGroups(ctx, antigravitySource, groups, records...); err != nil {
		return err
	}
	r.logger.Info("agent antigravity push complete", "groups", len(groups), "records", len(records))
	return groupErr
}

func (r *Runner) fetchQuota(ctx context.Context, source string) *localscan.RateLimits {
	fetcher := r.quotaFetchers[source]
	if fetcher == nil {
		return nil
	}
	limits, ok, err := fetcher.FetchRateLimits(ctx)
	if err != nil {
		r.logger.Warn("online quota fetch failed", "source", source, "error", err)
		return nil
	}
	if !ok || !limits.HasAny() {
		return nil
	}
	return &limits
}

func chunkRecords(records []store.LocalUsageRecord, size int) [][]store.LocalUsageRecord {
	if len(records) == 0 {
		return nil
	}
	chunks := make([][]store.LocalUsageRecord, 0, (len(records)+size-1)/size)
	for start := 0; start < len(records); start += size {
		end := min(start+size, len(records))
		chunks = append(chunks, records[start:end])
	}
	return chunks
}
