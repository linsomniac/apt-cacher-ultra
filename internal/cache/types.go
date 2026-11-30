package cache

import "errors"

// URLPath mirrors the url_path table (SPEC §4.3). Pointer fields hold
// SQL NULLs; non-nullable columns are plain values.
type URLPath struct {
	CanonicalScheme string  // "http" | "https"
	CanonicalHost   string  // post-Remap canonical hostname
	Path            string  // request path including leading "/"
	BlobHash        *string // sha256 hex of cached blob, nil if not yet cached
	UpstreamURL     string  // the real URL we fetch from
	IsMetadata      bool    // index/Release/InRelease/etc. vs. any other file (a package, or one the handler checks with upstream on a hit)
	LastRequestedAt *int64  // unix epoch seconds
	RequestCount    int64
	LastFetchedAt   *int64
	UpstreamETag    *string // validator captured for resumable If-Range
	UpstreamLastMod *string // validator fallback when ETag absent
}

// LastUse is the row's last use: the newer of its last_requested_at and
// last_fetched_at (0 when neither is set) — the stamp a signed-seen marker
// from the row carries (the handler's markers and backstop, the adopter's
// re-mark; ListTrackedSuiteAnchors computes the same in SQL for the
// startup marker pass). The orphan-marker sweep reads it back.
func (u *URLPath) LastUse() int64 {
	var seen int64
	if u.LastRequestedAt != nil {
		seen = *u.LastRequestedAt
	}
	if u.LastFetchedAt != nil && *u.LastFetchedAt > seen {
		seen = *u.LastFetchedAt
	}
	return seen
}

// Blob mirrors the blob table.
type Blob struct {
	Hash      string // sha256 hex (lowercase, 64 chars)
	Size      int64
	CreatedAt int64 // unix epoch seconds
	RefCount  int64 // populated for Phase 4 GC
}

// SuiteFreshness mirrors the suite_freshness table. Identifies an apt
// suite (e.g. noble) on a canonical (scheme, host) and tracks when we last
// checked InRelease, what validators we have, and whether upstream has
// rolled forward. Phase 1 records change detection; Phase 2 adopts via
// CurrentSnapshotID.
type SuiteFreshness struct {
	CanonicalScheme       string
	CanonicalHost         string
	SuitePath             string // e.g. "/ubuntu/dists/noble"
	LastCheckAt           *int64 // unix epoch seconds
	LastSuccessAt         *int64
	InReleaseETag         *string
	InReleaseLastMod      *string
	InReleaseChangeSeenAt *int64 // diagnostic; non-nil = upstream is ahead
	CurrentSnapshotID     *int64 // SPEC2 §4.3.1: NULL until first adoption

	// v7 columns (spec §6). LastRequestedAt is the suite's client-interest
	// stamp; only phase D's TouchSuite and the row-creating writers set it.
	LastRequestedAt *int64
	// CheckFailCount is the streak of consecutive freshness checks that
	// ended unknown (spec C4). UpdateSuiteFreshness writes it; the scheduler
	// reads it to order and back off suites.
	CheckFailCount int64
	// Adoption failure record (spec C7): the content key and reason of the
	// latest failed or refused adoption, the streak since the last success,
	// the next retry time, and the failing content's validators.
	//
	// AIDEV-NOTE: only RecordAdoptionFailure, ClearAdoptionFailure,
	// SetAdoptionNextRetry, RescheduleFailingAdoptions and CommitAdoption's
	// flip write these columns. UpdateSuiteFreshness never does.
	AdoptionFailHash    *string
	AdoptionFailReason  *string
	AdoptionFailCount   int64
	AdoptionFailFirstAt *int64
	AdoptionFailLastAt  *int64
	AdoptionNextRetryAt *int64
	AdoptionFailETag    *string
	AdoptionFailLastMod *string
}

// AnchorForm is how a snapshot's Release metadata was anchored (spec C5).
// It is stored in suite_snapshot.anchor_form and never empty.
type AnchorForm string

const (
	FormInline   AnchorForm = "inline"   // InRelease, verified clearsigned
	FormDetached AnchorForm = "detached" // Release + Release.gpg, verified
	FormUnsigned AnchorForm = "unsigned" // Release only, unverified (phase E)
)

// ErrInvalidAnchorForm is returned by InsertCandidateSnapshot when a
// candidate's Form does not match its hash shape (or cannot be derived
// from it). It is raised before any SQL runs.
var ErrInvalidAnchorForm = errors.New("cache: invalid anchor form for snapshot candidate")

// SnapshotCandidate is the input to InsertCandidateSnapshot — a fresh
// suite_snapshot row with adopted_at = NULL. Exactly one of (InReleaseHash)
// or (ReleaseHash + ReleaseGPGHash) must be set; the schema CHECK enforces
// this and rejects all-NULL or both-mode rows. SPEC2 §4.3.1, §7.5.
//
// PackageCoverageComplete (SPEC3 §7.5.4) is computed by the adopter
// from the Release-listed Packages* members and persisted on the
// candidate row. CommitAdoption does not flip it; the candidate's
// recorded coverage is what strict mode reads on hit-path checks.
type SnapshotCandidate struct {
	CanonicalScheme         string
	CanonicalHost           string
	SuitePath               string
	InReleaseHash           *string // sha256 hex of clearsigned InRelease bytes
	InReleaseETag           *string
	InReleaseLastMod        *string
	ReleaseHash             *string // sha256 hex of detached Release bytes
	ReleaseGPGHash          *string // sha256 hex of Release.gpg
	PackageCoverageComplete bool
	// Form of the candidate. Empty is accepted only for the unambiguous
	// inline and detached hash shapes and is derived from them;
	// FormUnsigned is never derived and must be set explicitly.
	Form AnchorForm
	// ReleaseDate is the verified Release Date in Unix seconds (spec C5;
	// 0 = missing or unparseable). nil leaves release_date NULL, which the
	// Date rules treat as "no rule" (snapshots adopted before v7).
	ReleaseDate *int64
}

// SnapshotMember mirrors the snapshot_member table — one (snapshot_id, path)
// row pointing at the blob the snapshot vouches for under that suite-relative
// path. SPEC2 §4.3.1, §7.5 step 5/6/7.
type SnapshotMember struct {
	SnapshotID     int64
	Path           string // suite-relative, e.g. "main/binary-amd64/Packages"
	BlobHash       string // sha256 hex of the blob in pool/
	DeclaredSHA256 string // the sha256 the Release file declared for this path
}

// SkippedMember mirrors the snapshot_skipped_member table — one
// (snapshot_id, path) row recording a Release member the adoption
// declared but did not fetch, with the reason taxonomy from the
// adoption_member_skipped log line ("4xx", "optional_member_integrity",
// "arch_not_in_allowlist"). DeclaredSHA256/Size are the signed-Release
// declarations — the trust anchor a later repair fetch (SPEC6_7 §3)
// validates against. SkippedAt and RetryCount are written by the cache
// layer (CommitAdoption / BumpSkippedMemberRetry); callers populate
// only the declaration fields.
type SkippedMember struct {
	SnapshotID     int64
	Path           string // suite-relative, e.g. "main/Contents-amd64.gz"
	DeclaredSHA256 string // the sha256 the Release file declared for this path
	Size           int64  // the size the Release file declared
	Reason         string // skip taxonomy (see above)
	Detail         string // short human detail, e.g. "served 4360619 vs declared 4406247"
	SkippedAt      int64
	RetryCount     int64
}

// PackageHash is one package row — (host, .deb path) asserting that the
// .deb at the URL must hash to DeclaredSHA256 under the suite's current
// snapshot. SPEC2 §4.3.1, §7.5 step 8. Since schema 11 the rows are kept
// in package_list_entry, one list per suite (package_list.go), not per
// snapshot in package_hash: SnapshotID is not stored. Writers ignore it;
// GetPackageHash and the test helpers fill it with the snapshot asked for.
//
// Phase 3 (SPEC3 §4.3.1) adds PackageName and Architecture: the binary
// `Package:` and `Architecture:` from the Packages stanza. The hot-set
// matching across snapshot transitions (SPEC3 §7.5.3) keys on these
// fields. Stanzas that didn't declare both still produce a row (with
// the missing field as ""), so hash validation is unaffected; the
// hot-set query excludes empty values explicitly.
type PackageHash struct {
	CanonicalScheme string
	CanonicalHost   string
	Path            string // .deb path matching url_path.path, e.g. "/ubuntu/pool/main/f/foo.deb"
	DeclaredSHA256  string
	SnapshotID      int64
	PackageName     string
	Architecture    string
	// Version is the Debian Version: string for binary packages, used by
	// the version-aware retention mirror rule to rank distinct versions per
	// (PackageName, Architecture). Empty for source/pdiff/Contents rows and
	// for pre-v6 rows; the mirror rule only applies to non-empty versions.
	Version string
	// FlatFilename is the row's flat_filename (spec C6): for a flat
	// suite's row, its stanza's Filename with every "." segment removed
	// (aptpath.DotClean), the key DeclaredHashesForPath's suffix fallback
	// looks a request up by; "" for a dists row, which the fallback never
	// reads (the partial index idx_package_list_entry_flat leaves it
	// out).
	FlatFilename string
}

// SuiteSnapshot mirrors the suite_snapshot table. Read-only model used
// by request-path lookups and adoption diagnostics. SPEC2 §4.3.1,
// SPEC3 §4.3.1 (PackageCoverageComplete).
type SuiteSnapshot struct {
	SnapshotID      int64
	CanonicalScheme string
	CanonicalHost   string
	SuitePath       string
	// SingleAnchorHash is the suite_snapshot.inrelease_hash column: the
	// single anchor blob for the inline form (InRelease) AND the unsigned
	// form (Release). Read Form to know which file it is.
	//
	// AIDEV-NOTE: renamed from InReleaseHash so the compiler lists every
	// reader when forms change (spec C5). Never assume "set ⇒ inline".
	SingleAnchorHash *string
	InReleaseETag    *string
	InReleaseLastMod *string
	ReleaseHash      *string
	ReleaseGPGHash   *string
	CreatedAt        int64
	AdoptedAt        *int64 // NULL while candidate; set on flip
	Form             AnchorForm
	ReleaseDate      *int64 // parsed Release Date (phase B); NULL until then
	// RetiredAt is set when the snapshot is retired (phase F): with every
	// snapshot of its suite not yet retired when the suite's row is deleted
	// — reaped, evicted at the cap, or forgotten (deleteSuiteTx,
	// retireSuiteSnapshotsTx) — or alone when the legacy trust audit
	// quarantines it (quarantineSnapshotTx), or retired by GC sub-job B
	// beyond gc.keep_displaced (RunSnapshotGCBatch, in a periodic tick and, since
	// 2026-11-09, at a start too; DN-7 of the GC and upstream hardening plan). Sub-job C deletes it.
	RetiredAt *int64

	// PackageCoverageComplete is the SPEC3 §7.5.4 per-snapshot proof
	// that strict mode (§6.1) keys on. True iff every Release-listed
	// directory containing a Packages* member contributed at least one
	// parseable variant to package_hash. Pre-v3 rows default to false.
	PackageCoverageComplete bool
}

// AnchorHash returns the hash of the snapshot's anchor file name
// ("InRelease", "Release" or "Release.gpg"), or nil when the snapshot's
// form has no such anchor (aptpath.AnchorPaths).
func (s *SuiteSnapshot) AnchorHash(name string) *string {
	return anchorHash(s.Form, name, s.SingleAnchorHash, s.ReleaseHash, s.ReleaseGPGHash)
}

// anchorHash maps an anchor file of a snapshot of form to the hash column
// that holds it (spec C5): the single-anchor slot holds InRelease for the
// inline form and Release for the unsigned one.
//
// AIDEV-NOTE: the one place the column-to-file mapping lives; never read
// inrelease_hash as "the InRelease" (an unsigned snapshot keeps its
// Release there).
func anchorHash(form AnchorForm, name string, single, release, releaseGPG *string) *string {
	switch {
	case name == "InRelease" && form == FormInline, name == "Release" && form == FormUnsigned:
		return single
	case name == "Release" && form == FormDetached:
		return release
	case name == "Release.gpg" && form == FormDetached:
		return releaseGPG
	}
	return nil
}

// SnapshotCoverage is a compact lookup result for the SPEC3 §6.1
// strict-mode predicate: per current snapshot on a given (scheme, host),
// the snapshot id and its package_coverage_complete bit. The handler
// uses this to decide whether to refuse unvouched .debs (every snapshot
// must be coverage_complete = 1) or fall through to trust-upstream and
// log unvouched_deb_passthrough_no_coverage.
type SnapshotCoverage struct {
	SnapshotID              int64
	PackageCoverageComplete bool
}

// CacheStats is the SPEC5 §10.5 cache.* numeric block: blob count
// + total bytes + url_path count + zero-refcount backlog + the
// actually-reapable subset. Sourced by both the §9.7.3 status page
// and the §9.7.6 refresher goroutine (which uses the same numbers
// to populate the acu_blobs_db_count / acu_blobs_db_total_bytes /
// acu_url_paths_tracked / acu_blobs_zero_refcount_backlog /
// acu_blobs_actually_reapable gauges).
//
// ZeroRefcountBacklog counts blobs whose refcount column has
// reached <=0 (the cheap candidate-set filter the GC starts from).
// ActuallyReapableBlobs is a strict subset that also satisfies the
// three NOT EXISTS reachability clauses RunBlobGCBatch's reap
// predicate applies (no url_path, snapshot_member, or
// suite_snapshot row references the hash). The two values diverge
// because the blob.refcount column is denormalized — only adopted
// snapshots bump it, but the GC also protects blobs reachable via
// the request-path url_path table. ActuallyReapableBlobs is the
// meaningful "how far behind is GC" signal; ZeroRefcountBacklog is
// retained for backwards compatibility with the prior gauge name.
//
// The two numeric fields that source from /proc-style filesystem
// data — pool_disk_bytes — live elsewhere; this struct is purely
// the database-derivable fields.
type CacheStats struct {
	BlobCount             int64
	TotalBytes            int64
	URLPathCount          int64
	ZeroRefcountBacklog   int64
	ActuallyReapableBlobs int64
}

// RepoCoverage is the SPEC6_5 §2.4 repo_coverage status-page payload:
// counts and architecture observations across every current snapshot's
// package_hash + snapshot_member rows.
//
// ArchitecturesSeen is the union of distinct architecture column
// values across current snapshots' package_hash rows (excluding
// empty-string arch). Includes the pseudo-arch "source" when source
// adoption is active.
//
// SnapshotsWithSources counts current snapshots having ≥ 1
// package_hash row with architecture = "source".
//
// SnapshotsWithPdiff counts current snapshots whose snapshot_member
// table contains ≥ 1 row whose path ends in "Packages.diff/Index" or
// "Sources.diff/Index" — populated regardless of whether any individual
// patch file was ever fetched (the Index member's adoption is the
// proof of pdiff coverage, per SPEC6_5 §2.4).
//
// PackageHashRowsBy{Binary,Source,Pdiff,Total} are the per-kind row
// counts: source rows are arch="source" with non-pdiff paths; pdiff
// rows live under Packages.diff/ or Sources.diff/ (compressed patch
// files); binary rows are everything else with a non-empty arch.
type RepoCoverage struct {
	ArchitecturesSeen     []string
	SnapshotsWithSources  int64
	SnapshotsWithPdiff    int64
	PackageHashRowsBinary int64
	PackageHashRowsSource int64
	PackageHashRowsPdiff  int64
	PackageHashRowsTotal  int64
}

// SuiteStats is the SPEC5 §9.7.6 suite/snapshot count block: the
// three counters the refresher goroutine derives the
// acu_suites_tracked / acu_snapshots_current / acu_snapshots_displaced
// gauges from. AdoptedTotal is "suite_snapshot rows whose
// adopted_at IS NOT NULL"; the displaced gauge is then
// AdoptedTotal - WithCurrentSnapshot. Sourced via GetSuiteStats.
type SuiteStats struct {
	Tracked             int64 // suite_freshness rows
	WithCurrentSnapshot int64 // suite_freshness rows with current_snapshot_id IS NOT NULL
	AdoptedTotal        int64 // suite_snapshot rows with adopted_at IS NOT NULL
}

// CacheSummaryEntry is one (host, architecture) bucket in the SPEC6_5
// §2.4 cache_summary.by_host[<host>].by_architecture[<arch>] payload.
//
// PackageHashCount is the number of package_hash rows for the (host,
// arch) tuple across that host's current snapshots — includes rows
// whose path has no url_path row yet (path declared but not fetched).
//
// BlobCount is the number of distinct cached blobs the (host, arch)'s
// package_hash rows resolve to via the url_path → blob join. A
// package_hash row whose url_path has no blob (or whose url_path row
// does not exist yet) contributes zero.
//
// BlobBytes is the sum of blob.size for those distinct blobs.
//
// AIDEV-NOTE: a blob referenced by multiple (host, arch) tuples is
// counted under each — this is per-tuple attribution, not a
// partitioning of total cache bytes. Operators reading the JSON should
// not expect sum-over-arches to equal cache.bytes_used.
type CacheSummaryEntry struct {
	PackageHashCount int64
	BlobCount        int64
	BlobBytes        int64
}

// HotURLPath is one row of the SPEC5 §10.5 hot_url_paths status-page
// section: a url_path row that has been recently requested. Sorted
// by (request_count DESC, last_requested_at DESC).
type HotURLPath struct {
	Host                string
	Path                string
	IsMetadata          bool
	RequestCount        int64
	LastRequestedAtUnix int64 // last_requested_at; never NULL in this slice
}

// SuiteWithAdoption embeds SuiteFreshness and adds the
// suite_snapshot.adopted_at corresponding to current_snapshot_id.
// CurrentAdoptedAt is non-nil exactly when the LEFT JOIN found a
// matching suite_snapshot row whose adopted_at is non-NULL — i.e.
// the suite has a live current adoption. Returned by
// ListSuitesWithAdoption (SPEC5 §9.7.8) for the status-page render, the
// scheduler's tick and the suite reaper (deferred minor E-40).
type SuiteWithAdoption struct {
	SuiteFreshness
	CurrentAdoptedAt *int64 // unix seconds; nil when current_snapshot_id is NULL or no matching suite_snapshot row exists
	// CurrentAnchorForm is the current snapshot's anchor_form ("" when the
	// suite has no current snapshot).
	CurrentAnchorForm string
}

// HotSetEntry is one (.deb path, declared sha256) tuple that the SPEC3
// §7.5.3 hot-set computation identified as worth proactively warming
// before the candidate snapshot's atomic flip. Path is the canonical
// .deb URL path (leading "/"); DeclaredSHA256 is the value the
// candidate snapshot's package_hash row asserts. The freshness adopter
// composes the upstream URL textually from the suite's canonical
// scheme/host plus Path.
type HotSetEntry struct {
	Path           string
	DeclaredSHA256 string
}

// CachedDeb is one .deb file cached in the pool, deduped across
// (canonical_host) rows that resolve to the same (Filename, BlobHash)
// tuple. Returned by ListCachedDebs / LookupCachedDebByName for the
// `packages list` and `packages copy` management subcommands.
//
// Hosts is the set of canonical hosts whose url_path row points at
// BlobHash for this Filename — typically one entry, but mirrors that
// share content (e.g. archive.ubuntu.com and a downstream mirror)
// collapse here. When the same .deb basename resolves to *different*
// blob hashes across hosts (rare; usually means upstream divergence),
// each distinct hash surfaces as its own CachedDeb row.
type CachedDeb struct {
	Filename  string   // basename of url_path.path, e.g. "nginx_1.18_amd64.deb"
	BlobHash  string   // sha256 hex of the pool blob
	Size      int64    // blob.size
	CreatedAt int64    // blob.created_at, unix seconds
	Hosts     []string // canonical hosts serving this (Filename, BlobHash); sorted
}
