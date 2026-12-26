package admin

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/cache"
	"github.com/linsomniac/apt-cacher-ultra/internal/hostsem"
	"github.com/linsomniac/apt-cacher-ultra/internal/metrics"
)

// These tests drive real refreshes and SQLite commits without listeners or
// timers. Waiting for each pool walk also keeps its filesystem work deterministic.
func aggregateTestServer(t *testing.T) *Server {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	c, err := cache.Open(context.Background(), t.TempDir(), logger)
	if err != nil {
		t.Fatal(err)
	}
	r := metrics.NewRegistry()
	s := &Server{
		cfg:    Config{Cache: c, Registry: r, HostLimiter: hostsem.New(8)},
		logger: logger,
		gauges: newRefresherGauges(r, 32),
		proc:   newProcessGauges(r),
	}
	t.Cleanup(func() {
		s.walkWg.Wait()
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func assertAggregateMetric(t *testing.T, s *Server, sample string, want float64) {
	t.Helper()
	var rendered strings.Builder
	s.cfg.Registry.Render(&rendered)
	for _, line := range strings.Split(rendered.String(), "\n") {
		if value, ok := strings.CutPrefix(line, sample+" "); ok {
			got, err := strconv.ParseFloat(value, 64)
			if err != nil || got != want {
				t.Errorf("%s = %q, want %g", sample, value, want)
			}
			return
		}
	}
	// A lazily created counter with no events has no sample yet.
	if want != 0 {
		t.Errorf("missing %s, want %g", sample, want)
	}
}

func assertAggregateRuns(t *testing.T, s *Server, stage string, want float64) {
	t.Helper()
	assertAggregateMetric(t, s, `acu_admin_refresh_duration_seconds_count{stage="`+stage+`"}`, want)
}

func TestAggregateRefreshUnchangedDatabaseKeepsOtherWorkRunning(t *testing.T) {
	s := aggregateTestServer(t)
	ctx := context.Background()
	s.runRefreshOnce(ctx)
	s.walkWg.Wait()
	coverage, summary := s.repoCoverage.Load(), s.cacheSummaryByHostArch.Load()
	if coverage == nil || summary == nil {
		t.Fatal("initial refresh did not populate aggregates")
	}
	// A filesystem-only change must still appear in the disk gauge even
	// though the database and both expensive aggregates remain unchanged.
	if err := os.WriteFile(filepath.Join(s.cfg.Cache.Dir(), "pool", "orphan"), []byte("seven!!"), 0o600); err != nil {
		t.Fatal(err)
	}
	release, err := s.cfg.HostLimiter.Acquire(ctx, "example.test")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	s.runRefreshOnce(ctx)
	s.walkWg.Wait()
	if s.repoCoverage.Load() != coverage || s.cacheSummaryByHostArch.Load() != summary {
		t.Error("unchanged database rebuilt aggregate objects")
	}
	for _, stage := range []string{"repo_coverage", "cache_summary"} {
		assertAggregateRuns(t, s, stage, 1)
		assertAggregateMetric(t, s, `acu_admin_refresh_reused_total{stage="`+stage+`"}`, 1)
	}
	for _, stage := range []string{"cache_stats", "suite_stats", "pool_walk"} {
		assertAggregateRuns(t, s, stage, 2)
	}
	assertAggregateMetric(t, s, "acu_pool_disk_bytes", 7)
	assertAggregateMetric(t, s, "acu_active_hosts", 1)
}

func TestAggregateRefreshReconcileAndCachedPackageInvalidate(t *testing.T) {
	s := aggregateTestServer(t)
	c, ctx := s.cfg.Cache, context.Background()
	const host, suite, path = "example.test", "/dists/stable", "/pool/source.dsc"
	id := seedRepoCoverageSnapshot(t, s, c, "https", host, suite, nil, nil)
	s.walkWg.Wait()
	oldCoverage, oldSummary := s.repoCoverage.Load(), s.cacheSummaryByHostArch.Load()
	anchor, err := c.GetSnapshotMember(ctx, id, "InRelease")
	if err != nil {
		t.Fatal(err)
	}
	packageHash := strings.Repeat("a", 64)
	err = c.InsertReconciledMembers(ctx, id, []cache.SnapshotMember{{
		SnapshotID: id, Path: "main/Sources.diff/Index", BlobHash: anchor.BlobHash,
		DeclaredSHA256: anchor.DeclaredSHA256,
	}}, []cache.PackageHash{{
		CanonicalScheme: "https", CanonicalHost: host, Path: path,
		SnapshotID: id, DeclaredSHA256: packageHash, PackageName: "source", Architecture: "source",
	}})
	if err != nil {
		t.Fatal(err)
	}
	s.refreshDatabaseAggregates(ctx)
	got := s.repoCoverage.Load()
	if got == oldCoverage || got.PackageHashRowsTotal != 1 || got.SnapshotsWithSources != 1 || got.SnapshotsWithPdiff != 1 {
		t.Fatalf("in-place reconcile did not refresh coverage: %+v", got)
	}
	summary := s.cacheSummaryByHostArch.Load()
	if summary == oldSummary || (*summary)[host]["source"] != (cache.CacheSummaryEntry{PackageHashCount: 1}) {
		t.Fatalf("uncached reconciled package summary = %+v", summary)
	}
	fresh, err := c.GetSuiteFreshness(ctx, "https", host, suite)
	if err != nil || fresh == nil || fresh.CurrentSnapshotID == nil || *fresh.CurrentSnapshotID != id {
		t.Fatalf("test must retain the same current snapshot: %+v, %v", fresh, err)
	}
	// Caching a package changes bytes/counts without changing snapshots or
	// their package_hash rows; a snapshot-ID-only fingerprint would miss it.
	if err := c.PutBlob(ctx, packageHash, 47); err != nil {
		t.Fatal(err)
	}
	if err := c.PutURLPath(ctx, cache.URLPath{
		CanonicalScheme: "https", CanonicalHost: host, Path: path,
		BlobHash: &packageHash, UpstreamURL: "https://" + host + path,
	}); err != nil {
		t.Fatal(err)
	}
	s.refreshDatabaseAggregates(ctx)
	summary = s.cacheSummaryByHostArch.Load()
	want := cache.CacheSummaryEntry{PackageHashCount: 1, BlobCount: 1, BlobBytes: 47}
	if (*summary)[host]["source"] != want {
		t.Errorf("cached package summary = %+v, want %+v", (*summary)[host]["source"], want)
	}
	s.refreshDatabaseAggregates(ctx)
	if s.cacheSummaryByHostArch.Load() != summary {
		t.Error("unchanged summary after package cache fill was rebuilt")
	}
	assertAggregateRuns(t, s, "repo_coverage", 3)
	assertAggregateRuns(t, s, "cache_summary", 3)
}

func TestAggregateRefreshExternalCommitInvalidates(t *testing.T) {
	s := aggregateTestServer(t)
	c, ctx := s.cfg.Cache, context.Background()
	id := seedRepoCoverageSnapshot(t, s, c, "https", "example.test", "/dists/stable", nil, nil)
	s.walkWg.Wait()
	before := s.repoCoverage.Load()
	dsn := (&url.URL{Scheme: "file", Path: filepath.Join(c.Dir(), "cache.db")}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	// A row added to the suite's package list from another connection.
	res, err := db.ExecContext(ctx, `INSERT INTO package_list_entry
(package_list_id, canonical_scheme, canonical_host, path, declared_sha256, architecture)
SELECT package_list_id, 'https', 'example.test', '/pool/externally-added.deb', ?, 'amd64'
  FROM suite_freshness WHERE current_snapshot_id = ?`, strings.Repeat("b", 64), id)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("the external insert wrote %d rows (%v), want 1: the suite names a list", n, err)
	}
	s.refreshDatabaseAggregates(ctx)
	if got := s.repoCoverage.Load(); got == before || got.PackageHashRowsBinary != 1 {
		t.Errorf("external connection's commit did not refresh coverage: %+v", got)
	}
	assertAggregateRuns(t, s, "repo_coverage", 2)
	assertAggregateRuns(t, s, "cache_summary", 2)
}

func TestAggregateRefreshCommitDuringComputationPreventsReuse(t *testing.T) {
	s := aggregateTestServer(t)
	ctx := context.Background()
	var stamp aggregateRevision
	calls := 0
	refresh := func(ctx context.Context) bool {
		calls++
		ok := s.refreshRepoCoverage(ctx)
		if calls == 1 {
			// Commit after the read but before the post-read revision check.
			if err := s.cfg.Cache.PutBlob(ctx, strings.Repeat("c", 64), 1); err != nil {
				t.Fatal(err)
			}
		}
		return ok
	}
	s.aggregateMu.Lock()
	defer s.aggregateMu.Unlock()
	s.refreshAggregate(ctx, "repo_coverage", &stamp, refresh)
	if stamp.valid || s.repoCoverage.Load() == nil {
		t.Fatal("overlapping commit must permit publishing but prohibit reuse")
	}
	first := s.repoCoverage.Load()
	s.refreshAggregate(ctx, "repo_coverage", &stamp, refresh)
	if !stamp.valid || calls != 2 || s.repoCoverage.Load() == first {
		t.Fatal("unstable result was not retried and replaced")
	}
	s.refreshAggregate(ctx, "repo_coverage", &stamp, refresh)
	if calls != 2 {
		t.Fatal("stable replacement was not reused")
	}
}

func TestAggregateRefreshFailedStageRetriesIndependently(t *testing.T) {
	s := aggregateTestServer(t)
	ctx := context.Background()
	s.refreshDatabaseAggregates(ctx)
	priorCoverage := s.repoCoverage.Load()
	if err := s.cfg.Cache.PutBlob(ctx, strings.Repeat("d", 64), 1); err != nil {
		t.Fatal(err)
	}
	s.aggregateMu.Lock()
	s.refreshAggregate(ctx, "cache_summary", &s.summaryRevision, s.refreshCacheSummary)
	failedCtx, cancel := context.WithCancel(ctx)
	cancel()
	s.refreshAggregate(ctx, "repo_coverage", &s.coverageRevision, func(context.Context) bool {
		return s.refreshRepoCoverage(failedCtx)
	})
	s.aggregateMu.Unlock()
	if s.coverageRevision.valid || s.repoCoverage.Load() != priorCoverage {
		t.Fatal("failed query must invalidate reuse and retain the prior result")
	}
	priorSummary := s.cacheSummaryByHostArch.Load()
	// No writes between the failed read and this retry.
	s.refreshDatabaseAggregates(ctx)
	if s.repoCoverage.Load() == priorCoverage || s.cacheSummaryByHostArch.Load() != priorSummary {
		t.Error("failed stage must retry while successful stage reuses its result")
	}
	assertAggregateRuns(t, s, "repo_coverage", 3)
	assertAggregateRuns(t, s, "cache_summary", 2)
	assertAggregateMetric(t, s, `acu_admin_refresh_failures_total{stage="repo_coverage"}`, 1)
	assertAggregateMetric(t, s, `acu_admin_refresh_reused_total{stage="cache_summary"}`, 1)
}

func TestAggregateRefreshRevisionErrorInvalidatesBaseline(t *testing.T) {
	s := aggregateTestServer(t)
	ctx := context.Background()
	s.refreshDatabaseAggregates(ctx)
	coverage, summary := s.repoCoverage.Load(), s.cacheSummaryByHostArch.Load()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	s.refreshDatabaseAggregates(canceled)
	if s.coverageRevision.valid || s.summaryRevision.valid {
		t.Fatal("failed revision observation retained reusable baseline")
	}
	if s.repoCoverage.Load() != coverage || s.cacheSummaryByHostArch.Load() != summary {
		t.Fatal("failed observation replaced successful results")
	}
	s.refreshDatabaseAggregates(ctx)
	if s.repoCoverage.Load() == coverage || s.cacheSummaryByHostArch.Load() == summary {
		t.Fatal("revision observation failure did not force retry without a write")
	}
	if !s.coverageRevision.valid || !s.summaryRevision.valid {
		t.Fatal("successful retry did not restore reusable baselines")
	}
}

func TestAggregateRefreshClosedCacheDoesNotReuse(t *testing.T) {
	s := aggregateTestServer(t)
	ctx := context.Background()
	s.refreshDatabaseAggregates(ctx)
	coverage, summary := s.repoCoverage.Load(), s.cacheSummaryByHostArch.Load()
	if err := s.cfg.Cache.Close(); err != nil {
		t.Fatal(err)
	}
	s.refreshDatabaseAggregates(ctx)
	if s.coverageRevision.valid || s.summaryRevision.valid {
		t.Error("closed cache retained reusable baselines")
	}
	if s.repoCoverage.Load() != coverage || s.cacheSummaryByHostArch.Load() != summary {
		t.Error("closed cache did not retain prior successful values")
	}
	for _, stage := range []string{"repo_coverage", "cache_summary"} {
		assertAggregateRuns(t, s, stage, 2)
		assertAggregateMetric(t, s, `acu_admin_refresh_failures_total{stage="`+stage+`"}`, 1)
		assertAggregateMetric(t, s, `acu_admin_refresh_reused_total{stage="`+stage+`"}`, 0)
	}
}

func TestAggregateRefreshConsecutiveFailuresBackOff(t *testing.T) {
	// Guard against shift overflow for arbitrarily long failure streaks.
	for _, n := range []int{0, 1, 2, 3, 4, 5, 6, 7, 100, 1_000_000} {
		got := aggregateBackoffDelay(n)
		var want time.Duration
		switch n {
		case 0, 1:
			want = 0
		case 2:
			want = time.Minute
		case 3:
			want = 2 * time.Minute
		case 4:
			want = 4 * time.Minute
		case 5:
			want = 8 * time.Minute
		default:
			want = 15 * time.Minute
		}
		if got != want {
			t.Fatalf("aggregateBackoffDelay(%d) = %v, want %v", n, got, want)
		}
	}

	synctest.Test(t, func(t *testing.T) {
		s := aggregateTestServer(t)
		ctx := context.Background()

		calls := 0
		failRefresh := func(context.Context) bool {
			calls++
			return false
		}
		runCoverage := func() {
			s.aggregateMu.Lock()
			defer s.aggregateMu.Unlock()
			s.refreshAggregate(ctx, "repo_coverage", &s.coverageRevision, failRefresh)
		}

		// First failure allows one prompt retry on the next pass; second
		// consecutive failure on the unchanged revision begins 1m backoff.
		runCoverage()
		if calls != 1 {
			t.Fatalf("after failure 1: calls = %d, want 1", calls)
		}
		runCoverage()
		if calls != 2 {
			t.Fatalf("after failure 2: calls = %d, want 2", calls)
		}

		// Verify capped exponential backoff schedule: 1m -> 2m -> 4m -> 8m -> 15m -> 15m.
		wantDelays := []time.Duration{
			time.Minute,
			2 * time.Minute,
			4 * time.Minute,
			8 * time.Minute,
			15 * time.Minute,
			15 * time.Minute,
		}
		for i, delay := range wantDelays {
			beforeCalls := calls
			// Halfway and 1s before expiry: must not re-query while revision is unchanged.
			time.Sleep(delay / 2)
			runCoverage()
			if calls != beforeCalls {
				t.Fatalf("step %d (%v): re-queried at %v (calls=%d, want %d)", i, delay, delay/2, calls, beforeCalls)
			}
			time.Sleep(delay - delay/2 - time.Second)
			runCoverage()
			if calls != beforeCalls {
				t.Fatalf("step %d (%v): re-queried 1s early (calls=%d, want %d)", i, delay, calls, beforeCalls)
			}
			// Per-stage isolation: cache_summary still succeeds while repo_coverage is backed off.
			if i == 0 {
				s.aggregateMu.Lock()
				s.refreshAggregate(ctx, "cache_summary", &s.summaryRevision, s.refreshCacheSummary)
				s.aggregateMu.Unlock()
				if !s.summaryRevision.valid || s.cacheSummaryByHostArch.Load() == nil {
					t.Fatal("backoff on repo_coverage blocked independent cache_summary stage")
				}
			}
			// At exact expiry: must retry once and record the next failure.
			time.Sleep(time.Second)
			runCoverage()
			if calls != beforeCalls+1 {
				t.Fatalf("step %d (%v): did not retry at expiry (calls=%d, want %d)", i, delay, calls, beforeCalls+1)
			}
		}
		assertAggregateMetric(t, s, `acu_admin_refresh_reused_total{stage="repo_coverage"}`, 0)
	})
}

func TestAggregateRefreshBackoffResetsOnRevisionChangeAndSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := aggregateTestServer(t)
		ctx := context.Background()

		shouldFail := true
		calls := 0
		refresh := func(ctx context.Context) bool {
			calls++
			if shouldFail {
				return false
			}
			return s.refreshRepoCoverage(ctx)
		}
		runCoverage := func() {
			s.aggregateMu.Lock()
			defer s.aggregateMu.Unlock()
			s.refreshAggregate(ctx, "repo_coverage", &s.coverageRevision, refresh)
		}

		// Enter 1m backoff on initial revision.
		runCoverage()
		runCoverage()
		if calls != 2 {
			t.Fatalf("calls = %d, want 2", calls)
		}
		time.Sleep(10 * time.Second)
		runCoverage()
		if calls != 2 {
			t.Fatalf("re-queried during 1m backoff: calls = %d, want 2", calls)
		}

		// (1) Advancing DatabaseRevision resets backoff immediately without waiting for cooldown.
		if err := s.cfg.Cache.PutBlob(ctx, strings.Repeat("e", 64), 10); err != nil {
			t.Fatal(err)
		}
		shouldFail = false
		runCoverage()
		if calls != 3 || !s.coverageRevision.valid || s.coverageRevision.consecutiveFailures != 0 {
			t.Fatalf("DB revision change did not reset backoff: calls=%d valid=%v failures=%d",
				calls, s.coverageRevision.valid, s.coverageRevision.consecutiveFailures)
		}

		// (2) Succeeding after a backoff window resets the failure streak back to the start.
		if err := s.cfg.Cache.PutBlob(ctx, strings.Repeat("f", 64), 20); err != nil {
			t.Fatal(err)
		}
		shouldFail = true
		runCoverage() // failure 1 -> retry allowed
		runCoverage() // failure 2 -> 1m backoff
		time.Sleep(time.Minute)
		runCoverage() // failure 3 -> 2m backoff
		if calls != 6 {
			t.Fatalf("calls = %d, want 6", calls)
		}
		// Advance past 2m cooldown and succeed.
		time.Sleep(2 * time.Minute)
		shouldFail = false
		runCoverage()
		if calls != 7 || !s.coverageRevision.valid || s.coverageRevision.consecutiveFailures != 0 {
			t.Fatalf("success after cooldown did not reset backoff: calls=%d valid=%v failures=%d",
				calls, s.coverageRevision.valid, s.coverageRevision.consecutiveFailures)
		}

		// Next failure streak on a fresh revision starts at 0 -> 1m (not 4m).
		if err := s.cfg.Cache.PutBlob(ctx, strings.Repeat("1", 64), 30); err != nil {
			t.Fatal(err)
		}
		shouldFail = true
		runCoverage() // failure 1 -> prompt retry
		runCoverage() // failure 2 -> fresh 1m backoff
		if calls != 9 {
			t.Fatalf("calls = %d, want 9", calls)
		}
		time.Sleep(30 * time.Second)
		runCoverage()
		if calls != 9 {
			t.Fatalf("re-queried inside fresh 1m backoff: calls = %d, want 9", calls)
		}
		time.Sleep(30 * time.Second)
		runCoverage()
		if calls != 10 {
			t.Fatalf("did not retry after fresh 1m backoff (streak was not reset): calls = %d, want 10", calls)
		}
	})
}

type capturingLogHandler struct {
	mu       sync.Mutex
	records  []capturedLog
	onRecord func(msg string, attrs map[string]string)
}

type capturedLog struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

func (h *capturingLogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *capturingLogHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]string)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, capturedLog{level: r.Level, msg: r.Message, attrs: attrs})
	cb := h.onRecord
	h.mu.Unlock()
	if cb != nil {
		cb(r.Message, attrs)
	}
	return nil
}

func (h *capturingLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *capturingLogHandler) WithGroup(string) slog.Handler      { return h }

func (h *capturingLogHandler) refresherFailureMetrics() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, rec := range h.records {
		if rec.msg == "refresher_query_failed" {
			out = append(out, rec.attrs["metric_name"])
		}
	}
	return out
}

func TestRefresherCancelMidRefreshShortCircuitsAndSuppressesWarnings(t *testing.T) {
	newServerWithCapture := func(t *testing.T, onRecord func(msg string, attrs map[string]string)) (*Server, *capturingLogHandler) {
		t.Helper()
		h := &capturingLogHandler{onRecord: onRecord}
		logger := slog.New(h)
		c, err := cache.Open(context.Background(), t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		r := metrics.NewRegistry()
		s := &Server{
			cfg:    Config{Cache: c, Registry: r, HostLimiter: hostsem.New(8)},
			logger: logger,
			gauges: newRefresherGauges(r, 32),
			proc:   newProcessGauges(r),
		}
		t.Cleanup(func() {
			s.walkWg.Wait()
			if err := c.Close(); err != nil {
				t.Error(err)
			}
		})
		return s, h
	}

	t.Run("cancel after cache_stats short-circuits all remaining stages", func(t *testing.T) {
		lifecycleCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s, logs := newServerWithCapture(t, func(msg string, attrs map[string]string) {
			if msg == "admin_refresh_complete" && attrs["stage"] == "cache_stats" {
				cancel()
			}
		})
		release, err := s.cfg.HostLimiter.Acquire(context.Background(), "example.test")
		if err != nil {
			t.Fatal(err)
		}
		defer release()

		s.runRefreshOnce(lifecycleCtx)
		s.walkWg.Wait()

		assertAggregateRuns(t, s, "cache_stats", 1)
		for _, skipped := range []string{"suite_stats", "database_revision", "repo_coverage", "cache_summary", "pool_walk"} {
			assertAggregateRuns(t, s, skipped, 0)
		}
		assertAggregateMetric(t, s, "acu_active_hosts", 0)
		if failed := logs.refresherFailureMetrics(); len(failed) != 0 {
			t.Errorf("unexpected refresher_query_failed warnings on shutdown cancel: %v", failed)
		}
	})

	t.Run("cancel after repo_coverage short-circuits cache_summary and later stages", func(t *testing.T) {
		lifecycleCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s, logs := newServerWithCapture(t, func(msg string, attrs map[string]string) {
			if msg == "admin_refresh_complete" && attrs["stage"] == "repo_coverage" {
				cancel()
			}
		})

		s.runRefreshOnce(lifecycleCtx)
		s.walkWg.Wait()

		assertAggregateRuns(t, s, "cache_stats", 1)
		assertAggregateRuns(t, s, "suite_stats", 1)
		assertAggregateRuns(t, s, "repo_coverage", 1)
		assertAggregateRuns(t, s, "cache_summary", 0)
		assertAggregateRuns(t, s, "pool_walk", 0)
		if failed := logs.refresherFailureMetrics(); len(failed) != 0 {
			t.Errorf("unexpected refresher_query_failed warnings on mid-aggregate cancel: %v", failed)
		}
	})

	t.Run("direct parent cancellation suppresses warnings and does not arm backoff", func(t *testing.T) {
		s, logs := newServerWithCapture(t, nil)
		canceled, cancel := context.WithCancel(context.Background())
		cancel()

		s.refreshCacheStats(canceled)
		s.refreshSuiteStats(canceled)
		_, _ = s.databaseRevision(canceled)
		s.refreshRepoCoverage(canceled)
		s.refreshCacheSummary(canceled)
		if failed := logs.refresherFailureMetrics(); len(failed) != 0 {
			t.Errorf("parent cancellation emitted refresher_query_failed warnings: %v", failed)
		}

		// Cancelling mid-query inside refreshAggregate must not arm backoff.
		midCtx, midCancel := context.WithCancel(context.Background())
		s.aggregateMu.Lock()
		s.refreshAggregate(midCtx, "repo_coverage", &s.coverageRevision, func(ctx context.Context) bool {
			midCancel()
			return s.refreshRepoCoverage(ctx)
		})
		s.aggregateMu.Unlock()
		if s.coverageRevision.consecutiveFailures != 0 {
			t.Errorf("parent cancellation armed backoff: consecutiveFailures = %d, want 0", s.coverageRevision.consecutiveFailures)
		}
		if failed := logs.refresherFailureMetrics(); len(failed) != 0 {
			t.Errorf("mid-query cancellation emitted refresher_query_failed warnings: %v", failed)
		}
	})

	t.Run("genuine closed-cache and timeout failures still log refresher_query_failed", func(t *testing.T) {
		s, logs := newServerWithCapture(t, nil)
		if err := s.cfg.Cache.Close(); err != nil {
			t.Fatal(err)
		}
		s.runRefreshOnce(context.Background())
		s.walkWg.Wait()

		got := make(map[string]int)
		for _, m := range logs.refresherFailureMetrics() {
			got[m]++
		}
		for _, want := range []string{
			"acu_blobs_db_count",
			"acu_suites_tracked",
			"database_revision",
			"acu_package_hash_rows_by_kind",
			"acu_cache_summary_by_host_arch",
		} {
			if got[want] == 0 {
				t.Errorf("missing refresher_query_failed warning for %q on closed cache (got %v)", want, got)
			}
		}

		// Timeout (DeadlineExceeded) and non-parent-canceled errors must still warn.
		s.logRefresherFailure(context.Background(), "timeout_stage", context.DeadlineExceeded, 10*time.Second)
		s.logRefresherFailure(context.Background(), "orphan_cancel_stage", context.Canceled, time.Second)
		got = make(map[string]int)
		for _, m := range logs.refresherFailureMetrics() {
			got[m]++
		}
		if got["timeout_stage"] != 1 || got["orphan_cancel_stage"] != 1 {
			t.Errorf("expected warnings for timeout and non-parent cancel, got %v", got)
		}
	})
}
