package cache

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
)

type queryPlanNode struct {
	id     int
	parent int
	detail string
}

func explainQueryPlanTree(t *testing.T, c *Cache, q string, args ...any) []queryPlanNode {
	t.Helper()
	rows, err := c.db.Query(`EXPLAIN QUERY PLAN `+q, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v\nquery:\n%s", err, q)
	}
	defer func() { _ = rows.Close() }()
	var nodes []queryPlanNode
	for rows.Next() {
		var n queryPlanNode
		var notUsed int
		if err := rows.Scan(&n.id, &n.parent, &notUsed, &n.detail); err != nil {
			t.Fatalf("scan EXPLAIN QUERY PLAN: %v", err)
		}
		nodes = append(nodes, n)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iter EXPLAIN QUERY PLAN: %v", err)
	}
	return nodes
}

func formatQueryPlanTree(nodes []queryPlanNode) string {
	lines := make([]string, len(nodes))
	for i, n := range nodes {
		lines[i] = fmt.Sprintf("id=%d parent=%d %s", n.id, n.parent, n.detail)
	}
	return strings.Join(lines, "\n")
}

// assertSuiteSnapshotUncorrelated verifies that the WHERE clause's
// suite_snapshot anchor check executes inside an uncorrelated LIST SUBQUERY
// (materialized once per statement, three UNION ALL arms) rather than inside
// a CORRELATED subquery executed per candidate blob, and that url_path and
// snapshot_member probes still use their blob_hash indexes.
//
// For DELETE statements with PRAGMA foreign_keys = ON, SQLite also emits
// top-level (parent=0) FK-verification scans against suite_snapshot's three
// FK columns; allowTopLevelFKScan permits those parent=0 nodes while still
// forbidding any CORRELATED suite_snapshot subquery and requiring the three
// LIST SUBQUERY arms for the WHERE predicate.
func assertSuiteSnapshotUncorrelated(t *testing.T, name string, nodes []queryPlanNode, allowTopLevelFKScan bool) {
	t.Helper()
	byID := make(map[int]queryPlanNode, len(nodes))
	for _, n := range nodes {
		byID[n.id] = n
	}

	hasAncestor := func(n queryPlanNode, substr string) bool {
		for cur, ok := byID[n.parent]; ok; cur, ok = byID[cur.parent] {
			if strings.Contains(cur.detail, substr) {
				return true
			}
			if cur.parent == 0 {
				break
			}
		}
		return false
	}

	var sawSuiteSnapshotInListSubquery int
	var sawURLPathIndex, sawSnapshotMemberIndex bool
	for _, n := range nodes {
		if strings.Contains(n.detail, "suite_snapshot") {
			if hasAncestor(n, "CORRELATED") {
				t.Errorf("%s: suite_snapshot is scanned inside a CORRELATED subquery:\n%s",
					name, formatQueryPlanTree(nodes))
			}
			switch {
			case hasAncestor(n, "LIST SUBQUERY"):
				sawSuiteSnapshotInListSubquery++
			case allowTopLevelFKScan && n.parent == 0:
				// Expected PRAGMA foreign_keys=ON child FK check on DELETE.
			default:
				t.Errorf("%s: unexpected suite_snapshot plan node outside LIST SUBQUERY:\n%s",
					name, formatQueryPlanTree(nodes))
			}
		}
		if strings.Contains(n.detail, "USING COVERING INDEX idx_url_path_blob") ||
			strings.Contains(n.detail, "USING INDEX idx_url_path_blob") {
			sawURLPathIndex = true
		}
		if strings.Contains(n.detail, "USING COVERING INDEX idx_snapshot_member_blob") ||
			strings.Contains(n.detail, "USING INDEX idx_snapshot_member_blob") {
			sawSnapshotMemberIndex = true
		}
	}
	if sawSuiteSnapshotInListSubquery != 3 {
		t.Errorf("%s: expected 3 suite_snapshot arms under uncorrelated LIST SUBQUERY, got %d:\n%s",
			name, sawSuiteSnapshotInListSubquery, formatQueryPlanTree(nodes))
	}
	if !sawURLPathIndex {
		t.Errorf("%s: url_path reachability check did not use idx_url_path_blob:\n%s",
			name, formatQueryPlanTree(nodes))
	}
	if !sawSnapshotMemberIndex {
		t.Errorf("%s: snapshot_member reachability check did not use idx_snapshot_member_blob:\n%s",
			name, formatQueryPlanTree(nodes))
	}
}

func TestBlobReapQueries_AvoidCorrelatedSuiteSnapshotScan(t *testing.T) {
	c := openCache(t)

	h1 := hashOf('a')
	h2 := hashOf('b')
	h3 := hashOf('c')

	cases := []struct {
		name                string
		query               string
		args                []any
		wantIndex           string
		allowTopLevelFKScan bool
	}{
		{
			name:      "GetCacheStats actually_reapable",
			query:     actuallyReapableBlobsSQL,
			wantIndex: "idx_blob_gc",
		},
		{
			name:      "RunBlobGCBatch select",
			query:     blobGCSelectSQL,
			args:      []any{int64(1000), 100},
			wantIndex: "idx_blob_gc",
		},
		{
			name:                "RunBlobGCBatch delete n=1",
			query:               blobGCDeleteSQL(1),
			args:                []any{h1, int64(1000)},
			wantIndex:           "sqlite_autoindex_blob_1",
			allowTopLevelFKScan: true,
		},
		{
			name:                "RunBlobGCBatch delete n=3",
			query:               blobGCDeleteSQL(3),
			args:                []any{h1, h2, h3, int64(1000)},
			wantIndex:           "sqlite_autoindex_blob_1",
			allowTopLevelFKScan: true,
		},
	}

	checkAll := func(t *testing.T, c *Cache) {
		t.Helper()
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				nodes := explainQueryPlanTree(t, c, tc.query, tc.args...)
				assertSuiteSnapshotUncorrelated(t, tc.name, nodes, tc.allowTopLevelFKScan)

				plan := formatQueryPlanTree(nodes)
				if !strings.Contains(plan, tc.wantIndex) {
					t.Errorf("%s: expected outer query to use %s:\n%s", tc.name, tc.wantIndex, plan)
				}
			})
		}
	}

	t.Run("empty db", func(t *testing.T) {
		checkAll(t, c)
	})

	t.Run("populated and analyzed db", func(t *testing.T) {
		tx, err := c.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		// Seed a realistic mix: mostly live (refcount=1) blobs plus a smaller
		// zero-refcount backlog so idx_blob_gc remains selective after ANALYZE.
		for i := 0; i < 200; i++ {
			h := fmt.Sprintf("%064x", i+1)
			if _, err := tx.Exec(
				`INSERT INTO blob(hash, size, created_at, refcount, refcount_zeroed_at) VALUES (?, 10, 1, 1, NULL)`,
				h,
			); err != nil {
				t.Fatal(err)
			}
		}
		for i := 200; i < 250; i++ {
			h := fmt.Sprintf("%064x", i+1)
			if _, err := tx.Exec(
				`INSERT INTO blob(hash, size, created_at, refcount, refcount_zeroed_at) VALUES (?, 10, 1, 0, ?)`,
				h, int64(i+1),
			); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < 10; i++ {
			h := fmt.Sprintf("%064x", i+1)
			if _, err := tx.Exec(`
INSERT INTO suite_snapshot
  (canonical_scheme, canonical_host, suite_path, inrelease_hash, anchor_form, created_at, heartbeat_at)
VALUES ('http', 'plan.example', ?, ?, 'inline', 1, 1)`, fmt.Sprintf("/dists/inline-%d", i), h); err != nil {
				t.Fatal(err)
			}
		}
		for i := 10; i < 20; i++ {
			rh := fmt.Sprintf("%064x", i+1)
			gh := fmt.Sprintf("%064x", i+101)
			if _, err := tx.Exec(`
INSERT INTO suite_snapshot
  (canonical_scheme, canonical_host, suite_path, release_hash, release_gpg_hash, anchor_form, created_at, heartbeat_at)
VALUES ('http', 'plan.example', ?, ?, ?, 'detached', 1, 1)`, fmt.Sprintf("/dists/detached-%d", i), rh, gh); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := tx.Exec(`ANALYZE`); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		checkAll(t, c)
	})
}

// TestGetCacheStatsAndBlobGC_AnchorProtectionAndNullSafeNotIn verifies that:
//   - inline (inrelease_hash), unsigned (inrelease_hash), and detached
//     (release_hash + release_gpg_hash) suite_snapshot anchors are excluded
//     from GetCacheStats().ActuallyReapableBlobs and protected from
//     RunBlobGCBatch even when blob.refcount <= 0 and past grace;
//   - NULL anchor columns in suite_snapshot (every row has either
//     inrelease_hash NULL or release_hash/release_gpg_hash NULL) do NOT
//     poison the NOT IN predicate under SQL three-valued logic, so genuinely
//     reapable blobs are still counted and reaped.
func TestGetCacheStatsAndBlobGC_AnchorProtectionAndNullSafeNotIn(t *testing.T) {
	t.Run("empty suite_snapshot", func(t *testing.T) {
		c, grace := gcReapTestEnv(t)
		ctx := context.Background()
		defer stubNow(t, 10_000)()

		reap1 := seedBlob(t, c, "empty-ss-reap-1")
		reap2 := seedBlob(t, c, "empty-ss-reap-2")
		forceBlobState(t, c, reap1, 0, sql.NullInt64{Int64: 10_000 - grace - 10, Valid: true})
		forceBlobState(t, c, reap2, 0, sql.NullInt64{Int64: 10_000 - grace - 5, Valid: true})

		stats, err := c.GetCacheStats(ctx)
		if err != nil {
			t.Fatalf("GetCacheStats: %v", err)
		}
		if stats.ZeroRefcountBacklog != 2 || stats.ActuallyReapableBlobs != 2 {
			t.Fatalf("stats = %+v, want ZeroRefcountBacklog=2 ActuallyReapableBlobs=2", stats)
		}

		reaped, err := c.RunBlobGCBatch(ctx, 100, grace)
		if err != nil {
			t.Fatalf("RunBlobGCBatch: %v", err)
		}
		var got []string
		for _, r := range reaped {
			got = append(got, r.Hash)
		}
		want := []string{reap1, reap2}
		if !slices.Equal(got, want) {
			t.Fatalf("reaped = %v, want %v", got, want)
		}
	})

	t.Run("mixed inline unsigned detached snapshots with NULL anchor columns", func(t *testing.T) {
		c, grace := gcReapTestEnv(t)
		ctx := context.Background()
		defer stubNow(t, 10_000)()

		pastGrace := sql.NullInt64{Int64: 10_000 - grace - 10, Valid: true}

		// 1. Inline snapshot: inrelease_hash set, release_hash & release_gpg_hash NULL.
		inlineAnchor := seedBlob(t, c, "inline-anchor")
		if _, _, err := c.InsertTrackedCandidateForTest(ctx, SnapshotCandidate{
			CanonicalScheme: "http",
			CanonicalHost:   "inline.example",
			SuitePath:       "/dists/stable",
			InReleaseHash:   &inlineAnchor,
		}); err != nil {
			t.Fatal(err)
		}
		forceBlobState(t, c, inlineAnchor, 0, pastGrace)

		// 2. Unsigned snapshot: inrelease_hash set (anchor_form='unsigned'),
		// release_hash & release_gpg_hash NULL.
		unsignedAnchor := seedBlob(t, c, "unsigned-anchor")
		if _, _, err := c.InsertTrackedCandidateForTest(ctx, SnapshotCandidate{
			CanonicalScheme: "http",
			CanonicalHost:   "unsigned.example",
			SuitePath:       "/flat",
			InReleaseHash:   &unsignedAnchor,
			Form:            FormUnsigned,
		}); err != nil {
			t.Fatal(err)
		}
		forceBlobState(t, c, unsignedAnchor, 0, pastGrace)

		// 3. Detached snapshot: inrelease_hash NULL, release_hash & release_gpg_hash set.
		detachedRel := seedBlob(t, c, "detached-release")
		detachedGPG := seedBlob(t, c, "detached-release-gpg")
		if _, _, err := c.InsertTrackedCandidateForTest(ctx, SnapshotCandidate{
			CanonicalScheme: "http",
			CanonicalHost:   "detached.example",
			SuitePath:       "/dists/oldstable",
			ReleaseHash:     &detachedRel,
			ReleaseGPGHash:  &detachedGPG,
		}); err != nil {
			t.Fatal(err)
		}
		forceBlobState(t, c, detachedRel, 0, pastGrace)
		forceBlobState(t, c, detachedGPG, 0, pastGrace)

		// 4. url_path-referenced blob at refcount=0.
		urlBlob := seedBlob(t, c, "url-path-protected")
		if err := c.PutURLPath(ctx, URLPath{
			CanonicalScheme: "http",
			CanonicalHost:   "u.example",
			Path:            "/pool/a.deb",
			BlobHash:        &urlBlob,
			UpstreamURL:     "http://u.example/pool/a.deb",
		}); err != nil {
			t.Fatal(err)
		}
		forceBlobState(t, c, urlBlob, 0, pastGrace)

		// 5. snapshot_member-referenced blob at refcount=0.
		memberAnchor := seedBlob(t, c, "member-anchor")
		memberBlob := seedBlob(t, c, "member-protected")
		snapID, _, err := c.InsertTrackedCandidateForTest(ctx, SnapshotCandidate{
			CanonicalScheme: "http",
			CanonicalHost:   "member.example",
			SuitePath:       "/dists/testing",
			InReleaseHash:   &memberAnchor,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.CommitAdoption(ctx, snapID, []SnapshotMember{
			{SnapshotID: snapID, Path: "InRelease", BlobHash: memberAnchor, DeclaredSHA256: memberAnchor},
			{SnapshotID: snapID, Path: "main/binary-amd64/Packages", BlobHash: memberBlob, DeclaredSHA256: memberBlob},
		}, nil, nil, nil, false); err != nil {
			t.Fatal(err)
		}
		forceBlobState(t, c, memberBlob, 0, pastGrace)

		// 6. Control blobs that must never be counted or reaped:
		// positive refcount, and refcount=0 with NULL refcount_zeroed_at.
		liveBlob := seedBlob(t, c, "live-refcount-1")
		forceBlobState(t, c, liveBlob, 1, sql.NullInt64{Valid: false})
		nullZeroedBlob := seedBlob(t, c, "null-zeroed-at")
		forceBlobState(t, c, nullZeroedBlob, 0, sql.NullInt64{Valid: false})

		// 7. Unreferenced blob still inside grace: GetCacheStats counts it
		// (no grace cutoff), while RunBlobGCBatch leaves it alone.
		insideGraceBlob := seedBlob(t, c, "inside-grace")
		forceBlobState(t, c, insideGraceBlob, 0, sql.NullInt64{Int64: 10_000 - grace + 1, Valid: true})

		// 8. Two genuinely reapable unreferenced blobs (past grace; one at
		// refcount=0, one at refcount=-1).
		reap1 := seedBlob(t, c, "reapable-1")
		reap2 := seedBlob(t, c, "reapable-2")
		forceBlobState(t, c, reap1, 0, sql.NullInt64{Int64: 10_000 - grace - 20, Valid: true})
		forceBlobState(t, c, reap2, -1, sql.NullInt64{Int64: 10_000 - grace - 15, Valid: true})

		// ZeroRefcountBacklog includes: inlineAnchor, unsignedAnchor, detachedRel,
		// detachedGPG, urlBlob, memberBlob, insideGraceBlob, reap1, reap2 (= 9).
		// ActuallyReapableBlobs includes ONLY insideGraceBlob, reap1, reap2 (= 3).
		stats, err := c.GetCacheStats(ctx)
		if err != nil {
			t.Fatalf("GetCacheStats: %v", err)
		}
		if stats.ZeroRefcountBacklog != 9 {
			t.Errorf("ZeroRefcountBacklog = %d, want 9", stats.ZeroRefcountBacklog)
		}
		if stats.ActuallyReapableBlobs != 3 {
			t.Errorf("ActuallyReapableBlobs = %d, want 3 (anchors excluded, NULL columns must not poison NOT IN)",
				stats.ActuallyReapableBlobs)
		}

		// RunBlobGCBatch must reap ONLY reap1 and reap2 (in refcount_zeroed_at order).
		reaped, err := c.RunBlobGCBatch(ctx, 100, grace)
		if err != nil {
			t.Fatalf("RunBlobGCBatch: %v", err)
		}
		var reapedList []string
		for _, r := range reaped {
			reapedList = append(reapedList, r.Hash)
		}
		wantReaped := []string{reap1, reap2}
		if !slices.Equal(reapedList, wantReaped) {
			t.Fatalf("reaped = %v, want %v", reapedList, wantReaped)
		}

		// Every protected/ineligible blob must still exist in the DB.
		for name, h := range map[string]string{
			"inlineAnchor":    inlineAnchor,
			"unsignedAnchor":  unsignedAnchor,
			"detachedRel":     detachedRel,
			"detachedGPG":     detachedGPG,
			"urlBlob":         urlBlob,
			"memberAnchor":    memberAnchor,
			"memberBlob":      memberBlob,
			"liveBlob":        liveBlob,
			"nullZeroedBlob":  nullZeroedBlob,
			"insideGraceBlob": insideGraceBlob,
		} {
			if _, err := c.GetBlob(ctx, h); err != nil {
				t.Errorf("protected blob %s (%s) missing after GC: %v", name, h, err)
			}
		}

		// Re-checking GetCacheStats after GC must show only insideGraceBlob left.
		after, err := c.GetCacheStats(ctx)
		if err != nil {
			t.Fatalf("GetCacheStats after GC: %v", err)
		}
		if after.ActuallyReapableBlobs != 1 {
			t.Errorf("ActuallyReapableBlobs after GC = %d, want 1 (only insideGraceBlob)", after.ActuallyReapableBlobs)
		}
	})
}

// TestRunBlobGCBatch_DeletePredicateProtectsLateSuiteSnapshotAnchors exercises
// blobGCDeleteSQL's suite_snapshot NOT IN guard directly via blobGCInterTxHook:
// a blob selected in Step 1 that becomes referenced by inrelease_hash,
// release_hash, or release_gpg_hash before Step 2's DELETE must survive while
// an unreferenced sibling candidate in the same batch is still deleted (proving
// NULL anchor columns on the newly inserted snapshot do not poison DELETE).
func TestRunBlobGCBatch_DeletePredicateProtectsLateSuiteSnapshotAnchors(t *testing.T) {
	cases := []struct {
		name   string
		insert func(tx *sql.Tx, protected, companion string) error
	}{
		{
			name: "inrelease_hash",
			insert: func(tx *sql.Tx, protected, _ string) error {
				_, err := tx.Exec(`
INSERT INTO suite_snapshot
  (canonical_scheme, canonical_host, suite_path, inrelease_hash, anchor_form, created_at, heartbeat_at)
VALUES ('http', 'late.example', '/dists/a', ?, 'inline', 1, 1)`, protected)
				return err
			},
		},
		{
			name: "release_hash",
			insert: func(tx *sql.Tx, protected, companion string) error {
				_, err := tx.Exec(`
INSERT INTO suite_snapshot
  (canonical_scheme, canonical_host, suite_path, release_hash, release_gpg_hash, anchor_form, created_at, heartbeat_at)
VALUES ('http', 'late.example', '/dists/b', ?, ?, 'detached', 1, 1)`, protected, companion)
				return err
			},
		},
		{
			name: "release_gpg_hash",
			insert: func(tx *sql.Tx, protected, companion string) error {
				_, err := tx.Exec(`
INSERT INTO suite_snapshot
  (canonical_scheme, canonical_host, suite_path, release_hash, release_gpg_hash, anchor_form, created_at, heartbeat_at)
VALUES ('http', 'late.example', '/dists/c', ?, ?, 'detached', 1, 1)`, companion, protected)
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, grace := gcReapTestEnv(t)
			ctx := context.Background()
			defer stubNow(t, 10_000)()

			pastGrace := sql.NullInt64{Int64: 10_000 - grace - 10, Valid: true}
			protected := seedBlob(t, c, "late-protected-"+tc.name)
			companion := seedBlob(t, c, "late-companion-"+tc.name)
			victim := seedBlob(t, c, "late-victim-"+tc.name)

			forceBlobState(t, c, protected, 0, pastGrace)
			forceBlobState(t, c, victim, 0, pastGrace)
			// Keep companion at refcount=1 so it is not selected in Step 1.
			forceBlobState(t, c, companion, 1, sql.NullInt64{Valid: false})

			var reaped []ReapedBlob
			var err error
			withInterTxHook(t, func(_ context.Context, tx *sql.Tx) error {
				return tc.insert(tx, protected, companion)
			}, func() {
				reaped, err = c.RunBlobGCBatch(ctx, 100, grace)
			})
			if err != nil {
				t.Fatalf("RunBlobGCBatch: %v", err)
			}

			got := reapedHashes(reaped)
			if got[protected] {
				t.Errorf("%s: protected anchor blob %s was deleted by Step 2 DELETE", tc.name, protected)
			}
			if !got[victim] {
				t.Errorf("%s: unreferenced sibling %s was NOT deleted (NULL anchor column poisoned NOT IN?); reaped=%+v",
					tc.name, victim, reaped)
			}
			if _, err := c.GetBlob(ctx, protected); err != nil {
				t.Errorf("%s: protected blob missing after batch: %v", tc.name, err)
			}
			if _, err := c.GetBlob(ctx, victim); err == nil {
				t.Errorf("%s: victim blob still present after batch", tc.name)
			}
		})
	}
}
