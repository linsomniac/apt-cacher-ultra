package cache

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
)

type summaryTuple struct {
	listID     int64
	scheme     string
	host       string
	arch       string
	rowCount   int64
	pdiffCount int64
}

func dumpSummaryTable(t *testing.T, db *sql.DB, liveOnly bool) []summaryTuple {
	t.Helper()
	q := `
SELECT s.package_list_id, s.canonical_scheme, s.canonical_host, s.architecture, s.row_count, s.pdiff_count
  FROM package_list_summary s`
	if liveOnly {
		q += `
  JOIN suite_freshness sf ON sf.package_list_id = s.package_list_id`
	}
	q += `
 ORDER BY s.package_list_id, s.canonical_scheme, s.canonical_host, s.architecture`
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("dump package_list_summary: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []summaryTuple
	for rows.Next() {
		var r summaryTuple
		if err := rows.Scan(&r.listID, &r.scheme, &r.host, &r.arch, &r.rowCount, &r.pdiffCount); err != nil {
			t.Fatalf("scan package_list_summary: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iter package_list_summary: %v", err)
	}
	return out
}

func computeSummaryFromEntries(t *testing.T, db *sql.DB, liveOnly bool) []summaryTuple {
	t.Helper()
	q := `
SELECT e.package_list_id, e.canonical_scheme, e.canonical_host, e.architecture,
       count(*) AS row_count,
       sum(CASE
         WHEN e.path GLOB '*/Packages.diff/*' OR e.path GLOB '*/Sources.diff/*' THEN 1
         ELSE 0
       END) AS pdiff_count
  FROM package_list_entry e`
	if liveOnly {
		q += `
  JOIN suite_freshness sf ON sf.package_list_id = e.package_list_id`
	}
	q += `
 GROUP BY e.package_list_id, e.canonical_scheme, e.canonical_host, e.architecture
 ORDER BY e.package_list_id, e.canonical_scheme, e.canonical_host, e.architecture`
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("aggregate package_list_entry: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []summaryTuple
	for rows.Next() {
		var r summaryTuple
		if err := rows.Scan(&r.listID, &r.scheme, &r.host, &r.arch, &r.rowCount, &r.pdiffCount); err != nil {
			t.Fatalf("scan package_list_entry aggregate: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iter package_list_entry aggregate: %v", err)
	}
	return out
}

func groundTruthCoverageFromEntries(t *testing.T, db *sql.DB) RepoCoverage {
	t.Helper()
	var r RepoCoverage
	rows, err := db.Query(`
SELECT sf.current_snapshot_id, p.architecture, count(*) AS n,
  sum(CASE
    WHEN p.path GLOB '*/Packages.diff/*' OR p.path GLOB '*/Sources.diff/*' THEN 1
    ELSE 0
  END) AS pdiff
FROM suite_freshness sf
CROSS JOIN package_list_entry p
  ON p.package_list_id   = sf.package_list_id
 AND +p.canonical_scheme = sf.canonical_scheme
 AND +p.canonical_host   = sf.canonical_host
GROUP BY sf.current_snapshot_id, p.architecture`)
	if err != nil {
		t.Fatalf("ground truth coverage: %v", err)
	}
	defer func() { _ = rows.Close() }()
	arches := map[string]struct{}{}
	sources := map[int64]struct{}{}
	for rows.Next() {
		var snapshotID, n, pdiff int64
		var arch string
		if err := rows.Scan(&snapshotID, &arch, &n, &pdiff); err != nil {
			t.Fatalf("ground truth coverage scan: %v", err)
		}
		if arch != "" {
			arches[arch] = struct{}{}
		}
		if arch == "source" {
			sources[snapshotID] = struct{}{}
			r.PackageHashRowsSource += n - pdiff
		} else if arch != "" {
			r.PackageHashRowsBinary += n - pdiff
		}
		r.PackageHashRowsPdiff += pdiff
		r.PackageHashRowsTotal += n
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("ground truth coverage iter: %v", err)
	}
	for a := range arches {
		r.ArchitecturesSeen = append(r.ArchitecturesSeen, a)
	}
	sort.Strings(r.ArchitecturesSeen)
	r.SnapshotsWithSources = int64(len(sources))
	if err := db.QueryRow(`
SELECT count(DISTINCT sf.current_snapshot_id)
FROM suite_freshness sf
CROSS JOIN snapshot_member m
  ON sf.current_snapshot_id = m.snapshot_id
WHERE m.path GLOB '*/Packages.diff/Index'
   OR m.path GLOB '*/Sources.diff/Index'`).Scan(&r.SnapshotsWithPdiff); err != nil {
		t.Fatalf("ground truth snapshots_with_pdiff: %v", err)
	}
	return r
}

func groundTruthSummaryCountsFromEntries(t *testing.T, db *sql.DB) map[string]map[string]int64 {
	t.Helper()
	rows, err := db.Query(`
SELECT p.canonical_host, p.architecture, count(*)
FROM suite_freshness sf
CROSS JOIN package_list_entry p
  ON p.package_list_id   = sf.package_list_id
 AND +p.canonical_scheme = sf.canonical_scheme
 AND +p.canonical_host   = sf.canonical_host
WHERE p.architecture != ''
GROUP BY p.canonical_host, p.architecture`)
	if err != nil {
		t.Fatalf("ground truth summary counts: %v", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]map[string]int64{}
	for rows.Next() {
		var host, arch string
		var n int64
		if err := rows.Scan(&host, &arch, &n); err != nil {
			t.Fatalf("ground truth summary scan: %v", err)
		}
		if out[host] == nil {
			out[host] = map[string]int64{}
		}
		out[host][arch] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("ground truth summary iter: %v", err)
	}
	return out
}

// assertSummaryMatchesEntries checks that package_list_summary exactly matches
// package_list_entry and that GetRepoCoverage / GetCacheSummaryByHostArch
// produce identical answers to direct package_list_entry aggregation.
func assertSummaryMatchesEntries(t *testing.T, c *Cache, liveOnly bool) {
	t.Helper()
	ctx := context.Background()
	got := dumpSummaryTable(t, c.db, liveOnly)
	want := computeSummaryFromEntries(t, c.db, liveOnly)
	if !slices.Equal(got, want) {
		t.Fatalf("package_list_summary mismatch (liveOnly=%v):\ngot:  %+v\nwant: %+v", liveOnly, got, want)
	}
	for _, r := range got {
		if r.rowCount <= 0 || r.pdiffCount < 0 || r.pdiffCount > r.rowCount {
			t.Fatalf("invalid summary row %+v", r)
		}
	}
	cov, err := c.GetRepoCoverage(ctx)
	if err != nil {
		t.Fatalf("GetRepoCoverage: %v", err)
	}
	wantCov := groundTruthCoverageFromEntries(t, c.db)
	if !reflect.DeepEqual(cov, wantCov) {
		t.Fatalf("GetRepoCoverage mismatch:\ngot:  %+v\nwant: %+v", cov, wantCov)
	}
	sum, err := c.GetCacheSummaryByHostArch(ctx)
	if err != nil {
		t.Fatalf("GetCacheSummaryByHostArch: %v", err)
	}
	gotCounts := map[string]map[string]int64{}
	for host, byArch := range sum {
		gotCounts[host] = map[string]int64{}
		for arch, e := range byArch {
			gotCounts[host][arch] = e.PackageHashCount
		}
	}
	wantCounts := groundTruthSummaryCountsFromEntries(t, c.db)
	if !reflect.DeepEqual(gotCounts, wantCounts) {
		t.Fatalf("GetCacheSummaryByHostArch counts mismatch:\ngot:  %+v\nwant: %+v", gotCounts, wantCounts)
	}
	if fk := queryAnswer(t, c.db, `PRAGMA foreign_key_check`); fk != "" {
		t.Fatalf("foreign_key_check failed:\n%s", fk)
	}
}

func TestIsPdiffPackagePath_MatchesSQLiteGLOB(t *testing.T) {
	c := openCache(t)
	cases := []struct {
		path string
		want bool
	}{
		{"/dists/stable/main/binary-amd64/Packages.diff/2026-01-01.gz", true},
		{"/dists/stable/main/source/Sources.diff/2026-01-01.gz", true},
		{"/Packages.diff/", true},
		{"/Sources.diff/", true},
		{"/dists/pdiff/Sources.diff/Packages.diff/patch.gz", true},
		{"/pool/a*b?[c]/Packages.diff/x[1].gz", true},
		{"Packages.diff/patch.gz", false},
		{"Sources.diff/patch.gz", false},
		{"/dists/stable/Packages.diff", false},
		{"/dists/stable/Sources.diff", false},
		{"/pool/packages.diff/patch.gz", false},
		{"/pool/sources.diff/patch.gz", false},
		{"/pool/PACKAGES.DIFF/patch.gz", false},
		{"/pool/main/f/foo_1.0_amd64.deb", false},
		{"", false},
	}
	for _, tc := range cases {
		var sqlMatch bool
		if err := c.db.QueryRow(
			`SELECT (?1 GLOB '*/Packages.diff/*' OR ?1 GLOB '*/Sources.diff/*')`, tc.path,
		).Scan(&sqlMatch); err != nil {
			t.Fatalf("SQLite GLOB for %q: %v", tc.path, err)
		}
		got := isPdiffPackagePath(tc.path)
		if got != tc.want || got != sqlMatch {
			t.Errorf("isPdiffPackagePath(%q) = %v, sqlite GLOB = %v, want %v", tc.path, got, sqlMatch, tc.want)
		}
	}
}

func TestMigrationV12_BackfillAndIdempotence(t *testing.T) {
	t.Run("PopulatedV11Database", func(t *testing.T) {
		db, dir := openCacheAtSchema(t, 11)
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := db.Exec(q, args...); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		hash := func(n int) string { return fmt.Sprintf("%064x", n) }
		exec(`INSERT INTO blob(hash, size, created_at) VALUES (?, 111, 1), (?, 222, 1)`, hash(100), hash(101))

		// Suites:
		// 1: https mirror.example /dists/stable (signed, rich mix + wrong-origin rows)
		// 2: http  mirror.example /dists/stable (signed, same host different scheme)
		// 3: https other.example  /dists/empty  (signed, empty package list)
		// 4: https other.example  /dists/plain  (unsigned, no package list)
		// 5: unnamed list awaiting GC
		type suiteSpec struct {
			id      int
			scheme  string
			host    string
			suite   string
			form    string
			hasList bool
			current bool
		}
		specs := []suiteSpec{
			{1, "https", "mirror.example", "/dists/stable", "inline", true, true},
			{2, "http", "mirror.example", "/dists/stable", "inline", true, true},
			{3, "https", "other.example", "/dists/empty", "inline", true, true},
			{4, "https", "other.example", "/dists/plain", "unsigned", false, true},
			{5, "https", "mirror.example", "/dists/stable", "inline", true, false},
		}
		for _, s := range specs {
			exec(`INSERT INTO blob(hash, size, created_at) VALUES (?, 1, 1)`, hash(s.id))
			exec(`INSERT INTO suite_snapshot(snapshot_id, canonical_scheme, canonical_host,
suite_path, inrelease_hash, anchor_form, created_at, adopted_at) VALUES (?, ?, ?, ?, ?, ?, 1, 1)`,
				s.id, s.scheme, s.host, s.suite, hash(s.id), s.form)
			if s.hasList {
				exec(`INSERT INTO package_list(package_list_id) VALUES (?)`, s.id)
			}
			if s.current {
				var listID any
				if s.hasList {
					listID = s.id
				}
				exec(`INSERT INTO suite_freshness(canonical_scheme, canonical_host, suite_path,
current_snapshot_id, package_list_id) VALUES (?, ?, ?, ?, ?)`,
					s.scheme, s.host, s.suite, s.id, listID)
			}
		}

		entries := []struct {
			listID                 int
			scheme, host, path, ar string
		}{
			{1, "https", "mirror.example", "/pool/a.deb", "amd64"},
			{1, "https", "mirror.example", "/pool/b.deb", "amd64"},
			{1, "https", "mirror.example", "/pool/packages.diff/lower.deb", "amd64"}, // lowercase: not pdiff
			{1, "https", "mirror.example", "/dists/stable/main/binary-amd64/Packages.diff/t1.gz", "amd64"},
			{1, "https", "mirror.example", "/dists/stable/main/source/Sources.diff/t1.gz", "source"},
			{1, "https", "mirror.example", "/dists/stable/main/source/Sources.diff/Packages.diff/both.gz", "source"},
			{1, "https", "mirror.example", "/pool/src.dsc", "source"},
			{1, "https", "mirror.example", "/pool/legacy.deb", ""},
			{1, "https", "mirror.example", "/dists/stable/main/binary-arm64/Packages.diff/legacy.gz", ""},
			// Wrong-scheme and wrong-host rows inside list 1: backfilled under their
			// own origin keys, excluded by GetRepoCoverage / GetCacheSummaryByHostArch.
			{1, "http", "mirror.example", "/pool/wrong-scheme.deb", "wrong-scheme"},
			{1, "https", "wrong.example", "/pool/wrong-host.deb", "wrong-host"},
			{2, "http", "mirror.example", "/pool/a.deb", "arm64"},
			// Unnamed list 5 awaiting GC.
			{5, "https", "mirror.example", "/pool/old.deb", "riscv64"},
			{5, "https", "mirror.example", "/dists/stable/main/binary-riscv64/Packages.diff/old.gz", "riscv64"},
		}
		for _, e := range entries {
			exec(`INSERT INTO package_list_entry(package_list_id, canonical_scheme, canonical_host, path, declared_sha256, architecture)
VALUES (?, ?, ?, ?, ?, ?)`, e.listID, e.scheme, e.host, e.path, hash(100), e.ar)
		}
		exec(`INSERT INTO url_path(canonical_scheme, canonical_host, path, blob_hash, upstream_url, is_metadata)
VALUES ('https', 'mirror.example', '/pool/a.deb', ?, 'https://mirror.example/pool/a.deb', 0),
       ('http',  'mirror.example', '/pool/a.deb', ?, 'http://mirror.example/pool/a.deb',  0)`, hash(100), hash(101))

		wantCov := groundTruthCoverageFromEntries(t, db)
		wantSummaryRows := computeSummaryFromEntries(t, db, false)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}

		ctx := context.Background()
		c, err := Open(ctx, dir, discardSlog())
		if err != nil {
			t.Fatalf("Open (v11->v12): %v", err)
		}
		defer func() { _ = c.Close() }()

		if v, err := readSchemaVersion(ctx, c.db); err != nil || v != CurrentSchemaVersion {
			t.Fatalf("schema version = %d (%v), want %d", v, err, CurrentSchemaVersion)
		}
		if got := dumpSummaryTable(t, c.db, false); !slices.Equal(got, wantSummaryRows) {
			t.Fatalf("backfilled summary mismatch:\ngot:  %+v\nwant: %+v", got, wantSummaryRows)
		}
		assertSummaryMatchesEntries(t, c, false)

		gotCov, err := c.GetRepoCoverage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(gotCov, wantCov) {
			t.Fatalf("coverage after v12 migration = %+v, want %+v", gotCov, wantCov)
		}
		gotSum, err := c.GetCacheSummaryByHostArch(ctx)
		if err != nil {
			t.Fatal(err)
		}
		wantSum := map[string]map[string]CacheSummaryEntry{
			"mirror.example": {
				"amd64":  {PackageHashCount: 4, BlobCount: 1, BlobBytes: 111},
				"arm64":  {PackageHashCount: 1, BlobCount: 1, BlobBytes: 222},
				"source": {PackageHashCount: 3},
			},
		}
		if !reflect.DeepEqual(gotSum, wantSum) {
			t.Fatalf("summary after v12 migration = %+v, want %+v", gotSum, wantSum)
		}
		if ic := queryAnswer(t, c.db, `PRAGMA integrity_check`); ic != "ok" {
			t.Fatalf("integrity_check = %q", ic)
		}

		// GC cleans up unnamed list 5 and its backfilled summary rows via ON DELETE CASCADE.
		if deleted := runPackageListGC(t, c); deleted != 2 {
			t.Fatalf("GC deleted %d rows, want 2", deleted)
		}
		var leftover int
		if err := c.db.QueryRow(`SELECT count(*) FROM package_list_summary WHERE package_list_id = 5`).Scan(&leftover); err != nil || leftover != 0 {
			t.Fatalf("unnamed list 5 left %d summary rows (%v), want 0", leftover, err)
		}
		assertSummaryMatchesEntries(t, c, false)

		// Re-opening an already-v12 DB is a no-op.
		beforeReopen := dumpSummaryTable(t, c.db, false)
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		c2, err := Open(ctx, dir, discardSlog())
		if err != nil {
			t.Fatalf("second Open: %v", err)
		}
		defer func() { _ = c2.Close() }()
		if afterReopen := dumpSummaryTable(t, c2.db, false); !slices.Equal(afterReopen, beforeReopen) {
			t.Fatalf("second Open changed summary rows:\nbefore: %+v\nafter:  %+v", beforeReopen, afterReopen)
		}
	})

	t.Run("EmptyV11Database", func(t *testing.T) {
		db, dir := openCacheAtSchema(t, 11)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		c, err := Open(ctx, dir, discardSlog())
		if err != nil {
			t.Fatalf("Open empty v11: %v", err)
		}
		defer func() { _ = c.Close() }()
		assertSummaryMatchesEntries(t, c, false)
		if got := dumpSummaryTable(t, c.db, false); len(got) != 0 {
			t.Fatalf("empty DB has summary rows %+v, want none", got)
		}
	})
}

func TestPackageListSummary_WritersDiffReconcileAndGC(t *testing.T) {
	c := openCache(t)
	ctx := context.Background()
	key := sk("mirror.example", "/ubuntu/dists/jammy")
	seedRow(t, c, key, 1)

	row := func(scheme, host, path string, h byte, name, arch, ver string) PackageHash {
		return PackageHash{
			CanonicalScheme: scheme,
			CanonicalHost:   host,
			Path:            path,
			DeclaredSHA256:  hashOf(h),
			PackageName:     name,
			Architecture:    arch,
			Version:         ver,
		}
	}

	// 1. Initial writePackageListTx (rewrite: first).
	initial := []PackageHash{
		row("http", "mirror.example", "/pool/a1.deb", '1', "a1", "amd64", "1"),
		row("http", "mirror.example", "/pool/a2.deb", '2', "a2", "amd64", "1"),
		row("http", "mirror.example", "/pool/a3.deb", '3', "a3", "amd64", "1"),
		row("http", "mirror.example", "/pool/a4.deb", '4', "a4", "amd64", "1"),
		row("http", "mirror.example", "/pool/a5.deb", '5', "a5", "amd64", "1"),
		row("http", "mirror.example", "/pool/a6.deb", '6', "a6", "amd64", "1"),
		row("http", "mirror.example", "/pool/a7.deb", '7', "a7", "amd64", "1"),
		row("http", "mirror.example", "/pool/a8.deb", '8', "a8", "amd64", "1"),
		row("http", "mirror.example", "/pool/a9.deb", '9', "a9", "amd64", "1"),
		row("http", "mirror.example", "/pool/a10.deb", 'a', "a10", "amd64", "1"),
		row("http", "mirror.example", "/pool/arm.deb", 'b', "arm", "arm64", "1"),
		row("http", "mirror.example", "/pool/src.dsc", 'c', "src", "source", "1"),
		row("http", "mirror.example", "/dists/jammy/main/binary-amd64/Packages.diff/p1.gz", 'd', "", "amd64", ""),
		row("http", "mirror.example", "/dists/jammy/main/binary-amd64/Packages.diff/p2.gz", 'e', "", "amd64", ""),
		row("http", "mirror.example", "/dists/jammy/main/source/Sources.diff/legacy.gz", 'f', "", "", ""),
		row("http", "mirror.example", "/pool/legacy.deb", '1', "", "", ""),
	}
	snap1, w1 := publish(t, c, key, initial)
	if w1.Mode != PackageListRewrite || w1.Reason != "first" {
		t.Fatalf("initial write = %+v, want rewrite/first", w1)
	}
	assertSummaryMatchesEntries(t, c, false)

	// 2. In-place diff (applyPackageListDiffTx):
	//    - remove the last arm64 row (bucket must be deleted, not left at 0)
	//    - remove one amd64 pdiff row and add two amd64 non-pdiff rows (net +1 rows, -1 pdiff in same bucket)
	//    - update hash only on /pool/a1.deb (no summary change)
	//    - move the only source row /pool/src.dsc to amd64 (SnapshotsWithSources must drop to 0)
	//    - move empty-arch pdiff row to amd64 (moves row_count + pdiff_count)
	//    - add a new riscv64 row
	next := make([]PackageHash, 0, len(initial)+2)
	for _, r := range initial {
		switch r.Path {
		case "/pool/arm.deb":
			continue // removed (last arm64)
		case "/dists/jammy/main/binary-amd64/Packages.diff/p1.gz":
			continue // removed pdiff
		case "/pool/a1.deb":
			r.DeclaredSHA256 = hashOf('9') // hash-only change
		case "/pool/src.dsc":
			r.Architecture = "amd64" // arch change removing last source row
		case "/dists/jammy/main/source/Sources.diff/legacy.gz":
			r.Architecture = "amd64" // arch change on pdiff row
		}
		next = append(next, r)
	}
	next = append(next,
		row("http", "mirror.example", "/pool/a11.deb", '2', "a11", "amd64", "1"),
		row("http", "mirror.example", "/pool/a12.deb", '3', "a12", "amd64", "1"),
		row("http", "mirror.example", "/pool/rv.deb", '4', "rv", "riscv64", "1"),
	)
	snap2, w2 := publish(t, c, key, next)
	if w2.Mode != PackageListDifference {
		t.Fatalf("second write = %+v, want difference", w2)
	}
	assertSummaryMatchesEntries(t, c, false)
	cov2, err := c.GetRepoCoverage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cov2.SnapshotsWithSources != 0 || slices.Contains(cov2.ArchitecturesSeen, "arm64") || !slices.Contains(cov2.ArchitecturesSeen, "riscv64") {
		t.Fatalf("unexpected coverage after diff: %+v", cov2)
	}
	_ = snap1

	// 3. Diff that swaps a pdiff for a non-pdiff in the same bucket (net rows=0, pdiff=-1)
	//    and changes canonical_host on an existing path.
	next3 := slices.Clone(next)
	for i := range next3 {
		if next3[i].Path == "/dists/jammy/main/binary-amd64/Packages.diff/p2.gz" {
			next3 = append(next3[:i], next3[i+1:]...)
			break
		}
	}
	next3 = append(next3, row("http", "mirror.example", "/pool/a13.deb", '5', "a13", "amd64", "1"))
	for i := range next3 {
		if next3[i].Path == "/pool/rv.deb" {
			next3[i].CanonicalHost = "other-origin.example"
		}
	}
	snap3, w3 := publish(t, c, key, next3)
	if w3.Mode != PackageListDifference {
		t.Fatalf("third write = %+v, want difference", w3)
	}
	assertSummaryMatchesEntries(t, c, false)
	_ = snap2

	// 4. Failed diff tripwire rollback inside SAVEPOINT package_list + rewrite fallback.
	listBeforeMismatch := listIDOf(t, c, key).Int64
	summaryBeforeMismatch := dumpSummaryTable(t, c.db, false)
	id4, members4 := signedCandidate(t, c, key)
	badDiff := &PackageListDiff{
		ListID:     listBeforeMismatch,
		Generation: generationOf(t, c, key),
		Removed:    []string{"/pool/a1.deb", "/pool/does-not-exist.deb"},
		rows:       digestPackageRows(next3),
	}
	w4, err := c.CommitAdoptionDiff(ctx, id4, members4, nil, next3, nil, true, badDiff)
	if err != nil {
		t.Fatalf("CommitAdoptionDiff with bad diff: %v", err)
	}
	if w4.Mode != PackageListRewrite || w4.Reason != "mismatch" {
		t.Fatalf("bad diff write = %+v, want rewrite/mismatch", w4)
	}
	// The old unnamed list must still have its exact pre-diff summary intact
	// (proving savepoint rollback undid the partial diff cleanly), and the new
	// live list must match next3.
	var oldRows []summaryTuple
	for _, s := range dumpSummaryTable(t, c.db, false) {
		if s.listID == listBeforeMismatch {
			oldRows = append(oldRows, s)
		}
	}
	if !slices.Equal(oldRows, summaryBeforeMismatch) {
		t.Fatalf("rolled-back list %d summary changed:\ngot:  %+v\nwant: %+v", listBeforeMismatch, oldRows, summaryBeforeMismatch)
	}
	assertSummaryMatchesEntries(t, c, false)
	_ = snap3

	// 5. InsertReconciledMembers: add rows, idempotent retry, heal last empty-arch row,
	//    heal version-only row, and roll back on hash conflict.
	reconcileRows := []PackageHash{
		row("http", "mirror.example", "/pool/reconciled.deb", '7', "rec", "arm64", "1"),
		row("http", "mirror.example", "/dists/jammy/main/source/Sources.diff/rec.gz", '8', "", "source", ""),
		// Heal /pool/legacy.deb from architecture="" to architecture="i386" (last empty-arch row!).
		row("http", "mirror.example", "/pool/legacy.deb", '1', "legacy", "i386", "1.0"),
	}
	if err := c.InsertReconciledMembers(ctx, id4, nil, reconcileRows); err != nil {
		t.Fatalf("InsertReconciledMembers: %v", err)
	}
	assertSummaryMatchesEntries(t, c, false)

	// Idempotent retry must not double-count.
	if err := c.InsertReconciledMembers(ctx, id4, nil, reconcileRows); err != nil {
		t.Fatalf("InsertReconciledMembers retry: %v", err)
	}
	assertSummaryMatchesEntries(t, c, false)

	// Heal version only on an already-arch'd row.
	if err := c.InsertPackageRowForTest(ctx, id4, row("http", "mirror.example", "/pool/no-ver.deb", '9', "nv", "amd64", "")); err != nil {
		t.Fatal(err)
	}
	assertSummaryMatchesEntries(t, c, false)
	if err := c.InsertReconciledMembers(ctx, id4, nil, []PackageHash{
		row("http", "mirror.example", "/pool/no-ver.deb", '9', "nv", "amd64", "2.0"),
	}); err != nil {
		t.Fatalf("InsertReconciledMembers version heal: %v", err)
	}
	assertSummaryMatchesEntries(t, c, false)

	// Conflicting hash rolls back without corrupting summary.
	if err := c.InsertReconciledMembers(ctx, id4, nil, []PackageHash{
		row("http", "mirror.example", "/pool/rollback.deb", 'a', "rb", "mips64el", "1"),
		row("http", "mirror.example", "/pool/reconciled.deb", 'b', "rec", "arm64", "1"),
	}); err == nil {
		t.Fatal("conflicting reconcile unexpectedly succeeded")
	}
	assertSummaryMatchesEntries(t, c, false)

	// 6. InsertPackageRowForTest (including wrong-origin and pdiff) + DeletePackageHashForTest.
	for _, extra := range []PackageHash{
		row("https", "mirror.example", "/pool/wrong-scheme.deb", 'c', "ws", "wrong-scheme", "1"),
		row("http", "wrong.example", "/pool/wrong-host.deb", 'd', "wh", "wrong-host", "1"),
		row("http", "mirror.example", "/dists/jammy/main/binary-s390x/Packages.diff/solo.gz", 'e', "", "s390x", ""),
	} {
		if err := c.InsertPackageRowForTest(ctx, id4, extra); err != nil {
			t.Fatalf("InsertPackageRowForTest(%s): %v", extra.Path, err)
		}
		assertSummaryMatchesEntries(t, c, false)
	}
	if err := c.DeletePackageHashForTest(ctx, "http", "mirror.example", "/dists/jammy/main/binary-s390x/Packages.diff/solo.gz", id4); err != nil {
		t.Fatalf("DeletePackageHashForTest: %v", err)
	}
	assertSummaryMatchesEntries(t, c, false)

	// 7. Unnamed list + chunked RunPackageListGCChunk cascades summary removal on header delete.
	unnamedRows := make([]PackageHash, 0, 15)
	for i := 0; i < 15; i++ {
		p := fmt.Sprintf("/pool/u%02d.deb", i)
		if i%5 == 0 {
			p = fmt.Sprintf("/dists/old/main/binary-amd64/Packages.diff/u%02d.gz", i)
		}
		unnamedRows = append(unnamedRows, row("http", "mirror.example", p, '1', fmt.Sprintf("u%02d", i), "amd64", "1"))
	}
	unnamedID, err := c.InsertUnnamedPackageListForTest(ctx, unnamedRows)
	if err != nil {
		t.Fatal(err)
	}
	assertSummaryMatchesEntries(t, c, false)

	// Run one partial chunk: live summaries stay exact throughout GC.
	if _, more, err := c.RunPackageListGCChunk(ctx, 10); err != nil || !more {
		t.Fatalf("first GC chunk: more=%v err=%v", more, err)
	}
	assertSummaryMatchesEntries(t, c, true)

	// Drain all unnamed lists (listBeforeMismatch + unnamedID).
	runPackageListGC(t, c)
	assertSummaryMatchesEntries(t, c, false)
	for _, deadID := range []int64{listBeforeMismatch, unnamedID} {
		var n int
		if err := c.db.QueryRow(`SELECT count(*) FROM package_list_summary WHERE package_list_id = ?`, deadID).Scan(&n); err != nil || n != 0 {
			t.Fatalf("deleted list %d still has %d summary rows (%v)", deadID, n, err)
		}
	}

	// 8. Quarantine and ForgetSuite + GC.
	key2 := sk("mirror.example", "/ubuntu/dists/noble")
	seedRow(t, c, key2, 1)
	snapNoble, _ := publish(t, c, key2, []PackageHash{
		row("http", "mirror.example", "/pool/noble.deb", '2', "noble", "ppc64el", "1"),
	})
	assertSummaryMatchesEntries(t, c, false)

	if _, err := c.ApplyLegacyAuditDecisions(ctx, []LegacyAuditDecision{{SnapshotID: id4, Outcome: LegacyAuditQuarantine}}); err != nil {
		t.Fatal(err)
	}
	assertSummaryMatchesEntries(t, c, false)

	if _, err := c.ForgetSuite(ctx, key2, &snapNoble); err != nil {
		t.Fatal(err)
	}
	assertSummaryMatchesEntries(t, c, false)

	runPackageListGC(t, c)
	assertSummaryMatchesEntries(t, c, false)
	if got := dumpSummaryTable(t, c.db, false); len(got) != 0 {
		t.Fatalf("after quarantining/forgetting all suites and GC, summary still has %+v", got)
	}

	// 9. Signed empty suite and unsigned suite leave zero summary rows.
	emptyKey := sk("mirror.example", "/empty/dists/s")
	seedRow(t, c, emptyKey, 1)
	adoptPackages(t, c, emptyKey, nil, false)
	unsignedKey := sk("mirror.example", "/unsigned/dists/s")
	seedRow(t, c, unsignedKey, 1)
	rel := seedBlob(t, c, "unsigned release v12")
	uID, _, err := c.InsertCandidateSnapshot(ctx, SnapshotCandidate{
		CanonicalScheme: "http", CanonicalHost: "mirror.example", SuitePath: unsignedKey.SuitePath,
		InReleaseHash: &rel, Form: FormUnsigned,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CommitAdoption(ctx, uID, []SnapshotMember{{SnapshotID: uID, Path: "Release", BlobHash: rel, DeclaredSHA256: rel}},
		nil, []PackageHash{row("http", "mirror.example", "/pool/ignored.deb", '1', "ign", "amd64", "1")}, nil, false); err != nil {
		t.Fatal(err)
	}
	assertSummaryMatchesEntries(t, c, false)
}

func TestPackageListSummary_DirectInsertPackageHashTx(t *testing.T) {
	c := openCache(t)
	ctx := context.Background()
	listID, err := c.InsertUnnamedPackageListForTest(ctx, []PackageHash{{
		CanonicalScheme: "http", CanonicalHost: "ex.test",
		Path:           "/dists/s/main/binary-amd64/Packages.diff/p1.gz",
		DeclaredSHA256: hashOf('a'),
	}})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	// Heal empty architecture on a pdiff row via direct insertPackageHashTx.
	wrote, err := insertPackageHashTx(ctx, tx, listID, PackageHash{
		CanonicalScheme: "http", CanonicalHost: "ex.test",
		Path:           "/dists/s/main/binary-amd64/Packages.diff/p1.gz",
		DeclaredSHA256: hashOf('a'),
		Architecture:   "amd64",
	})
	if err != nil || !wrote {
		t.Fatalf("heal insertPackageHashTx = (%v, %v), want (true, nil)", wrote, err)
	}
	// Insert a fresh row via direct insertPackageHashTx.
	wrote, err = insertPackageHashTx(ctx, tx, listID, PackageHash{
		CanonicalScheme: "http", CanonicalHost: "ex.test",
		Path:           "/pool/fresh.deb",
		DeclaredSHA256: hashOf('b'),
		PackageName:    "fresh",
		Architecture:   "arm64",
		Version:        "1",
	})
	if err != nil || !wrote {
		t.Fatalf("insert insertPackageHashTx = (%v, %v), want (true, nil)", wrote, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertSummaryMatchesEntries(t, c, false)
}

func TestPackageListSummary_AdminQueryPlans(t *testing.T) {
	c := openCache(t)
	ctx := context.Background()
	for _, suite := range []string{"/a/dists/stable", "/b/dists/testing"} {
		key := sk("mirror.example", suite)
		seedRow(t, c, key, 1)
		adoptPackages(t, c, key, []PackageHash{
			pkgRow(suite+"/p1.deb", hashOf('1'), ""),
			{CanonicalScheme: "http", CanonicalHost: "mirror.example", Path: suite + "/main/source/Sources.diff/x.gz", DeclaredSHA256: hashOf('2'), Architecture: "source"},
		}, true)
	}
	if _, err := c.InsertUnnamedPackageListForTest(ctx, manyRows(20, 'c')); err != nil {
		t.Fatal(err)
	}

	const wantSummaryProbe = "SEARCH s USING INDEX sqlite_autoindex_package_list_summary_1 (package_list_id=? AND canonical_scheme=? AND canonical_host=?)"
	checkPlans := func(phase string) {
		t.Helper()
		for name, q := range map[string]string{
			"repoCoverageRowsSQL":   repoCoverageRowsSQL,
			"cacheSummaryCountsSQL": cacheSummaryCountsSQL,
		} {
			plan := queryPlan(t, c, q)
			t.Logf("%s (%s) plan:\n%s", name, phase, plan)
			if !strings.Contains(plan, wantSummaryProbe) {
				t.Errorf("%s (%s) does not probe package_list_summary by primary key:\n%s", name, phase, plan)
			}
			if strings.Contains(plan, "package_list_entry") {
				t.Errorf("%s (%s) must not reference package_list_entry:\n%s", name, phase, plan)
			}
			if strings.Contains(plan, "SCAN s ") || strings.Contains(plan, "SCAN package_list_summary") {
				t.Errorf("%s (%s) must not full-scan package_list_summary:\n%s", name, phase, plan)
			}
		}
	}
	checkPlans("before ANALYZE")
	if _, err := c.db.ExecContext(ctx, `ANALYZE`); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}
	checkPlans("after ANALYZE")
}
