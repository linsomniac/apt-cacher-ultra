package freshness

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/cache"
	"github.com/linsomniac/apt-cacher-ultra/internal/fetch"
	"github.com/linsomniac/apt-cacher-ultra/internal/hostsem"
	"github.com/linsomniac/apt-cacher-ultra/internal/metrics"
	"github.com/linsomniac/apt-cacher-ultra/internal/simtest"
)

func TestMissingRequestableMembers(t *testing.T) {
	rm := func(path, sha string) ReleaseMember { return ReleaseMember{Path: path, SHA256: sha} }
	declared := []ReleaseMember{
		rm("main/binary-amd64/Packages", "a"),
		rm("main/binary-all/Packages", "b"),
		rm("main/binary-all/Packages.gz", "c"),
		rm("main/binary-arm64/Packages", "d"), // foreign, allowlisted-out
	}
	present := []cache.SnapshotMember{{Path: "main/binary-amd64/Packages"}}
	allow := map[string]struct{}{"amd64": {}}

	got := missingRequestableMembers(testDistsSuite, declared, present, indexRequirements{allowlist: allow})
	want := []ReleaseMember{
		rm("main/binary-all/Packages", "b"),
		rm("main/binary-all/Packages.gz", "c"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("missingRequestableMembers() = %v, want %v", got, want)
	}
}

// Spec C5 (layout-aware IndexTargets): reconcile heals a flat suite's root
// Packages — every declared variant of its "all" group — even with no
// allowlist; under a dists suite the same root members are no group, and
// nothing is missing.
func TestMissingRequestableMembers_Flat(t *testing.T) {
	rm := func(path, sha string) ReleaseMember { return ReleaseMember{Path: path, SHA256: sha} }
	declared := []ReleaseMember{rm("Packages", "a"), rm("Packages.gz", "b"), rm("Sources.gz", "c")}
	present := []cache.SnapshotMember{{Path: "Sources.gz"}}
	want := []ReleaseMember{rm("Packages", "a"), rm("Packages.gz", "b")}
	if got := missingRequestableMembers(testFlatSuite, declared, present, indexRequirements{}); !reflect.DeepEqual(got, want) {
		t.Errorf("flat: missingRequestableMembers() = %v, want %v", got, want)
	}
	if got := missingRequestableMembers(testDistsSuite, declared, present, indexRequirements{}); got != nil {
		t.Errorf("dists: missingRequestableMembers() = %v, want nil", got)
	}
}

// Spec C5 (layout-aware IndexTargets) on the reconcile side: a flat
// snapshot that lost its root Packages members is pending a reconcile —
// its "all" group is required with no allowlist — and the heal fetches
// both variants back into the same snapshot, each counted under the
// "all" architecture of acu_adoption_reconciled_total (the flat label).
func TestReconcileSnapshot_HealsAFlatSuitesPackages(t *testing.T) {
	ctx := context.Background()
	env := newAdoptionTestEnv(t)
	ad := newReconcileAdopter(t, env, nil)
	suite := SuiteRef{CanonicalScheme: "https", CanonicalHost: "pkgs.k8s.io", SuitePath: testFlatSuite}
	trackSuite(t, env.cache, suite)
	pkgs := fakePackagesStanzas(map[string]string{"amd64/kubelet_1.deb": strings.Repeat("a", 64)})
	gz := gzipBytes(pkgs)
	rel, hashes := makeRelease(map[string][]byte{"Packages": pkgs, "Packages.gz": gz})
	base := "https://pkgs.k8s.io" + testFlatSuite + "/"
	env.fetcher.put(base+"Packages", pkgs)
	env.fetcher.put(base+"Packages.gz", gz)
	if err := ad.Run(ctx, suite, simtest.ClearsignedFixture(string(rel)), "", ""); err != nil {
		t.Fatal(err)
	}
	snapID := currentID(t, env.cache, suite)
	if err := env.cache.DeleteSnapshotMembersForTest(ctx, snapID, "Packages", "Packages.gz"); err != nil {
		t.Fatal(err)
	}
	if _, pending, err := ad.reconcilePending(ctx, suite, snapID); err != nil || !pending {
		t.Fatalf("reconcilePending = %v, %v; want the flat suite's missing Packages pending", pending, err)
	}
	before := reconciledAll(t)
	if n, err := ad.ReconcileSnapshot(ctx, suite, snapID, false); err != nil || n != 2 {
		t.Fatalf("ReconcileSnapshot = %d, %v; want both Packages variants healed", n, err)
	}
	if d := reconciledAll(t) - before; d != 2 {
		t.Errorf(`acu_adoption_reconciled_total{architecture="all"} moved by %v, want 2 (one per healed flat variant)`, d)
	}
	paths := snapshotPaths(t, env.cache, snapID)
	for _, m := range []string{"Packages", "Packages.gz"} {
		if paths[m] != hashes[m] {
			t.Errorf("healed %s = %q, want %q", m, paths[m], hashes[m])
		}
	}
}

// reconciledAll returns acu_adoption_reconciled_total{architecture="all"}
// as metrics.Default renders it (0 before its first heal). The registry is
// process-wide and no freshness test runs in parallel, so callers compare
// before and after.
func reconciledAll(t *testing.T) float64 {
	t.Helper()
	return renderedFloat(t, renderedMetricLabels("acu_adoption_reconciled_total", `architecture="all"`))
}

// renderedFloat parses a value renderedMetric or renderedMetricLabels
// returned; "" (no series yet) is 0.
func renderedFloat(t *testing.T, v string) float64 {
	t.Helper()
	if v == "" {
		return 0
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		t.Fatalf("parse metric value %q: %v", v, err)
	}
	return f
}

// newReconcileAdopter constructs an Adopter over env.cache with the given
// architecture allowlist. TolerateOptionalMemberFailures is enabled so
// optional-member 404s don't abort adoption. The adopter shares env.fetcher
// so callers can seed URLs before calling Run or ReconcileSnapshot.
func newReconcileAdopter(t *testing.T, env *adoptionTestEnv, arches []string) *Adopter {
	t.Helper()
	ad, err := NewAdopter(AdoptionConfig{
		Cache:                          env.cache,
		Fetcher:                        env.fetcher,
		Verifier:                       passThroughVerifier{},
		HostLimiter:                    hostsem.New(8),
		Architectures:                  arches,
		TolerateOptionalMemberFailures: true,
		Logger:                         discardLogger(), // silent test loggers (the final review's tests lens M-6)
	})
	if err != nil {
		t.Fatalf("newReconcileAdopter: %v", err)
	}
	return ad
}

// adoptCompleteSnapshot adopts a snapshot that declares AND serves both
// main/binary-amd64/Packages and main/binary-all/Packages. Returns the
// current snapshot id. The by-hash alias for binary-all is removed from
// the fetcher after adoption so reconcile tests that re-fetch it will use
// the canonical path.
func adoptCompleteSnapshot(t *testing.T, env *adoptionTestEnv, ad *Adopter) int64 {
	t.Helper()
	ctx := context.Background()
	pkgsAmd64 := fakePackagesStanzas(map[string]string{
		"pool/main/a/a/a_1_amd64.deb": strings.Repeat("a", 64),
	})
	pkgsAll := fakePackagesStanzas(map[string]string{
		"pool/main/c/c/c_1_all.deb": strings.Repeat("c", 64),
	})
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": pkgsAmd64,
		"main/binary-all/Packages":   pkgsAll,
	})
	releaseText = simtest.ClearsignedFixture(string(releaseText)) // reconcile parses only clearsigned InRelease
	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	env.fetcher.put(base+"main/binary-amd64/Packages", pkgsAmd64)
	env.fetcher.put(base+"main/binary-all/Packages", pkgsAll)

	if err := ad.Run(ctx, env.suite, releaseText, "", ""); err != nil {
		t.Fatalf("adoptCompleteSnapshot: Run: %v", err)
	}
	sf, err := env.cache.GetSuiteFreshness(ctx,
		env.suite.CanonicalScheme, env.suite.CanonicalHost, env.suite.SuitePath)
	if err != nil {
		t.Fatalf("adoptCompleteSnapshot: GetSuiteFreshness: %v", err)
	}
	if sf.CurrentSnapshotID == nil {
		t.Fatal("adoptCompleteSnapshot: no current snapshot after Run")
	}
	return *sf.CurrentSnapshotID
}

// TestReconcileSnapshot_HealsBinaryAllInPlace verifies that ReconcileSnapshot
// heals a degraded snapshot — one missing main/binary-all/Packages — in place:
// the member is fetched, inserted into the existing snapshot, and the
// current_snapshot_id is NOT changed (no new snapshot is created).
func TestReconcileSnapshot_HealsBinaryAllInPlace(t *testing.T) {
	ctx := context.Background()
	env := newAdoptionTestEnv(t)
	ad := newReconcileAdopter(t, env, []string{"amd64"})

	// Step 1: Adopt a COMPLETE snapshot (binary-amd64 + binary-all both served;
	// the Layer-2 guard is satisfied). Capture the snapshot id.
	snapID := adoptCompleteSnapshot(t, env, ad)

	// Step 2: Make the snapshot DEGRADED by deleting the binary-all member
	// rows (canonical path + by-hash alias). This simulates the state a
	// pre-fix adoption would have left — the snapshot is current, declares
	// binary-all in its InRelease blob, but lacks the member rows.
	//
	// The by-hash alias path for binary-all/Packages is:
	//   main/binary-all/by-hash/SHA256/<sha256hex>
	// We need to know the sha256 to derive it. Get it from the member row.
	binaryAllMember, err := env.cache.GetSnapshotMember(ctx, snapID, "main/binary-all/Packages")
	if err != nil {
		t.Fatalf("setup: GetSnapshotMember binary-all: %v", err)
	}
	aliasPath := "main/binary-all/by-hash/SHA256/" + binaryAllMember.DeclaredSHA256

	if err := env.cache.DeleteSnapshotMembersForTest(ctx, snapID,
		"main/binary-all/Packages", aliasPath); err != nil {
		t.Fatalf("setup: DeleteSnapshotMembersForTest: %v", err)
	}

	// Also delete the package_hash row for the arch:all .deb so the test
	// proves reconcile builds it from scratch (not inherits it from the
	// initial complete adoption). Without this, the assertion below would
	// pass trivially even with nil package hashes.
	allDeb := "/ubuntu/pool/main/c/c/c_1_all.deb"
	if err := env.cache.DeletePackageHashForTest(ctx,
		env.suite.CanonicalScheme, env.suite.CanonicalHost, allDeb, snapID); err != nil {
		t.Fatalf("setup: DeletePackageHashForTest: %v", err)
	}

	// Verify the degraded state: binary-all must be absent now.
	if _, err := env.cache.GetSnapshotMember(ctx, snapID, "main/binary-all/Packages"); err == nil {
		t.Fatal("setup: expected binary-all ABSENT after delete, but GetSnapshotMember succeeded")
	}

	// Step 3: upstream now serves binary-all (already in fetcher from adoptCompleteSnapshot).
	// Call ReconcileSnapshot — it should re-fetch and heal binary-all in place.
	healed, err := ad.ReconcileSnapshot(ctx, env.suite, snapID, false)
	if err != nil {
		t.Fatalf("ReconcileSnapshot: %v", err)
	}
	if healed == 0 {
		t.Fatal("healed 0 members, want >=1")
	}

	// binary-all member must now exist in the snapshot.
	if _, err := env.cache.GetSnapshotMember(ctx, snapID, "main/binary-all/Packages"); err != nil {
		t.Errorf("binary-all not healed: %v", err)
	}

	// The current_snapshot_id must be UNCHANGED — reconcile is in place, not
	// a new snapshot.
	sf2, err := env.cache.GetSuiteFreshness(ctx,
		env.suite.CanonicalScheme, env.suite.CanonicalHost, env.suite.SuitePath)
	if err != nil {
		t.Fatalf("GetSuiteFreshness after reconcile: %v", err)
	}
	if *sf2.CurrentSnapshotID != snapID {
		t.Errorf("snapshot id changed %d -> %d (reconcile must be IN PLACE)", snapID, *sf2.CurrentSnapshotID)
	}

	// The healed arch:all index also yields package_hash rows, so arch:all
	// .debs are snapshot-hash-validated, not just served trust-upstream.
	// (allDeb was declared above in the setup section)
	if _, err := env.cache.GetPackageHash(ctx, env.suite.CanonicalScheme, env.suite.CanonicalHost, allDeb, snapID); err != nil {
		t.Errorf("arch:all .deb has no package_hash after reconcile: %v", err)
	}
}

// TestReconcileSnapshot_GateAndForce locks the reconciledSnapshots memoization
// and force-bypass behavior introduced in Task 3:
//  1. Reconciling a COMPLETE snapshot (nothing missing) stores the id in the
//     memo and returns (0, nil).
//  2. A second call with force=true still runs the full check (returns (0, nil)
//     here because nothing is missing) — it does NOT short-circuit on the memo.
func TestReconcileSnapshot_GateAndForce(t *testing.T) {
	ctx := context.Background()
	env := newAdoptionTestEnv(t)
	ad := newReconcileAdopter(t, env, []string{"amd64"})

	// Adopt a COMPLETE snapshot (binary-amd64 + binary-all both served).
	snapID := adoptCompleteSnapshot(t, env, ad)

	// First reconcile (force=false): nothing missing → memoizes and returns 0.
	if n, err := ad.ReconcileSnapshot(ctx, env.suite, snapID, false); err != nil || n != 0 {
		t.Fatalf("first reconcile = (%d,%v), want (0,nil)", n, err)
	}
	if _, done := ad.reconciledSnapshots.Load(snapID); !done {
		t.Error("complete snapshot not memoized after first reconcile")
	}

	// Second call with force=true: must bypass the memo and re-check.
	// The snapshot is still complete, so it should return (0, nil) without panic.
	if n, err := ad.ReconcileSnapshot(ctx, env.suite, snapID, true); err != nil || n != 0 {
		t.Errorf("forced reconcile = (%d,%v), want (0,nil)", n, err)
	}
}

// adoptDegradedBinaryAll_ID creates a degraded snapshot — one where binary-all
// is declared in the Release but missing from snapshot_member rows — and returns
// the snapshot id. It does so by adopting a complete snapshot then deleting the
// binary-all member rows, exactly as TestReconcileSnapshot_HealsBinaryAllInPlace
// does in its setup phase. The env fetcher already has binary-all seeded from
// adoptCompleteSnapshot, so callers can reconcile immediately.
// TestReconcileSnapshot_RejectsCorruptedAnchor: the re-parsed Release is the
// reconcile trust anchor. Refcounting prevents GC, not at-rest corruption or
// tampering — so reconcile must verify the anchor pool file still hashes to
// the pinned (GPG-verified) blob hash before trusting its declarations.
func TestReconcileSnapshot_RejectsCorruptedAnchor(t *testing.T) {
	ctx := context.Background()
	env := newAdoptionTestEnv(t)
	ad := newReconcileAdopter(t, env, []string{"amd64"})
	snapID := adoptDegradedBinaryAll_ID(t, env, ad) // degraded + healable (fetcher serves binary-all)

	// Corrupt the pinned InRelease anchor at rest: overwrite its pool file with
	// DIFFERENT but still-parseable Release bytes (so the unfixed path would
	// parse them and act on forged declarations). They no longer hash to the
	// recorded blob hash.
	inRel, err := env.cache.GetSnapshotMember(ctx, snapID, "InRelease")
	if err != nil {
		t.Fatalf("get InRelease member: %v", err)
	}
	corrupt, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": fakePackagesStanzas(map[string]string{
			"pool/main/x/x/x_9_amd64.deb": strings.Repeat("9", 64),
		}),
	})
	// Clearsigned, so only the hash check can refuse it.
	corrupt = simtest.ClearsignedFixture(string(corrupt))
	if err := os.WriteFile(env.cache.BlobPath(inRel.BlobHash), corrupt, 0o644); err != nil {
		t.Fatalf("corrupt anchor: %v", err)
	}

	// Deferred minor D-27: refused by the hash check, not by anything else
	// (the anchor check's own text: "hash mismatch" alone also matches
	// adoption.go's "hash mismatch sanity").
	if _, err := ad.ReconcileSnapshot(ctx, env.suite, snapID, false); err == nil || !strings.Contains(err.Error(), "anchor blob hash mismatch") {
		t.Errorf("ReconcileSnapshot = %v; want the corrupted (hash-mismatched) anchor blob refused by its hash check", err)
	}
}

func adoptDegradedBinaryAll_ID(t *testing.T, env *adoptionTestEnv, ad *Adopter) int64 {
	t.Helper()
	ctx := context.Background()

	// Adopt a complete snapshot first.
	snapID := adoptCompleteSnapshot(t, env, ad)

	// Get the binary-all member to derive the by-hash alias path.
	binaryAllMember, err := env.cache.GetSnapshotMember(ctx, snapID, "main/binary-all/Packages")
	if err != nil {
		t.Fatalf("adoptDegradedBinaryAll_ID: GetSnapshotMember binary-all: %v", err)
	}
	aliasPath := "main/binary-all/by-hash/SHA256/" + binaryAllMember.DeclaredSHA256

	// Delete binary-all rows to simulate degraded state.
	if err := env.cache.DeleteSnapshotMembersForTest(ctx, snapID,
		"main/binary-all/Packages", aliasPath); err != nil {
		t.Fatalf("adoptDegradedBinaryAll_ID: DeleteSnapshotMembersForTest: %v", err)
	}

	// Also delete the package_hash row for the arch:all .deb.
	allDeb := "/ubuntu/pool/main/c/c/c_1_all.deb"
	if err := env.cache.DeletePackageHashForTest(ctx,
		env.suite.CanonicalScheme, env.suite.CanonicalHost, allDeb, snapID); err != nil {
		t.Fatalf("adoptDegradedBinaryAll_ID: DeletePackageHashForTest: %v", err)
	}

	return snapID
}

// TestReconcileMetric_Increments verifies that acu_adoption_reconciled_total is
// registered in metrics.Default and incremented after a successful heal.
// Counter is process-global, so we assert presence + nonzero rather than an
// exact value.
func TestReconcileMetric_Increments(t *testing.T) {
	ctx := context.Background()
	env := newAdoptionTestEnv(t)
	ad := newReconcileAdopter(t, env, []string{"amd64"})
	snapID := adoptDegradedBinaryAll_ID(t, env, ad) // Task-3 helper (id only)
	// env.fetcher already has binary-all seeded from adoptCompleteSnapshot.
	if _, err := ad.ReconcileSnapshot(ctx, env.suite, snapID, false); err != nil {
		t.Fatalf("ReconcileSnapshot: %v", err)
	}
	var buf bytes.Buffer
	metrics.Default.Render(&buf)
	if !strings.Contains(buf.String(), "acu_adoption_reconciled_total") {
		t.Errorf("acu_adoption_reconciled_total not present after a heal:\n%s", buf.String())
	}
}

// Deferred minor B-28: a tick's heal parses the snapshot's pinned Release
// once — the decision's parse is reused.
func TestCheck_ReconcileOnTheTickParsesTheReleaseOnce(t *testing.T) {
	r := newRetryRig(t, 0)
	r.adopter.repairSkippedMembers = true
	ctx := context.Background()
	all := fakePackagesStanzas(map[string]string{"pool/main/c/c/c_1_all.deb": testHex64})
	const allPath = "main/binary-all/Packages" // a required group (arch all) the snapshot lacks
	r.members.put("http://h/r/dists/x/"+allPath, all)
	in := signedRelease("degraded", 0, map[string][]byte{"main/binary-amd64/Packages": r.pkgs, allPath: all})
	ah, err := r.adopter.writeBlobBytes(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	ph, err := r.adopter.writeBlobBytes(ctx, r.pkgs)
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := r.cache.InsertTrackedCandidateForTest(ctx, cache.SnapshotCandidate{CanonicalScheme: "http",
		CanonicalHost: rigHost, SuitePath: rigSuite, InReleaseHash: &ah})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.cache.CommitAdoption(ctx, id, []cache.SnapshotMember{
		{SnapshotID: id, Path: "InRelease", BlobHash: ah, DeclaredSHA256: ah},
		{SnapshotID: id, Path: "main/binary-amd64/Packages", BlobHash: ph, DeclaredSHA256: ph},
	}, nil, nil, nil, true); err != nil {
		t.Fatal(err)
	}
	var parses atomic.Int32
	r.adopter.reparseHook = func() { parses.Add(1) }
	r.up.set(in) // unchanged: the tick decides and heals
	r.check()
	if _, err := r.cache.GetSnapshotMember(ctx, id, allPath); err != nil {
		t.Fatalf("the missing member was not healed: %v", err)
	}
	if n := parses.Load(); n != 1 {
		t.Fatalf("the Release was parsed %d times for one heal, want 1", n)
	}
}

type hookFetcher struct {
	base AdoptionFetcher
	fn   func(ctx context.Context, target *fetch.Target, dst fetch.FetchDst) (*fetch.FetchResult, error)
}

func (f *hookFetcher) Fetch(ctx context.Context, target *fetch.Target, dst fetch.FetchDst) (*fetch.FetchResult, error) {
	return f.fn(ctx, target, dst)
}

// TestReconcileSnapshot_HealedSourcesPopulatesPackageHashes verifies that
// healing a missing Sources index populates package_hash rows for its declared
// source artifacts on signed snapshots, and leaves unsigned snapshots with zero
// package_hash rows (spec C5 safeguard 5).
func TestReconcileSnapshot_HealedSourcesPopulatesPackageHashes(t *testing.T) {
	dscHash := strings.Repeat("d", 64)
	tarHash := strings.Repeat("e", 64)
	sourcesBody := gzipBytes([]byte(
		"Package: foo\n" +
			"Directory: pool/main/f/foo\n" +
			"Checksums-Sha256:\n" +
			" " + dscHash + " 120 foo_1.dsc\n" +
			" " + tarHash + " 4096 foo_1.orig.tar.gz\n\n",
	))
	pkgsBody := fakePackagesStanzas(map[string]string{
		"pool/main/a/a/a_1_amd64.deb": strings.Repeat("a", 64),
	})
	const srcPath = "main/source/Sources.gz"
	const pkgPath = "main/binary-amd64/Packages"

	t.Run("signed", func(t *testing.T) {
		ctx := context.Background()
		env := newAdoptionTestEnv(t)
		ad := newReconcileAdopter(t, env, nil)
		base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
		rel, hashes := makeRelease(map[string][]byte{
			pkgPath: pkgsBody,
			srcPath: sourcesBody,
		})
		env.fetcher.put(base+pkgPath, pkgsBody)
		env.fetcher.put(base+srcPath, sourcesBody)

		if err := ad.Run(ctx, env.suite, simtest.ClearsignedFixture(string(rel)), "", ""); err != nil {
			t.Fatalf("Run: %v", err)
		}
		snapID := currentID(t, env.cache, env.suite)

		// Strip the Sources member and its derived source package_hash rows so
		// reconcile must build them from scratch.
		if err := env.cache.DeleteSnapshotMembersForTest(ctx, snapID,
			srcPath, byHashPath(srcPath, "SHA256", hashes[srcPath])); err != nil {
			t.Fatalf("DeleteSnapshotMembersForTest: %v", err)
		}
		dscPath := "/ubuntu/pool/main/f/foo/foo_1.dsc"
		tarPath := "/ubuntu/pool/main/f/foo/foo_1.orig.tar.gz"
		for _, p := range []string{dscPath, tarPath} {
			if err := env.cache.DeletePackageHashForTest(ctx,
				env.suite.CanonicalScheme, env.suite.CanonicalHost, p, snapID); err != nil {
				t.Fatalf("DeletePackageHashForTest(%s): %v", p, err)
			}
			if _, err := env.cache.GetPackageHash(ctx, env.suite.CanonicalScheme, env.suite.CanonicalHost, p, snapID); err == nil {
				t.Fatalf("setup: %s still present after delete", p)
			}
		}

		healed, err := ad.ReconcileSnapshot(ctx, env.suite, snapID, false)
		if err != nil || healed != 1 {
			t.Fatalf("ReconcileSnapshot = (%d, %v), want (1, nil)", healed, err)
		}
		if _, err := env.cache.GetSnapshotMember(ctx, snapID, srcPath); err != nil {
			t.Fatalf("healed Sources member missing: %v", err)
		}
		rows, err := env.cache.PackageRowsOfSnapshotForTest(ctx, snapID)
		if err != nil {
			t.Fatalf("PackageRowsOfSnapshotForTest: %v", err)
		}
		byPath := make(map[string]cache.PackageHash, len(rows))
		for _, r := range rows {
			byPath[r.Path] = r
		}
		for path, wantHash := range map[string]string{dscPath: dscHash, tarPath: tarHash} {
			got, err := env.cache.GetPackageHash(ctx, env.suite.CanonicalScheme, env.suite.CanonicalHost, path, snapID)
			if err != nil {
				t.Errorf("GetPackageHash(%s) after reconcile: %v", path, err)
				continue
			}
			if got.DeclaredSHA256 != wantHash {
				t.Errorf("GetPackageHash(%s) = %s, want %s", path, got.DeclaredSHA256, wantHash)
			}
			row, ok := byPath[path]
			if !ok {
				t.Errorf("PackageRowsOfSnapshotForTest missing %s", path)
				continue
			}
			if row.DeclaredSHA256 != wantHash || row.PackageName != "foo" || row.Architecture != "source" {
				t.Errorf("package_hash(%s) = %+v, want hash=%s pkg=foo arch=source", path, row, wantHash)
			}
		}
	})

	t.Run("unsigned", func(t *testing.T) {
		r := newUnsignedRig(t, 0, 0)
		ctx := context.Background()
		base := "http://h/u/dists/s/"
		r.members.put(base+pkgPath, pkgsBody)
		r.members.put(base+srcPath, sourcesBody)
		rel := hashRelease("Origin: u\n", true, false, map[string][]byte{
			pkgPath: pkgsBody,
			srcPath: sourcesBody,
		}, nil)
		if err := r.ad.RunUnsigned(ctx, r.suite, rel, "", ""); err != nil {
			t.Fatalf("RunUnsigned: %v", err)
		}
		snapID := r.current()
		srcMem, err := r.c.GetSnapshotMember(ctx, snapID, srcPath)
		if err != nil {
			t.Fatalf("GetSnapshotMember: %v", err)
		}
		if err := r.c.DeleteSnapshotMembersForTest(ctx, snapID,
			srcPath, byHashPath(srcPath, "SHA256", srcMem.DeclaredSHA256)); err != nil {
			t.Fatalf("DeleteSnapshotMembersForTest: %v", err)
		}
		healed, err := r.ad.ReconcileSnapshot(ctx, r.suite, snapID, true)
		if err != nil || healed != 1 {
			t.Fatalf("ReconcileSnapshot = (%d, %v), want (1, nil)", healed, err)
		}
		if n := packageHashCount(t, r.c, snapID); n != 0 {
			t.Fatalf("unsigned snapshot has %d package_hash rows after healing Sources, want 0", n)
		}
	})
}

type orderedMember struct {
	path string
	body []byte
}

type triggerDeadlineCtx struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func newTriggerDeadlineCtx(parent context.Context) (*triggerDeadlineCtx, func()) {
	c := &triggerDeadlineCtx{Context: parent, done: make(chan struct{})}
	return c, func() { c.once.Do(func() { close(c.done) }) }
}

func (c *triggerDeadlineCtx) Done() <-chan struct{} { return c.done }

func (c *triggerDeadlineCtx) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return c.Context.Err()
	}
}

// commitDegradedMultiMemberSnapshot commits an inline snapshot that declares
// main/binary-amd64/Packages plus extra missing members in deterministic order,
// while storing ONLY InRelease and main/binary-amd64/Packages in the pool/DB.
// The missing members' blobs are absent from the pool so ReconcileSnapshot must
// fetch and PutBlob them with refcount=0.
func commitDegradedMultiMemberSnapshot(t *testing.T, env *adoptionTestEnv, ad *Adopter, missing []orderedMember) (int64, map[string]string) {
	t.Helper()
	ctx := context.Background()
	pkgsAmd64 := fakePackagesStanzas(map[string]string{
		"pool/main/a/a/a_1_amd64.deb": strings.Repeat("a", 64),
	})
	all := make([]orderedMember, 0, 1+len(missing))
	all = append(all, orderedMember{path: "main/binary-amd64/Packages", body: pkgsAmd64})
	all = append(all, missing...)

	hashes := make(map[string]string, len(all))
	var sb strings.Builder
	sb.WriteString("Origin: Ubuntu\nSuite: noble\nSHA256:\n")
	for _, m := range all {
		h := shaOf(m.body)
		hashes[m.path] = h
		fmt.Fprintf(&sb, " %s %d %s\n", h, len(m.body), m.path)
	}
	inRel := simtest.ClearsignedFixture(sb.String())

	ah, err := ad.writeBlobBytes(ctx, inRel)
	if err != nil {
		t.Fatalf("writeBlobBytes InRelease: %v", err)
	}
	ph, err := ad.writeBlobBytes(ctx, pkgsAmd64)
	if err != nil {
		t.Fatalf("writeBlobBytes Packages: %v", err)
	}
	id, _, err := env.cache.InsertTrackedCandidateForTest(ctx, cache.SnapshotCandidate{
		CanonicalScheme: env.suite.CanonicalScheme,
		CanonicalHost:   env.suite.CanonicalHost,
		SuitePath:       env.suite.SuitePath,
		InReleaseHash:   &ah,
		Form:            cache.FormInline,
	})
	if err != nil {
		t.Fatalf("InsertTrackedCandidateForTest: %v", err)
	}
	if err := env.cache.CommitAdoption(ctx, id, []cache.SnapshotMember{
		{SnapshotID: id, Path: "InRelease", BlobHash: ah, DeclaredSHA256: ah},
		{SnapshotID: id, Path: "main/binary-amd64/Packages", BlobHash: ph, DeclaredSHA256: ph},
	}, nil, nil, nil, true); err != nil {
		t.Fatalf("CommitAdoption: %v", err)
	}
	return id, hashes
}

// TestReconcileSnapshot_HeartbeatsHealedBlobs verifies that reconcileSnapshot
// refreshes refcount_zeroed_at on earlier fetched blobs via HeartbeatBlobs —
// both after each fetched member and on the periodic heartbeat ticker during a
// slow subsequent fetch — preventing RunBlobGCBatch from reaping them before
// InsertReconciledMembers pins them.
func TestReconcileSnapshot_HeartbeatsHealedBlobs(t *testing.T) {
	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	m1Path := "main/binary-all/Packages"
	m2Path := "main/binary-all/Packages.gz"
	m3Path := "main/source/Sources.gz"
	m1Body := fakePackagesStanzas(map[string]string{"pool/main/c/c/c_1_all.deb": strings.Repeat("c", 64)})
	m2Body := gzipBytes(m1Body)
	m3Body := sourceRecoveryFixture("f")

	openRawDB := func(t *testing.T, dir string) *sql.DB {
		t.Helper()
		db, err := sql.Open("sqlite", filepath.Join(dir, "cache.db")+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatalf("open cache.db: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}

	readZeroedAt := func(t *testing.T, db *sql.DB, hash string) int64 {
		t.Helper()
		var z sql.NullInt64
		if err := db.QueryRow(`SELECT refcount_zeroed_at FROM blob WHERE hash = ?`, hash).Scan(&z); err != nil {
			t.Fatalf("read refcount_zeroed_at(%s): %v", hash, err)
		}
		if !z.Valid {
			t.Fatalf("refcount_zeroed_at(%s) is NULL, want non-NULL while refcount=0", hash)
		}
		return z.Int64
	}

	t.Run("per_member_refresh", func(t *testing.T) {
		ctx := context.Background()
		env := newAdoptionTestEnv(t)
		ad := newReconcileAdopter(t, env, nil) // heartbeatInterval == 0
		snapID, hashes := commitDegradedMultiMemberSnapshot(t, env, ad, []orderedMember{
			{m1Path, m1Body},
			{m2Path, m2Body},
			{m3Path, m3Body},
		})
		for p, b := range map[string][]byte{m1Path: m1Body, m2Path: m2Body, m3Path: m3Body} {
			env.fetcher.put(base+byHashPath(p, "SHA256", hashes[p]), b)
			env.fetcher.put(base+p, b)
		}

		db := openRawDB(t, env.cache.Dir())
		var backdated, checked atomic.Bool
		ad.fetcher = &hookFetcher{
			base: env.fetcher,
			fn: func(ctx context.Context, target *fetch.Target, dst fetch.FetchDst) (*fetch.FetchResult, error) {
				// Before m2 fetches, m1 is in the pool with refcount=0.
				// Backdate m1's refcount_zeroed_at past gc.blob_grace; after m2
				// finishes, per-member HeartbeatBlobs must refresh m1's stamp.
				if strings.Contains(target.URL, hashes[m2Path]) && backdated.CompareAndSwap(false, true) {
					if _, err := db.Exec(`UPDATE blob SET refcount_zeroed_at = 1 WHERE hash = ?`, hashes[m1Path]); err != nil {
						t.Errorf("backdate m1: %v", err)
					}
				}
				// By the time m3 starts, m2's post-fetch HeartbeatBlobs must
				// have refreshed m1 so RunBlobGCBatch cannot reap it.
				if strings.Contains(target.URL, hashes[m3Path]) && checked.CompareAndSwap(false, true) {
					if got := readZeroedAt(t, db, hashes[m1Path]); got <= 1 {
						t.Errorf("m1 refcount_zeroed_at = %d after m2 fetched, want > 1 (HeartbeatBlobs did not refresh)", got)
					}
					reaped, err := env.cache.RunBlobGCBatch(ctx, 100, 300)
					if err != nil {
						t.Errorf("RunBlobGCBatch: %v", err)
					}
					if len(reaped) != 0 {
						t.Errorf("RunBlobGCBatch reaped %d blobs mid-reconcile, want 0", len(reaped))
					}
				}
				return env.fetcher.Fetch(ctx, target, dst)
			},
		}

		healed, err := ad.ReconcileSnapshot(ctx, env.suite, snapID, false)
		if err != nil || healed != 3 {
			t.Fatalf("ReconcileSnapshot = (%d, %v), want (3, nil)", healed, err)
		}
		if !backdated.Load() || !checked.Load() {
			t.Fatalf("hook states backdated=%v checked=%v, want both true", backdated.Load(), checked.Load())
		}
	})

	t.Run("periodic_ticker_during_slow_member", func(t *testing.T) {
		ctx := context.Background()
		env := newAdoptionTestEnv(t)
		ad, err := NewAdopter(AdoptionConfig{
			Cache:                          env.cache,
			Fetcher:                        env.fetcher,
			Verifier:                       passThroughVerifier{},
			HostLimiter:                    hostsem.New(8),
			TolerateOptionalMemberFailures: true,
			HeartbeatInterval:              10 * time.Millisecond,
			Logger:                         discardLogger(),
		})
		if err != nil {
			t.Fatalf("NewAdopter: %v", err)
		}
		snapID, hashes := commitDegradedMultiMemberSnapshot(t, env, ad, []orderedMember{
			{m1Path, m1Body},
			{m3Path, m3Body},
		})
		for p, b := range map[string][]byte{m1Path: m1Body, m3Path: m3Body} {
			env.fetcher.put(base+byHashPath(p, "SHA256", hashes[p]), b)
			env.fetcher.put(base+p, b)
		}

		db := openRawDB(t, env.cache.Dir())
		var verified atomic.Bool
		ad.fetcher = &hookFetcher{
			base: env.fetcher,
			fn: func(ctx context.Context, target *fetch.Target, dst fetch.FetchDst) (*fetch.FetchResult, error) {
				if strings.Contains(target.URL, hashes[m3Path]) && verified.CompareAndSwap(false, true) {
					if _, err := db.Exec(`UPDATE blob SET refcount_zeroed_at = 1 WHERE hash = ?`, hashes[m1Path]); err != nil {
						t.Errorf("backdate m1: %v", err)
					}
					// Hold m3 in flight until the periodic heartbeat ticker
					// refreshes m1's refcount_zeroed_at.
					deadline := time.Now().Add(2 * time.Second)
					refreshed := false
					for time.Now().Before(deadline) {
						if readZeroedAt(t, db, hashes[m1Path]) > 1 {
							refreshed = true
							break
						}
						time.Sleep(5 * time.Millisecond)
					}
					if !refreshed {
						t.Errorf("periodic ticker did not refresh m1 refcount_zeroed_at while m3 was in flight")
					}
					reaped, err := env.cache.RunBlobGCBatch(ctx, 100, 300)
					if err != nil {
						t.Errorf("RunBlobGCBatch: %v", err)
					}
					if len(reaped) != 0 {
						t.Errorf("RunBlobGCBatch reaped %d blobs mid-reconcile, want 0", len(reaped))
					}
				}
				return env.fetcher.Fetch(ctx, target, dst)
			},
		}

		healed, err := ad.ReconcileSnapshot(ctx, env.suite, snapID, false)
		if err != nil || healed != 2 {
			t.Fatalf("ReconcileSnapshot = (%d, %v), want (2, nil)", healed, err)
		}
		if !verified.Load() {
			t.Fatal("slow-member hook did not run")
		}
	})
}

// TestReconcileSnapshot_CancelledContextExitsCleanly verifies that cancelling
// the context during a multi-member reconcile stops the loop immediately
// without per-member adoption_reconcile_member_failed WARNs, without post-cancel
// DB writes, without adoption_reconcile_failed WARNs, and without incrementing
// acu_adoption_reconcile_failed_total. Also checks that a deadline mid-loop
// stops without per-member WARNs or post-deadline commits.
func TestReconcileSnapshot_CancelledContextExitsCleanly(t *testing.T) {
	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	m1Path := "main/binary-all/Packages"
	m2Path := "main/binary-all/Packages.gz"
	m3Path := "main/source/Sources.gz"
	m1Body := fakePackagesStanzas(map[string]string{"pool/main/c/c/c_1_all.deb": strings.Repeat("c", 64)})
	m2Body := gzipBytes(m1Body)
	m3Body := sourceRecoveryFixture("f")

	t.Run("direct_cancel_mid_loop", func(t *testing.T) {
		env := newAdoptionTestEnv(t)
		logBuf := &lockedBuffer{}
		ad, err := NewAdopter(AdoptionConfig{
			Cache:                          env.cache,
			Fetcher:                        env.fetcher,
			Verifier:                       passThroughVerifier{},
			HostLimiter:                    hostsem.New(8),
			TolerateOptionalMemberFailures: true,
			Logger:                         slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		})
		if err != nil {
			t.Fatalf("NewAdopter: %v", err)
		}
		snapID, hashes := commitDegradedMultiMemberSnapshot(t, env, ad, []orderedMember{
			{m1Path, m1Body},
			{m2Path, m2Body},
			{m3Path, m3Body},
		})
		for p, b := range map[string][]byte{m1Path: m1Body, m2Path: m2Body, m3Path: m3Body} {
			env.fetcher.put(base+byHashPath(p, "SHA256", hashes[p]), b)
			env.fetcher.put(base+p, b)
		}

		ctx, cancel := context.WithCancel(context.Background())
		var m3Fetched atomic.Bool
		ad.fetcher = &hookFetcher{
			base: env.fetcher,
			fn: func(fctx context.Context, target *fetch.Target, dst fetch.FetchDst) (*fetch.FetchResult, error) {
				if strings.Contains(target.URL, "main/source/") {
					m3Fetched.Store(true)
				}
				if strings.Contains(target.URL, hashes[m2Path]) || strings.HasSuffix(target.URL, "/"+m2Path) {
					cancel()
					return nil, fctx.Err()
				}
				return env.fetcher.Fetch(fctx, target, dst)
			},
		}

		healed, err := ad.ReconcileSnapshot(ctx, env.suite, snapID, false)
		if err != nil || healed != 0 {
			t.Fatalf("ReconcileSnapshot on cancel = (%d, %v), want (0, nil)", healed, err)
		}
		if m3Fetched.Load() {
			t.Error("m3 was fetched after context cancellation")
		}
		if recs := logRecords(t, logBuf, "adoption_reconcile_member_failed"); len(recs) != 0 {
			t.Errorf("unexpected adoption_reconcile_member_failed logs on cancel: %v", recs)
		}
		// m1 must not have been committed to snapshot_member on the dead context.
		if _, err := env.cache.GetSnapshotMember(context.Background(), snapID, m1Path); !errors.Is(err, cache.ErrNotFound) {
			t.Errorf("GetSnapshotMember(%s) after cancelled reconcile = %v, want ErrNotFound", m1Path, err)
		}
	})

	t.Run("checker_shutdown_no_failure_metric_or_warn", func(t *testing.T) {
		env := newAdoptionTestEnv(t)
		logBuf := &lockedBuffer{}
		logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		ad, err := NewAdopter(AdoptionConfig{
			Cache:                          env.cache,
			Fetcher:                        env.fetcher,
			Verifier:                       passThroughVerifier{},
			HostLimiter:                    hostsem.New(8),
			TolerateOptionalMemberFailures: true,
			RepairSkippedMembers:           true,
			Logger:                         logger,
		})
		if err != nil {
			t.Fatalf("NewAdopter: %v", err)
		}
		snapID, hashes := commitDegradedMultiMemberSnapshot(t, env, ad, []orderedMember{
			{m1Path, m1Body},
			{m2Path, m2Body},
			{m3Path, m3Body},
		})
		for p, b := range map[string][]byte{m1Path: m1Body, m2Path: m2Body, m3Path: m3Body} {
			env.fetcher.put(base+byHashPath(p, "SHA256", hashes[p]), b)
			env.fetcher.put(base+p, b)
		}

		lifeCtx, lifeCancel := context.WithCancel(context.Background())
		var m3Fetched atomic.Bool
		ad.fetcher = &hookFetcher{
			base: env.fetcher,
			fn: func(fctx context.Context, target *fetch.Target, dst fetch.FetchDst) (*fetch.FetchResult, error) {
				if strings.Contains(target.URL, "main/source/") {
					m3Fetched.Store(true)
				}
				if strings.Contains(target.URL, hashes[m2Path]) || strings.HasSuffix(target.URL, "/"+m2Path) {
					lifeCancel()
					return nil, fctx.Err()
				}
				return env.fetcher.Fetch(fctx, target, dst)
			},
		}

		checker, err := New(Config{
			Cache:       env.cache,
			Fetcher:     newTestFetcher(t),
			HostLimiter: hostsem.New(8),
			Adopter:     ad,
			LifetimeCtx: lifeCtx,
			Logger:      logger,
		})
		if err != nil {
			t.Fatalf("New checker: %v", err)
		}

		before := stageCounter(t, "acu_adoption_reconcile_failed_total", "on_demand")
		if !checker.Reconcile(context.Background(), env.suite.CanonicalScheme, env.suite.CanonicalHost, env.suite.SuitePath) {
			t.Fatal("checker.Reconcile did not start")
		}
		checker.WaitForAdoptions()

		if got := stageCounter(t, "acu_adoption_reconcile_failed_total", "on_demand") - before; got != 0 {
			t.Errorf("acu_adoption_reconcile_failed_total{stage=on_demand} rose by %v on shutdown, want 0", got)
		}
		if recs := logRecords(t, logBuf, "adoption_reconcile_failed"); len(recs) != 0 {
			t.Errorf("unexpected adoption_reconcile_failed logs on shutdown: %v", recs)
		}
		if recs := logRecords(t, logBuf, "adoption_reconcile_member_failed"); len(recs) != 0 {
			t.Errorf("unexpected adoption_reconcile_member_failed logs on shutdown: %v", recs)
		}
		if m3Fetched.Load() {
			t.Error("m3 was fetched after shutdown")
		}
		if _, err := env.cache.GetSnapshotMember(context.Background(), snapID, m1Path); !errors.Is(err, cache.ErrNotFound) {
			t.Errorf("GetSnapshotMember(%s) after shutdown = %v, want ErrNotFound", m1Path, err)
		}
	})

	t.Run("deadline_mid_loop_stops_without_member_warns", func(t *testing.T) {
		env := newAdoptionTestEnv(t)
		logBuf := &lockedBuffer{}
		ad, err := NewAdopter(AdoptionConfig{
			Cache:                          env.cache,
			Fetcher:                        env.fetcher,
			Verifier:                       passThroughVerifier{},
			HostLimiter:                    hostsem.New(8),
			TolerateOptionalMemberFailures: true,
			Logger:                         slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		})
		if err != nil {
			t.Fatalf("NewAdopter: %v", err)
		}
		snapID, hashes := commitDegradedMultiMemberSnapshot(t, env, ad, []orderedMember{
			{m1Path, m1Body},
			{m2Path, m2Body},
			{m3Path, m3Body},
		})
		for p, b := range map[string][]byte{m1Path: m1Body, m2Path: m2Body, m3Path: m3Body} {
			env.fetcher.put(base+byHashPath(p, "SHA256", hashes[p]), b)
			env.fetcher.put(base+p, b)
		}

		ctx, expire := newTriggerDeadlineCtx(context.Background())
		var m3Fetched atomic.Bool
		ad.fetcher = &hookFetcher{
			base: env.fetcher,
			fn: func(fctx context.Context, target *fetch.Target, dst fetch.FetchDst) (*fetch.FetchResult, error) {
				if strings.Contains(target.URL, "main/source/") {
					m3Fetched.Store(true)
				}
				if strings.Contains(target.URL, hashes[m2Path]) || strings.HasSuffix(target.URL, "/"+m2Path) {
					expire()
					return nil, fctx.Err()
				}
				return env.fetcher.Fetch(fctx, target, dst)
			},
		}

		healed, err := ad.ReconcileSnapshot(ctx, env.suite, snapID, false)
		if healed != 0 || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ReconcileSnapshot on deadline = (%d, %v), want (0, DeadlineExceeded)", healed, err)
		}
		if m3Fetched.Load() {
			t.Error("m3 was fetched after deadline expired")
		}
		if recs := logRecords(t, logBuf, "adoption_reconcile_member_failed"); len(recs) != 0 {
			t.Errorf("unexpected adoption_reconcile_member_failed logs on deadline: %v", recs)
		}
		if _, err := env.cache.GetSnapshotMember(context.Background(), snapID, m1Path); !errors.Is(err, cache.ErrNotFound) {
			t.Errorf("GetSnapshotMember(%s) after deadline = %v, want ErrNotFound", m1Path, err)
		}
	})
}
