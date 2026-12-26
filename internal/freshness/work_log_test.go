package freshness

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/cache"
	"github.com/linsomniac/apt-cacher-ultra/internal/fetch"
	"github.com/linsomniac/apt-cacher-ultra/internal/hostsem"
	"github.com/linsomniac/apt-cacher-ultra/internal/upstreamauth"
)

func waitWorkRecord(t *testing.T, logs *lockedBuffer, event string, match func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, r := range logRecords(t, logs, event) {
			if match(r) {
				return r
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("missing %s record while work is still blocked: %s", event, logs.String())
	return nil
}

// Hold the real database writer before candidate creation: the previous
// progress ticker had not even started here and later depended on this writer.
func TestAdoptionProgressSurvivesBlockedWriter(t *testing.T) {
	r := newRetryRig(t, 0)
	r.adopt()
	logs := adoptionLogs(r)
	r.adopter.progressInterval = 20 * time.Millisecond
	release, err := r.cache.HoldWriterForTest(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.adopter.Run(ctx, SuiteRef{"http", rigHost, rigSuite}, r.release("next", 0), "", "") }()
	defer func() { release(); cancel(); <-done }()
	waitWorkRecord(t, logs, "adoption_in_progress", func(rec map[string]any) bool {
		waits, _ := rec["waits"].(map[string]any)
		return waits["database_write"] == float64(1) && rec["phase"] == "prepare"
	})
}

// Verification happens before the snapshot heartbeat can exist.
func TestAdoptionProgressIncludesVerification(t *testing.T) {
	r := newRetryRig(t, 0)
	r.adopt()
	logs := adoptionLogs(r)
	r.adopter.progressInterval = 20 * time.Millisecond
	r.ver.blockNext()
	r.up.set(r.release("next", 0))
	r.checker.Check(t.Context(), "http", rigHost, rigSuite)
	defer func() { r.cancelLifetime(); r.checker.WaitForAdoptions() }()
	waitWorkRecord(t, logs, "adoption_in_progress", func(rec map[string]any) bool { return rec["phase"] == "verify" })
	for range 10 {
		r.checker.Check(t.Context(), "http", rigHost, rigSuite)
	}
	busy := r.events("freshness_check_busy")
	if len(busy) != 1 || busy[0]["reason"] != "adoption" || busy[0]["phase"] != "verify" || busy[0]["adoption_id"] == nil {
		t.Fatalf("busy checks should name their owner once: %v", busy)
	}
}

func TestManualReconcileGivesWayToFreshness(t *testing.T) {
	r := newRetryRig(t, time.Minute)
	r.adopt()
	r.clock.advance(time.Minute)
	r.adopter.architectureAllowlist = map[string]struct{}{"amd64": {}}
	snapshot := *r.row().CurrentSnapshotID
	if err := r.cache.DeleteSnapshotMembersForTest(t.Context(), snapshot, "main/binary-amd64/Packages"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(r.cache.BlobPath(shaOf(r.pkgs))); err != nil {
		t.Fatal(err)
	}
	hold := &holdFetcher{fakeFetcher: r.members, hold: rigPkgsURL,
		entered: make(chan struct{}, 1), release: make(chan struct{}), held: make(chan struct{})}
	r.adopter.fetcher = hold
	if !r.checker.Reconcile(t.Context(), "http", rigHost, rigSuite) {
		t.Fatal("reconcile not started")
	}
	select {
	case <-waitEntered(hold):
	case <-time.After(3 * time.Second):
		close(hold.release)
		t.Fatal("reconcile never reached its member")
	}
	r.up.set(r.release("next", 0))
	got := r.checker.CheckNow(t.Context(), "http", rigHost, rigSuite)
	settle(t, r, hold)
	if got != "changed" || *r.row().CurrentSnapshotID == snapshot {
		t.Fatalf("release stayed behind manual reconcile: %s", got)
	}
	yields := r.events("repair_yielded")
	if len(yields) != 1 || yields[0]["to"] != "check" {
		t.Fatalf("missing yield diagnostic: %v", yields)
	}
}

func TestSlowRepairSurvivesUnchangedRefreshes(t *testing.T) {
	r, hold, _ := degradedRig(t, time.Minute)
	startRepair(t, r, hold)
	defer func() { close(hold.release); r.checker.WaitForAdoptions() }()
	for range 3 {
		r.clock.advance(time.Minute)
		if got := r.checker.CheckNow(t.Context(), "http", rigHost, rigSuite); got != "unchanged" && got != "not_modified" {
			t.Fatalf("unchanged probe = %s", got)
		}
		select {
		case <-hold.held:
			t.Fatal("unchanged refresh cancelled a slow repair")
		default:
		}
		if *r.row().LastSuccessAt != r.clock.now().Unix() {
			t.Fatal("probe did not update last checked")
		}
	}
	if len(r.events("repair_yielded")) != 0 {
		t.Fatal("unchanged release should let maintenance finish")
	}
}

func TestMaintenanceProbeDoesNotYieldOnNoopOrCancellation(t *testing.T) {
	r, hold, _ := degradedRig(t, 0)
	startRepair(t, r, hold)
	defer func() { close(hold.release); r.checker.WaitForAdoptions() }()
	// The strict timestamp CAS is a no-op in the same second. That is not
	// evidence that maintenance needs to yield.
	r.checker.CheckNow(t.Context(), "http", rigHost, rigSuite)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r.checker.CheckNow(ctx, "http", rigHost, rigSuite)
	select {
	case <-hold.held:
		t.Fatal("unchanged/no-op or cancelled caller interrupted repair")
	default:
	}
	if len(r.events("repair_yielded")) != 0 {
		t.Fatal("repair unexpectedly yielded")
	}
}

func TestMaintenanceProbeUsesReservedHostSlot(t *testing.T) {
	r, hold, _ := degradedRig(t, 0)
	startRepair(t, r, hold)
	defer func() { close(hold.release); r.checker.WaitForAdoptions() }()
	r.checker.hostSem = hostsem.New(1)
	release, err := r.checker.hostSem.Acquire(t.Context(), rigHost)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	key := suiteKey("http", rigHost, rigSuite)
	v, _ := r.checker.repairs.Load(key)
	start := time.Now()
	_, handled := r.checker.checkDuringRepair(t.Context(), SuiteRef{"http", rigHost, rigSuite}, key, checkOpts{bypassCooldown: true}, v.(*repairRun))
	if elapsed := time.Since(start); !handled || elapsed > time.Second {
		t.Fatalf("saturated bulk slots must not prevent the unchanged probe: handled=%v elapsed=%v", handled, elapsed)
	}
}

func TestMaintenanceProbePendingStateStillHonorsCooldown(t *testing.T) {
	r, hold, _ := degradedRig(t, time.Minute)
	startRepair(t, r, hold)
	defer func() { close(hold.release); r.checker.WaitForAdoptions() }()
	row := r.row()
	seen := r.clock.now().Unix()
	row.InReleaseChangeSeenAt = &seen
	if err := r.cache.UpdateSuiteFreshness(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	key := suiteKey("http", rigHost, rigSuite)
	v, _ := r.checker.repairs.Load(key)
	rep, handled := r.checker.checkDuringRepair(t.Context(), SuiteRef{"http", rigHost, rigSuite}, key, checkOpts{}, v.(*repairRun))
	if !handled || rep.result != resultSkipped {
		t.Fatalf("pending state before due check must not cancel repair: %+v %v", rep, handled)
	}
	_, handled = r.checker.checkDuringRepair(t.Context(), SuiteRef{"http", rigHost, rigSuite}, key, checkOpts{bypassCooldown: true}, v.(*repairRun))
	if handled {
		t.Fatal("explicit due retry must enter ordinary check")
	}
}

func TestMaintenanceProbeHonorsHeldLateralInline(t *testing.T) {
	r := newRetryRig(t, 0)
	r.adoptDetached()
	inline := r.release("bad-inline", 0)
	r.up.set(inline)
	key := suiteKey("http", rigHost, rigSuite)
	run := &repairRun{snapshotID: *r.row().CurrentSnapshotID}
	r.checker.repairs.Store(key, run)
	defer r.checker.repairs.Delete(key)
	// A detached retry may have cleared the failure record while the
	// separate lateral memo still holds this exact inline content.
	r.checker.lateralHolds.Store(key, lateralHold{key: hashOf(inline), retryAt: r.clock.now().Add(time.Minute).Unix()})
	r.clock.advance(time.Second)
	_, handled := r.checker.checkDuringRepair(t.Context(), SuiteRef{"http", rigHost, rigSuite}, key, checkOpts{bypassCooldown: true}, run)
	if !handled {
		t.Fatal("held inline content should not repeatedly interrupt detached repair")
	}
	r.clock.advance(time.Minute)
	_, handled = r.checker.checkDuringRepair(t.Context(), SuiteRef{"http", rigHost, rigSuite}, key, checkOpts{bypassCooldown: true}, run)
	if handled {
		t.Fatal("due inline retry must enter ordinary verification")
	}
}

func TestSlowRepairSurvivesOutOfScopeAuthDeniedOnAbsentAnchors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		adopt func(*retryRig)
		deny  func(*retryRig)
	}{
		{
			name:  "detached_InRelease_403",
			adopt: adoptDetachedOn,
			deny: func(r *retryRig) {
				r.up.setFail(rigAnchorURL, &fetch.StatusError{Code: 403})
			},
		},
		{
			name:  "detached_InRelease_401",
			adopt: adoptDetachedOn,
			deny: func(r *retryRig) {
				r.up.setFail(rigAnchorURL, &fetch.StatusError{Code: 401})
			},
		},
		{
			name:  "unsigned_InRelease_404_ReleaseGPG_403",
			adopt: adoptUnsignedOn,
			deny: func(r *retryRig) {
				r.up.setFail(rigReleaseGPGURL, &fetch.StatusError{Code: 403})
			},
		},
		{
			name:  "unsigned_InRelease_and_ReleaseGPG_403",
			adopt: adoptUnsignedOn,
			deny: func(r *retryRig) {
				r.up.setFail(rigAnchorURL, &fetch.StatusError{Code: 403})
				r.up.setFail(rigReleaseGPGURL, &fetch.StatusError{Code: 403})
			},
		},
		{
			name:  "unsigned_InRelease_403_ReleaseGPG_401",
			adopt: adoptUnsignedOn,
			deny: func(r *retryRig) {
				r.up.setFail(rigAnchorURL, &fetch.StatusError{Code: 403})
				r.up.setFail(rigReleaseGPGURL, &fetch.StatusError{Code: 401})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRetryRig(t, time.Minute)
			tc.adopt(r)
			r.adopter.architectureAllowlist = map[string]struct{}{"amd64": {}}
			snapshot := *r.row().CurrentSnapshotID
			if err := r.cache.DeleteSnapshotMembersForTest(t.Context(), snapshot, "main/binary-amd64/Packages"); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(r.cache.BlobPath(shaOf(r.pkgs))); err != nil {
				t.Fatal(err)
			}
			hold := &holdFetcher{
				fakeFetcher: r.members,
				hold:        rigPkgsURL,
				entered:     make(chan struct{}, 1),
				release:     make(chan struct{}),
				held:        make(chan struct{}),
			}
			r.adopter.fetcher = hold
			if !r.checker.Reconcile(t.Context(), "http", rigHost, rigSuite) {
				t.Fatal("reconcile not started")
			}
			released := false
			releaseHold := func() {
				if !released {
					released = true
					close(hold.release)
				}
			}
			defer func() { releaseHold(); r.checker.WaitForAdoptions() }()
			select {
			case <-waitEntered(hold):
			case <-time.After(3 * time.Second):
				t.Fatal("reconcile never reached its member")
			}
			tc.deny(r)
			for range 3 {
				r.clock.advance(time.Minute)
				if got := r.checker.CheckNow(t.Context(), "http", rigHost, rigSuite); got != "unchanged" && got != "not_modified" {
					t.Fatalf("unchanged probe = %s, want unchanged or not_modified", got)
				}
				select {
				case <-hold.held:
					t.Fatal("out-of-scope 401/403 on absent signature anchor cancelled in-flight repair")
				default:
				}
				if got := r.row().LastSuccessAt; got == nil || *got != r.clock.now().Unix() {
					t.Fatalf("LastSuccessAt = %v, want %d", got, r.clock.now().Unix())
				}
			}
			if ev := r.events("repair_yielded"); len(ev) != 0 {
				t.Fatalf("repair_yielded = %v, want none on out-of-scope 401/403", ev)
			}
			releaseHold()
			r.checker.WaitForAdoptions()
			if _, err := r.cache.GetSnapshotMember(t.Context(), snapshot, "main/binary-amd64/Packages"); err != nil {
				t.Fatalf("reconciled member missing after repair completed: %v", err)
			}
		})
	}
}

func TestMaintenanceProbeAuthAndPresenceYields(t *testing.T) {
	for _, tc := range []struct {
		name              string
		scheme            string
		auth              func(*testing.T) *upstreamauth.Set
		adopt             func(*retryRig)
		configure         func(*retryRig)
		wantHandled       bool
		wantReleaseGPGHit bool
	}{
		{
			name:   "detached_in_scope_403_InRelease_yields",
			scheme: "https",
			auth:   func(t *testing.T) *upstreamauth.Set { return authSet(t, clientOnlyRule(rigHost, "/r/")) },
			adopt:  adoptDetachedOn,
			configure: func(r *retryRig) {
				r.up.setFail(rigURLOn("https", rigAnchorURL), &fetch.StatusError{Code: 403})
			},
			wantHandled: false,
		},
		{
			name:   "detached_in_scope_401_InRelease_yields",
			scheme: "https",
			auth:   func(t *testing.T) *upstreamauth.Set { return authSet(t, clientOnlyRule(rigHost, "/r/")) },
			adopt:  adoptDetachedOn,
			configure: func(r *retryRig) {
				r.up.setFail(rigURLOn("https", rigAnchorURL), &fetch.StatusError{Code: 401})
			},
			wantHandled: false,
		},
		{
			name:   "detached_newly_present_InRelease_yields",
			scheme: "http",
			adopt:  adoptDetachedOn,
			configure: func(r *retryRig) {
				r.up.set(r.release("v2", 0))
			},
			wantHandled: false,
		},
		{
			name:   "unsigned_in_scope_403_InRelease_yields",
			scheme: "https",
			auth:   func(t *testing.T) *upstreamauth.Set { return authSet(t, clientOnlyRule(rigHost, "/r/")) },
			adopt:  adoptUnsignedOn,
			configure: func(r *retryRig) {
				r.up.setFail(rigURLOn("https", rigAnchorURL), &fetch.StatusError{Code: 403})
			},
			wantHandled: false,
		},
		{
			name:   "unsigned_in_scope_403_ReleaseGPG_yields",
			scheme: "https",
			auth:   func(t *testing.T) *upstreamauth.Set { return authSet(t, clientOnlyRule(rigHost, "/r/")) },
			adopt:  adoptUnsignedOn,
			configure: func(r *retryRig) {
				r.up.setFail(rigURLOn("https", rigReleaseGPGURL), &fetch.StatusError{Code: 403})
			},
			wantHandled:       false,
			wantReleaseGPGHit: true,
		},
		{
			name:   "unsigned_newly_present_InRelease_yields",
			scheme: "http",
			adopt:  adoptUnsignedOn,
			configure: func(r *retryRig) {
				r.up.set(r.release("v2", 0))
			},
			wantHandled: false,
		},
		{
			name:   "unsigned_newly_present_ReleaseGPG_after_out_of_scope_403_InRelease_yields",
			scheme: "http",
			adopt:  adoptUnsignedOn,
			configure: func(r *retryRig) {
				r.up.setFail(rigAnchorURL, &fetch.StatusError{Code: 403})
				r.up.setAt(rigReleaseGPGURL, armoredSig("v2 sig"))
			},
			wantHandled:       false,
			wantReleaseGPGHit: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var auth *upstreamauth.Set
			if tc.auth != nil {
				auth = tc.auth(t)
			}
			r := newRetryRigOn(t, 0, tc.scheme, auth)
			tc.adopt(r)
			tc.configure(r)
			ref := SuiteRef{CanonicalScheme: tc.scheme, CanonicalHost: rigHost, SuitePath: rigSuite}
			key := suiteKey(tc.scheme, rigHost, rigSuite)
			run := &repairRun{snapshotID: *r.row().CurrentSnapshotID}
			r.checker.repairs.Store(key, run)
			defer r.checker.repairs.Delete(key)
			r.clock.advance(time.Second)
			rep, handled := r.checker.checkDuringRepair(t.Context(), ref, key, checkOpts{bypassCooldown: true}, run)
			if handled != tc.wantHandled {
				t.Fatalf("checkDuringRepair() handled = %v (report=%+v), want %v", handled, rep, tc.wantHandled)
			}
			if tc.wantReleaseGPGHit {
				if hits := len(r.up.etagsSent(rigURLOn(tc.scheme, rigReleaseGPGURL))); hits != 1 {
					t.Fatalf("Release.gpg probe count = %d, want 1", hits)
				}
			}
		})
	}
}

func TestRepairYieldDoesNotCancelReplacement(t *testing.T) {
	c := &Checker{}
	old := &repairRun{}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	replacement := &repairRun{cancel: cancel}
	c.repairs.Store("suite", replacement)
	if c.repairGivesWay("suite", old) || ctx.Err() != nil {
		t.Fatal("stale probe cancelled replacement maintenance")
	}
}

func TestStaleWarningsAreRateLimited(t *testing.T) {
	c := &Checker{}
	if !c.shouldWarnStale(1) {
		t.Fatal("first stale suite must warn")
	}
	for range 20 {
		if c.shouldWarnStale(1) {
			t.Fatal("unchanged outage spammed WARN")
		}
	}
	if !c.shouldWarnStale(2) {
		t.Fatal("changed count should warn")
	}
	if c.shouldWarnStale(0) {
		t.Fatal("recovery is not a warning")
	}
	if !c.shouldWarnStale(1) {
		t.Fatal("new outage must warn")
	}
}

func TestPanicFailureRecordKeepsWatchdogAndLockIdentity(t *testing.T) {
	r := newRetryRig(t, 0)
	r.adopt()
	logs := adoptionLogs(r)
	r.adopter.progressInterval = 20 * time.Millisecond
	body := r.release("panic", 0)
	r.ver.panicOn(hashOf(body))
	r.up.set(body)
	held := make(chan func(), 1)
	r.checker.recordReadHook = func() {
		release, err := r.cache.HoldWriterForTest(t.Context())
		if err != nil {
			panic(err)
		}
		held <- release
	}
	r.checker.Check(t.Context(), "http", rigHost, rigSuite)
	var release func()
	select {
	case release = <-held:
	case <-time.After(3 * time.Second):
		t.Fatal("failure record not reached")
	}
	defer func() { release(); r.checker.WaitForAdoptions() }()
	waitWorkRecord(t, logs, "adoption_in_progress", func(rec map[string]any) bool {
		waits, _ := rec["waits"].(map[string]any)
		return rec["phase"] == "record_result" && waits["database_write"] == float64(1)
	})
	r.checker.Check(t.Context(), "http", rigHost, rigSuite)
	if records := r.events("freshness_check_busy"); len(records) != 1 || records[0]["reason"] != "adoption" {
		t.Fatalf("lost panic-path owner: %v", records)
	}
	release()
	r.checker.WaitForAdoptions()
	if _, ok := r.checker.work.Load(suiteKey("http", rigHost, rigSuite)); ok {
		t.Fatal("work entry leaked")
	}
	if g, h := r.checker.admission.usage(); g != 0 || h != 0 {
		t.Fatal("admission lease leaked")
	}
}

func TestMaintenanceProbeStampDoesNotOverwriteSnapshotOrPendingChange(t *testing.T) {
	r := newRetryRig(t, 0)
	r.adopt()
	row := r.row()
	firstSeen := r.clock.now().Unix() - 600
	row.InReleaseChangeSeenAt = &firstSeen
	if err := r.cache.UpdateSuiteFreshness(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	key := cache.SuiteKey{CanonicalScheme: "http", CanonicalHost: rigHost, SuitePath: rigSuite}
	now := r.clock.now().Unix() + 60
	if ok, err := r.cache.ConfirmSnapshotUnchanged(t.Context(), key, *row.CurrentSnapshotID+1, now); err != nil || ok {
		t.Fatalf("wrong snapshot updated: %v %v", ok, err)
	}
	if ok, err := r.cache.ConfirmSnapshotUnchanged(t.Context(), key, *row.CurrentSnapshotID, now); err != nil || ok {
		t.Fatalf("pending change incorrectly confirmed: %v %v", ok, err)
	}
	row.InReleaseChangeSeenAt = nil
	if err := r.cache.UpdateSuiteFreshness(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.cache.ConfirmSnapshotUnchanged(t.Context(), key, *row.CurrentSnapshotID, now); err != nil || !ok {
		t.Fatalf("current snapshot not stamped: %v %v", ok, err)
	}
	after := r.row()
	if *after.CurrentSnapshotID != *row.CurrentSnapshotID || after.InReleaseChangeSeenAt != nil || *after.LastSuccessAt != now {
		t.Fatalf("probe damaged state: %+v", after)
	}
	if ok, err := r.cache.ConfirmSnapshotUnchanged(t.Context(), key, *row.CurrentSnapshotID, now-30); err != nil || ok {
		t.Fatalf("older probe overwrote newer check: %v %v", ok, err)
	}
}

// What a write waited behind (2026-11-18). The cache's writer runs every
// write on one goroutine; these pin that an adoption's own log lines say
// what that goroutine was doing while the adoption's writes queued.

// While an adoption's write is queued, its progress line names what the
// writer is running, and for how long the adoption has waited.
func TestAdoptionInProgress_NamesWhatTheWriterIsRunning(t *testing.T) {
	r := newRetryRig(t, 0)
	r.adopt()
	logs := adoptionLogs(r)
	r.adopter.progressInterval = 20 * time.Millisecond
	release, err := r.cache.HoldWriterForTest(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.adopter.Run(ctx, SuiteRef{"http", rigHost, rigSuite}, r.release("next", 0), "", "") }()
	defer func() { release(); cancel(); <-done }()

	rec := waitWorkRecord(t, logs, "adoption_in_progress", func(rec map[string]any) bool { return rec["writer_running"] != nil })
	// The hold is a test's own write, which the vocabulary names "test".
	if rec["writer_running"] != "test" {
		t.Errorf("writer_running = %v, want test (the held write)", rec["writer_running"])
	}
	for _, field := range []string{"writer_waiting_seconds", "writer_running_seconds"} {
		if s, ok := rec[field].(float64); !ok || s <= 0 {
			t.Errorf("%s = %v, want a positive number of seconds", field, rec[field])
		}
	}
	if ahead, ok := rec["writer_ahead"].(map[string]any); !ok || len(ahead) != 0 {
		t.Errorf("writer_ahead = %v, want an empty object: the held write has not finished", rec["writer_ahead"])
	}
}

// An adoption whose first write waited behind another says so when it
// ends: for how long its writes were queued, and behind what. Its
// background_work_finished line says the same.
func TestAdoptionFinished_SaysWhatItsWritesWaitedBehind(t *testing.T) {
	r := newRetryRig(t, 0)
	r.adopt()
	logs := adoptionLogs(r)
	r.adopter.progressInterval = 20 * time.Millisecond
	release, err := r.cache.HoldWriterForTest(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	done := make(chan error, 1)
	go func() {
		done <- r.adopter.Run(t.Context(), SuiteRef{"http", rigHost, rigSuite}, r.release("next", 0), "", "")
	}()
	waitWorkRecord(t, logs, "adoption_in_progress", func(rec map[string]any) bool { return rec["writer_running"] != nil })
	release()
	if err := <-done; err != nil {
		t.Fatalf("adoption: %v", err)
	}

	for _, event := range []string{"adoption_finished", "background_work_finished"} {
		recs := logRecords(t, logs, event)
		if len(recs) != 1 {
			t.Fatalf("%s records = %v, want one", event, recs)
		}
		rec := recs[0]
		if s, ok := rec["writer_wait_seconds"].(float64); !ok || s <= 0 {
			t.Errorf("%s: writer_wait_seconds = %v, want a positive number of seconds", event, rec["writer_wait_seconds"])
		}
		ahead, _ := rec["writer_ahead"].(map[string]any)
		held, _ := ahead["test"].(map[string]any)
		if held["count"] != float64(1) {
			t.Errorf("%s: writer_ahead = %v, want the one held write (test) among it", event, rec["writer_ahead"])
		}
		if s, ok := held["seconds"].(float64); !ok || s <= 0 {
			t.Errorf("%s: writer_ahead.test.seconds = %v, want a positive number", event, held["seconds"])
		}
		// A finished record describes a wait that is over.
		for _, live := range []string{"writer_waiting_seconds", "writer_running", "writer_running_seconds"} {
			if _, has := rec[live]; has {
				t.Errorf("%s has %s, a field of a wait still in progress", event, live)
			}
		}
	}
}

// An adoption that waited for nothing still carries both fields, so that
// the record has one shape.
func TestAdoptionFinished_AlwaysCarriesTheWriterFields(t *testing.T) {
	r := newRetryRig(t, 0)
	logs := adoptionLogs(r)
	r.adopt()
	recs := logRecords(t, logs, "adoption_finished")
	if len(recs) != 1 {
		t.Fatalf("adoption_finished records = %v, want one", recs)
	}
	if _, ok := recs[0]["writer_wait_seconds"].(float64); !ok {
		t.Errorf("writer_wait_seconds = %v, want a number", recs[0]["writer_wait_seconds"])
	}
	if _, ok := recs[0]["writer_ahead"].(map[string]any); !ok {
		t.Errorf("writer_ahead = %v, want an object", recs[0]["writer_ahead"])
	}
}
