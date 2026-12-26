package admin

import (
	"context"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/cache"
)

const (
	aggregateBackoffInitial = time.Minute
	aggregateBackoffMax     = 15 * time.Minute
)

type aggregateRevision struct {
	revision cache.DatabaseRevision
	valid    bool

	// Per-stage failure backoff state, guarded by Server.aggregateMu.
	failedRevision      cache.DatabaseRevision
	consecutiveFailures int
	retryAfter          time.Time
}

// aggregateBackoffDelay returns the cooldown after consecutiveFailures on an
// unchanged database revision. A single failure retries on the next pass so a
// transient error heals promptly; persistent failures back off exponentially
// (1m -> 2m -> 4m -> 8m -> 15m cap) until a query succeeds or the revision changes.
func aggregateBackoffDelay(consecutiveFailures int) time.Duration {
	if consecutiveFailures < 2 {
		return 0
	}
	shift := consecutiveFailures - 2
	if shift >= 4 { // 1m << 4 = 16m > 15m cap; avoid shift overflow
		return aggregateBackoffMax
	}
	return min(aggregateBackoffInitial<<shift, aggregateBackoffMax)
}

func (a *aggregateRevision) shouldBackoff(rev cache.DatabaseRevision, now time.Time) bool {
	if a.consecutiveFailures == 0 {
		return false
	}
	if a.failedRevision != rev {
		a.resetBackoff()
		return false
	}
	return !a.retryAfter.IsZero() && now.Before(a.retryAfter)
}

func (a *aggregateRevision) recordFailure(rev cache.DatabaseRevision, now time.Time) {
	if a.consecutiveFailures > 0 && a.failedRevision == rev {
		a.consecutiveFailures++
	} else {
		a.failedRevision = rev
		a.consecutiveFailures = 1
	}
	if delay := aggregateBackoffDelay(a.consecutiveFailures); delay > 0 {
		a.retryAfter = now.Add(delay)
	} else {
		a.retryAfter = time.Time{}
	}
}

func (a *aggregateRevision) resetBackoff() {
	a.failedRevision = cache.DatabaseRevision{}
	a.consecutiveFailures = 0
	a.retryAfter = time.Time{}
}

// refreshDatabaseAggregates avoids scanning large package catalogs again when
// their inputs have not changed. These two results depend only on stored DB
// contents, with no wall-clock expiry. Other gauges (particularly the pool walk)
// keep their own refresh cadence because database revisions do not cover them.
func (s *Server) refreshDatabaseAggregates(ctx context.Context) {
	s.aggregateMu.Lock()
	defer s.aggregateMu.Unlock()
	s.refreshAggregate(ctx, "repo_coverage", &s.coverageRevision, s.refreshRepoCoverage)
	s.refreshAggregate(ctx, "cache_summary", &s.summaryRevision, s.refreshCacheSummary)
}

// Caller holds aggregateMu. Failed queries and writes overlapping a computation
// invalidate only that stage. Successful results are still published during
// sustained writes, just as before; they must be recomputed on the next pass.
// Consecutive failures on an unchanged database revision back off per stage
// until a query succeeds or DatabaseRevision advances.
func (s *Server) refreshAggregate(ctx context.Context, stage string, stamp *aggregateRevision, refresh func(context.Context) bool) {
	if ctx.Err() != nil {
		stamp.valid = false
		return
	}
	before, err := s.databaseRevision(ctx)
	if err == nil && stamp.valid && stamp.revision == before {
		s.gauges.refreshReused.Inc(stage)
		return
	}
	if err == nil && stamp.shouldBackoff(before, time.Now()) {
		return
	}
	stamp.valid = false
	if ctx.Err() != nil {
		return
	}
	if !refresh(ctx) {
		if err == nil && ctx.Err() == nil {
			stamp.recordFailure(before, time.Now())
		}
		return
	}
	stamp.resetBackoff()
	if err != nil || ctx.Err() != nil {
		return
	}
	after, err := s.databaseRevision(ctx)
	if err == nil && before == after {
		stamp.revision = after
		stamp.valid = true
	}
}

func (s *Server) databaseRevision(parent context.Context) (cache.DatabaseRevision, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	revision, err := s.cfg.Cache.DatabaseRevision(ctx)
	s.observeRefresh("database_revision", start, err)
	if err != nil {
		s.logRefresherFailure(parent, "database_revision", err, time.Since(start))
	}
	return revision, err
}
