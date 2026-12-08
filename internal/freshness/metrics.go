package freshness

import (
	"context"
	"errors"

	"github.com/linsomniac/apt-cacher-ultra/internal/cache"
	"github.com/linsomniac/apt-cacher-ultra/internal/metrics"
)

// Freshness / adoption metrics declared per SPEC5 §10.4.3. Registered
// on metrics.Default at package init so the admin /metrics scraper
// sees them. Counter/histogram label sets must align with SPEC5
// §10.4.3 — adding a new outcome string here means updating the spec
// inventory.
//
// AIDEV-NOTE: classifyAdoptionOutcome is a TOTAL function over
// non-nil errors returned by Adopter.Run / RunDetached. The sum of
// acu_adoption_total across all outcome values equals the number of
// adoption attempts, so a missing classification would silently
// under-count a category. Adding a new ErrAdoption* sentinel means
// classifying it AND extending the SPEC5 §10.4.3 outcome enum.
// Outcome inventory: success, refused (spec C5 refusal states; the
// reason says which), release_date_in_future, timed_out
// (adoption.max_duration), unpinned_suite, gpg_failed, parse_failed,
// member_mismatch, member_fetch_failed, db_failed, run_failed, and
// panicked (Checker.recoverAdoption).
//
// AIDEV-NOTE: metrics added by the flat-repository work, outside the
// SPEC5 §10.4.3 inventory: acu_clock_steps_detected_total (spec C4) and
// acu_legacy_snapshots_quarantined_total (spec §6.1, startup legacy
// trust audit), both unlabelled counters; acu_adoption_failing_suites
// (spec C7, unlabelled gauge); acu_freshness_waiting_for_slot (spec C4,
// unlabelled gauge); acu_freshness_unlogged_panics_total (deferred minor
// B-44, unlabelled counter); acu_repair_deferred_total (deferred minor
// B-31, counter by host); acu_strict_adoption_waits_total (spec C10,
// counter by host); acu_suites_reaped_total (spec C9, design review M-16,
// counter by reason: idle, non_canonical, junk);
// acu_anchorless_sniff_rejected_total (spec C4 Dispatch 4, counter by
// host); acu_suite_reaper_last_run_unixtime (spec C9, deferred minor
// F-13, unlabelled gauge); acu_adoption_reconcile_failed_total (Task 9b's
// fix round 2, the re-review's V-R2M1, counter by stage: decision, heal,
// on_demand); acu_adoption_refused_total (the GC and upstream hardening
// plan's Task 8, the final review's F2-M2, counter by reason: the closed
// refusal-reason enum); acu_upstream_auth_rejected_total (the
// upstream_auth plan's Task 7, counter by host: a 401/403 to the checker's
// own request inside an [[upstream_auth]] scope). The flip barrier's
// acu_flip_hold_skipped_total, acu_flip_hold_expired_total,
// acu_flip_quiet_cut_short_total, acu_flip_waiters_over_cap_total,
// acu_flip_slow_anchor_reads_total and
// acu_flip_gate_panics_total (spec C8, unlabelled counters) and
// acu_flip_barrier_active (unlabelled gauge) are declared in
// internal/flipgate. An adoption ended by shutdown is not an adoption
// outcome: it logs adoption_abandoned_at_shutdown and counts nowhere.
var (
	freshnessRefusedPendingSuites = metrics.NewGauge("acu_freshness_refused_pending_suites", "Suites with unpublished content blocked by a policy refusal.")
	freshnessPendingSuites        = metrics.NewGauge("acu_freshness_pending_suites", "Suites with observed upstream content not yet published, excluding policy refusals.")
	freshnessOldestPendingSeconds = metrics.NewGauge("acu_freshness_oldest_pending_seconds", "Age since first observation of the oldest unpublished upstream change, excluding policy refusals; refreshed each scheduler tick.")

	freshnessSkippedTotal = metrics.NewCounterWithCap(
		"acu_freshness_skipped_total", "Checks skipped by cooldown or a busy suite, by lock owner and host.",
		metrics.DefaultMaxSeries, "reason", "host",
	)

	freshnessCheckTotal = metrics.NewCounterWithCap(
		"acu_freshness_check_total",
		"Total freshness checks completed, labeled by result and host (SPEC5 §10.4.3).",
		metrics.DefaultMaxSeries,
		"result", "host",
	)

	// freshnessAnchorReconstructedTotal counts SPEC2 §7.4 recoveries:
	// an adopted suite whose InRelease url_path anchor was reaped
	// (SPEC4 §5 GC TTL) and which the checker reconstructed in-place
	// instead of freezing. A non-zero value means anchors are being
	// reaped out from under live suites — the GC identity guard
	// (SPEC4 §5 guard (d)) should drive this back to zero over time.
	freshnessAnchorReconstructedTotal = metrics.NewCounterWithCap(
		"acu_freshness_anchor_reconstructed_total",
		"Metadata anchor url_path rows reconstructed during freshness recovery, by host (SPEC2 §7.4).",
		metrics.DefaultMaxSeries,
		"host",
	)

	// strictWaitsTotal counts requests that waited for a host's signed
	// adoptions in flight before strict mode decided (spec C10).
	strictWaitsTotal = metrics.NewCounterWithCap(
		"acu_strict_adoption_waits_total",
		"Unvouched .deb requests that waited for the host's adoptions in flight before strict mode decided, by host (spec C10).",
		metrics.DefaultMaxSeries,
		"host",
	)

	// repairDeferredTotal counts repairs and reconciles of an unchanged
	// suite that found no free admission slot and wait for its next
	// unchanged check (deferred minor B-31: the DEBUG line alone was
	// invisible).
	repairDeferredTotal = metrics.NewCounterWithCap(
		"acu_repair_deferred_total",
		"Repairs and reconciles deferred because no adoption slot was free, by host (spec C4).",
		metrics.DefaultMaxSeries,
		"host",
	)

	// repairYieldedTotal counts repairs and reconciles that gave way
	// (repair_yield.go), by what they gave way to: adoption (an adoption
	// needed the repair's slots) or check (a check of the repair's own
	// suite was due). A closed two-value enum.
	repairYieldedTotal = metrics.NewCounterWithCap(
		"acu_repair_yielded_total",
		"Repairs and reconciles that gave way, by what to: adoption or check.",
		metrics.DefaultMaxSeries,
		"to",
	)

	// suitesReapedTotal counts the suites the suite reaper deleted, by
	// reason (spec C9, design review M-16): a closed three-value enum —
	// idle, non_canonical, junk — so dashboards see reaping without
	// parsing suite_reaped lines.
	suitesReapedTotal = metrics.NewCounterWithCap(
		"acu_suites_reaped_total",
		"Suites the suite reaper deleted, by reason: idle, non_canonical or junk (spec C9).",
		metrics.DefaultMaxSeries,
		"reason",
	)

	// anchorlessSniffRejectedTotal counts the anchorless refresh's 200
	// answers whose body failed the flat index sniff (spec C4 Dispatch 4,
	// "counter anchorless_sniff_rejected"): the cached row stays. By host,
	// so an upstream that answers HTML shows where it is.
	anchorlessSniffRejectedTotal = metrics.NewCounterWithCap(
		"acu_anchorless_sniff_rejected_total",
		"Anchorless refresh 200 answers whose body failed the flat index sniff; the cached row stays (spec C4).",
		metrics.DefaultMaxSeries,
		"host",
	)

	// freshnessStaleSuites is the per-tick gauge of suites whose
	// last_success_at has aged past staleSuiteFactor*refresh (SPEC §7.4
	// observability). Labeled adopted=true|false so a frozen ADOPTED
	// suite — the case that silently served stale metadata for a week in
	// the field — is directly alertable.
	freshnessStaleSuites = metrics.NewGaugeWithCap(
		"acu_freshness_stale_suites",
		"Suites whose last_success_at is older than staleSuiteFactor*refresh, by adopted state (SPEC §7.4).",
		metrics.DefaultMaxSeries,
		"adopted",
	)

	// clockStepsTotal counts detected wall-clock steps: a past-event stamp
	// found in the future (backward, spec C4) and the reaper's forward step
	// (deferred minor F-17).
	clockStepsTotal = metrics.NewCounter(
		"acu_clock_steps_detected_total",
		"Wall-clock steps detected: a past-event timestamp found in the future (a backward step), "+
			"or the wall clock run ahead of the monotonic clock between reaper runs (a forward step).",
	)

	// reaperLastRunUnixtime is when the suite reaper last completed a run
	// (deferred minor F-13): an alert on its age catches a reaper that
	// stopped, as acu_gc_last_run_unixtime does for GC.
	reaperLastRunUnixtime = metrics.NewGauge(
		"acu_suite_reaper_last_run_unixtime",
		"Unix-seconds timestamp of the suite reaper's last completed run (spec C9).",
	)

	// legacyQuarantinedTotal counts pre-v7 snapshots the startup trust
	// audit quarantined (spec §6.1); the reason is in the WARN line.
	legacyQuarantinedTotal = metrics.NewCounter(
		"acu_legacy_snapshots_quarantined_total",
		"Pre-v7 snapshots quarantined by the startup legacy trust audit.",
	)

	// adoptionFailingSuites is the number of suites whose latest adoption
	// attempt failed (refusal states excluded, spec C7), refreshed every
	// scheduler tick. 0 when no adopter is wired: records left by an
	// earlier run with adoption enabled are inert.
	adoptionFailingSuites = metrics.NewGauge(
		"acu_adoption_failing_suites",
		"Suites whose latest adoption attempt failed, refusal states excluded; refreshed every scheduler tick (spec C7).",
	)

	// freshnessWaitingForSlot is the number of suites waiting for an
	// adoption slot; the scheduler re-checks each as soon as capacity it
	// can use is released (spec C4).
	freshnessWaitingForSlot = metrics.NewGauge(
		"acu_freshness_waiting_for_slot",
		"Suites waiting for an adoption slot; each is re-checked as soon as one it can use is released (spec C4).",
	)

	// freshnessUnloggedPanics counts recovered panics — of a freshness
	// check (scheduled or client-triggered), a scheduler tick, the
	// start-time retry spread, an adoption, its counters and admin ring
	// event, its failure record, the adoption heartbeat, a repair or
	// reconcile, a suite reaper run or POST /forget — that could not be
	// logged because reporting them panicked too, or that struck the
	// counting itself (an adoption's counters and ring event), and POST
	// /reconcile's snapshot read failure line when logging it panicked
	// while the suite was held (the H1 final review's prod minor 1): a
	// bug, please report it. Every boundary counts through unloggedPanic
	// (deferred minors B-18, B-44, E-42, E-45; review M-2 of the H1 plan,
	// and of Task 9 for checkLockedSafe's report).
	freshnessUnloggedPanics = metrics.NewCounter(
		"acu_freshness_unlogged_panics_total",
		"Recovered panics — of a freshness check (scheduled or client-triggered), scheduler tick, retry spread, adoption and its counters, failure record, adoption heartbeat, repair, reconcile, reaper run or POST /forget — that could not be logged because reporting them panicked too, or that struck the counting itself; also a POST /reconcile log line that panicked while it held the suite (a bug).",
	)

	// upstreamAuthRejectedTotal counts the checker's own requests that
	// upstream answered 401 or 403 inside an [[upstream_auth]] scope (a
	// needs-credentials outcome, classify), by canonical host. Every one
	// counts; the WARN beside it is rate-limited.
	upstreamAuthRejectedTotal = metrics.NewCounterWithCap(
		"acu_upstream_auth_rejected_total",
		"Freshness requests upstream refused with 401 or 403 inside an upstream_auth scope (the repository needs credentials), by host.",
		metrics.DefaultMaxSeries,
		"host",
	)

	adoptionTotal = metrics.NewCounterWithCap(
		"acu_adoption_total",
		"Total adoption attempts, labeled by outcome and host (SPEC5 §10.4.3).",
		metrics.DefaultMaxSeries,
		"outcome", "host",
	)

	// adoptionDurationBuckets are SPEC5 §10.4.3 — 1s..1h covers fast
	// inline adoptions and slow large-archive flips with hot prefetch.
	adoptionDurationBuckets = []float64{1, 5, 10, 30, 60, 300, 600, 1800, 3600}

	adoptionDurationSeconds = metrics.NewHistogramWithCap(
		"acu_adoption_duration_seconds",
		"Wall-clock adoption duration in seconds, by outcome and host (SPEC5 §10.4.3).",
		adoptionDurationBuckets,
		metrics.DefaultMaxSeries,
		"outcome", "host",
	)

	adoptionFormDriftTotal = metrics.NewCounterWithCap(
		"acu_adoption_form_drift_total",
		"Adoptions whose signature form changed from the prior current snapshot (SPEC5 §10.4.3).",
		metrics.DefaultMaxSeries,
		"prior_form", "new_form", "host",
	)

	packageListWritesTotal = metrics.NewCounterWithCap(
		"acu_adoption_package_list_writes_total",
		"Adoption commits by how they wrote the suite's package list: mode difference (only the rows that changed), rewrite (the whole list; reason first, no_difference, large, list_changed, mismatch or disabled) or none (an unsigned snapshot).",
		metrics.DefaultMaxSeries,
		"mode", "reason", "host",
	)

	hotPrefetchTotal = metrics.NewCounterWithCap(
		"acu_hot_prefetch_total",
		"Hot-prefetch outcomes during adoption, labeled by outcome and host (SPEC5 §10.4.3).",
		metrics.DefaultMaxSeries,
		"outcome", "host",
	)

	adoptionHeartbeatFailuresTotal = metrics.NewCounterWithCap(
		"acu_adoption_heartbeat_failures_total",
		"Per-host count of adoption heartbeat-write failures (SPEC5 §10.4.3 / SPEC4 §10.2).",
		metrics.DefaultMaxSeries,
		"host",
	)

	// SPEC6_5 §10.3 / §7.4: adoption-member-skip / Sources-parse /
	// pdiff-Index-parse counters. Cardinality is a closed enum per
	// label (≤ 5 values for reason, ≤ 2 for outcome) so the totals
	// stay well under metric_series_cap.
	adoptionMembersSkippedTotal = metrics.NewCounterWithCap(
		"acu_adoption_members_skipped_total",
		"Release members skipped during adoption, by reason (SPEC6_5 §10.3).",
		metrics.DefaultMaxSeries,
		"reason",
	)

	// adoptionMemberRetriesTotal counts SPEC6_7 §1 in-adoption member
	// retries by outcome: "success" = a retry attempt recovered the
	// member (the stale-mirror window closed in time), "exhausted" =
	// every retry failed and the member proceeded down the pre-retry
	// path (tolerant skip or fatal). Closed 2-value enum.
	adoptionMemberRetriesTotal = metrics.NewCounterWithCap(
		"acu_adoption_member_retries_total",
		"In-adoption member fetch retries, by outcome (SPEC6_7 §10).",
		metrics.DefaultMaxSeries,
		"outcome",
	)

	// adoptionMemberRepairsTotal counts SPEC6_7 §3 freshness-tick
	// repair attempts on integrity-skipped members, by outcome
	// ("success" = member promoted into the snapshot, "failure" =
	// fetch/validation/DB failure; retried next tick, "not_published" =
	// upstream answers with the member's compressed sibling; its record
	// is retired). Closed 3-value enum.
	adoptionMemberRepairsTotal = metrics.NewCounterWithCap(
		"acu_adoption_member_repairs_total",
		"Freshness-tick repairs of integrity-skipped members, by outcome (SPEC6_7 §10).",
		metrics.DefaultMaxSeries,
		"outcome",
	)

	// adoptionServeTargetMissingTotal counts SPEC6_8 serve-contract guard
	// blocks: an adoption deferred because a requestable IndexTarget group
	// (an allowlisted arch, or the always-required "all" pseudo-arch) the
	// signed Release declared was absent from the snapshot. Steady state is
	// ZERO — any nonzero value means the prior snapshot is being held back
	// because committing would 404 `apt update`. Labeled by arch; closed
	// low-cardinality enum (allowlist arches ∪ {all, source}). Alert on it.
	adoptionServeTargetMissingTotal = metrics.NewCounterWithCap(
		"acu_adoption_serve_target_missing_total",
		"Adoptions deferred because a requestable IndexTarget group the Release declared was absent from the snapshot, by arch (SPEC6_8).",
		metrics.DefaultMaxSeries,
		"arch",
	)

	// adoptionReconciledTotal counts SPEC6_8 in-place reconcile heals — a
	// requestable IndexTarget fetched into an existing degraded snapshot —
	// by architecture (bounded enum). Pairs inversely with
	// acu_serve_snapshot_index_target_404_total, which falls to zero as a
	// suite heals. The arch label comes from the GPG-verified Release
	// declaration (not client-controlled), so no bounding helper is needed.
	adoptionReconciledTotal = metrics.NewCounterWithCap(
		"acu_adoption_reconciled_total",
		"Requestable IndexTargets healed into an existing snapshot by in-place reconcile, by architecture (SPEC6_8).",
		metrics.DefaultMaxSeries,
		"architecture",
	)

	// adoptionReconcileFailedTotal counts every adoption_reconcile_failed
	// line, whatever its level, by stage: decision, heal or on_demand (a
	// closed enum; Checker.logReconcileFailure). A failing decision is
	// logged at WARN once per snapshot (the re-review's V-R2M1), so the
	// count is what shows it recurring.
	adoptionReconcileFailedTotal = metrics.NewCounterWithCap(
		"acu_adoption_reconcile_failed_total",
		"Failed in-place reconciles, by stage: decision (an unchanged check's re-parse of the snapshot's anchor), heal or on_demand (SPEC6_8).",
		metrics.DefaultMaxSeries,
		"stage",
	)

	// adoptionRefusedTotal counts every adoption_refused line (an attempt
	// ended in a refusal state, recordAdoptionFailure), by reason: one of
	// cache's closed refusalReasons (cardinality 8), so signer_downgrade —
	// a possible on-path strip — can be alerted on apart from the benign
	// refusals that share acu_adoption_total{outcome="refused"} (the final
	// review's F2-M2). A refusal decided before a slot is taken counts here
	// too, as it logs adoption_refused.
	adoptionRefusedTotal = metrics.NewCounterWithCap(
		"acu_adoption_refused_total",
		"Adoption attempts that ended in a refusal state (an adoption_refused line), by reason: upstream_older, rollback_refused, unsigned_downgrade_refused, unsigned_unconfirmed, unsigned_too_large, anchor_absent, unsigned_disabled or signer_downgrade.",
		metrics.DefaultMaxSeries,
		"reason",
	)

	adoptionSourcesParsedTotal = metrics.NewCounterWithCap(
		"acu_adoption_sources_parsed_total",
		"Sources index files processed during adoption, by outcome (SPEC6_5 §10.3).",
		metrics.DefaultMaxSeries,
		"outcome",
	)

	adoptionPdiffIndexesParsedTotal = metrics.NewCounterWithCap(
		"acu_adoption_pdiff_indexes_parsed_total",
		"pdiff Index files processed during adoption, by outcome (SPEC6_5 §10.3).",
		metrics.DefaultMaxSeries,
		"outcome",
	)

	// AIDEV-NOTE: SPEC6_5 §10.3 also lists
	// acu_package_hash_rows_by_kind{kind} (gauge) and
	// acu_serve_hash_validated_total{path_class,outcome} (counter).
	// The gauge is wired by the §2.4 status-surface refresher (a
	// separate task). The validated counter requires the validated_hash
	// log field to flow from the handler validation sites (deferred
	// per §2.3 follow-up).
)

// classifyAdoptionOutcome maps the err return from Adopter.Run /
// RunDetached to one of the SPEC5 §10.4.3 outcome labels. nil → success.
//
// Specific sentinels first; everything else collapses into run_failed
// so the sum across outcomes equals the number of completed adoptions.
// Adding a new ErrAdoption* sentinel that should surface as a distinct
// outcome must extend this switch AND the SPEC5 §10.4.3 enum.
func classifyAdoptionOutcome(err error) string {
	if err == nil {
		return "success"
	}
	switch {
	case errors.Is(err, ErrAdoptionUpstreamOlder), errors.Is(err, ErrAdoptionRollbackRefused),
		errors.Is(err, ErrAdoptionUnsignedDowngradeRefused), errors.Is(err, ErrAdoptionUnsignedTooLarge),
		errors.Is(err, ErrAdoptionSignerDowngrade):
		return "refused"
	case errors.Is(err, ErrAdoptionReleaseDateInFuture):
		return "release_date_in_future"
	case errors.Is(err, ErrAdoptionPanicked):
		return "panicked"
	// timed_out stays ahead of the member and DB sentinels: a deadline that
	// surfaces through a %w chain is timed_out — including a commit that
	// hit commitTimeout. Member-fetch errors flatten their cause with %v,
	// so they never match here; spawnAdoption reclassifies as timed_out an
	// attempt whose adoption.max_duration passed in the member pipeline,
	// never one whose deadline passed in the flip barrier (ruling R-C2).
	case errors.Is(err, context.DeadlineExceeded):
		return "timed_out"
	// unpinned_suite is checked BEFORE gpg_failed: the verifier wraps
	// its return with both ErrAdoptionGPGFailed (the runShared
	// category sentinel) and ErrAdoptionUnpinnedSuite (the specific
	// SPEC5 §10.4.3 unpinned-pin reason). Without this ordering all
	// unpinned errors collapse into gpg_failed and the rollout signal
	// for integrity.require_pinned_signer is invisible to operators.
	case errors.Is(err, ErrAdoptionUnpinnedSuite):
		return "unpinned_suite"
	case errors.Is(err, ErrAdoptionGPGFailed):
		return "gpg_failed"
	case errors.Is(err, ErrAdoptionParseFailed):
		return "parse_failed"
	case errors.Is(err, ErrAdoptionMemberMismatch):
		return "member_mismatch"
	case errors.Is(err, ErrAdoptionMemberFetchFailed):
		// SPEC5 §10.4.3: broken out of the run_failed catch-all so the
		// dominant real-world failure (a declared member the upstream
		// won't serve intact — size/content-length mismatch, transport
		// error, or 5xx) is operator-distinguishable. The reason chip
		// carries the specific member via AdoptionMemberError.
		return "member_fetch_failed"
	case errors.Is(err, ErrAdoptionDBFailed):
		// SPEC5 §10.4.3: a local cache/DB fault (blob write, rehash,
		// snapshot insert) is operationally distinct from an upstream
		// member problem — surface it separately, not as run_failed.
		return "db_failed"
	}
	return "run_failed"
}

// classifyAdoptionReason produces the SPEC5 §10.5
// `recent_adoptions[].reason` short tag for one completed adoption.
// Returns "" on success.
//
// The outcome bucket determines the dominant tag for every category
// except gpg_failed; that bucket is broken out into the specific
// verifier sentinel via the injected gpgClassifier (production wires
// gpg.ClassifyVerifyErr). When gpgClassifier is nil or returns "",
// the reason falls back to the bucket label so callers always get a
// usable string for non-success rows.
//
// AIDEV-NOTE: keep the gpg-bucket reasons in lockstep with
// gpg.ClassifyVerifyErr. Adding a new gpg sentinel without extending
// that function would surface as crypto_verify_failed on the UI even
// when the underlying error is more specific.
func classifyAdoptionReason(err error, outcome string, gpgClassifier func(error) string) string {
	if err == nil {
		return ""
	}
	switch outcome {
	case "refused":
		// AIDEV-NOTE: one case per refusal sentinel (overview, B
		// carry-forward). A refusal recorded under another reason would be
		// misread — rollback_refused is in admin's refusalKeepsCurrent, which
		// hides the lag of a suite that is in fact behind — so an
		// unrecognised refusal falls back to the outcome, which the admin
		// page shows as a failure.
		switch {
		case errors.Is(err, ErrAdoptionUpstreamOlder):
			return cache.ReasonUpstreamOlder
		case errors.Is(err, ErrAdoptionRollbackRefused):
			return cache.ReasonRollbackRefused
		case errors.Is(err, ErrAdoptionUnsignedDowngradeRefused):
			return cache.ReasonUnsignedDowngradeRefused
		case errors.Is(err, ErrAdoptionUnsignedTooLarge):
			return cache.ReasonUnsignedTooLarge
		case errors.Is(err, ErrAdoptionSignerDowngrade):
			return cache.ReasonSignerDowngrade
		}
		return outcome
	case "panicked":
		return cache.ReasonPanic
	}
	if outcome == "gpg_failed" && gpgClassifier != nil {
		if r := gpgClassifier(err); r != "" {
			return r
		}
	}
	return outcome
}
