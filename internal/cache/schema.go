// Package cache implements the SQLite + content-addressed disk pool that
// backs apt-cacher-ultra. See SPEC.md §4 for storage layout and §9.4 for
// the single-writer concurrency model.
package cache

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
)

// CurrentSchemaVersion is the schema this build of the binary creates and
// expects. Forward-only: a database tagged with a higher version is treated
// as written by a newer binary and the cache refuses to open it. SPEC §4.3,
// SPEC2 §4.3, SPEC3 §4.3, SPEC4 §4.3, flat-repositories design §6.
const CurrentSchemaVersion = 12

// backfillPackageListSummarySQL populates package_list_summary from
// package_list_entry. Used by the v11→v12 migration and raw-SQL test fixtures.
const backfillPackageListSummarySQL = `
INSERT INTO package_list_summary
  (package_list_id, canonical_scheme, canonical_host, architecture, row_count, pdiff_count)
SELECT package_list_id, canonical_scheme, canonical_host, architecture,
       count(*) AS row_count,
       sum(CASE
         WHEN path GLOB '*/Packages.diff/*' OR path GLOB '*/Sources.diff/*' THEN 1
         ELSE 0
       END) AS pdiff_count
  FROM package_list_entry
 GROUP BY package_list_id, canonical_scheme, canonical_host, architecture`

// migrations is indexed such that migrations[N] migrates the database from
// schema version N to N+1. migrations[0] (v0 → v1) creates the entire
// initial schema including the schema_version row.
var migrations = []string{
	// v0 → v1: initial schema per SPEC §4.3.
	//
	// AIDEV-NOTE: blob.hash carries a CHECK that pins it to lowercase
	// sha256 hex (length 64, [0-9a-f] only). url_path.blob_hash inherits
	// this validity through the foreign key — a malformed hash there
	// would fail FK before it could be used to construct a pool/ path,
	// guarding against path-traversal attacks via a corrupt or buggy
	// row. The Go API also calls validBlobHash() on every entry; both
	// layers must hold to defend the on-disk pool.
	`
CREATE TABLE blob (
  hash         TEXT PRIMARY KEY
                 CHECK (length(hash) = 64 AND hash NOT GLOB '*[^0-9a-f]*'),
  size         INTEGER NOT NULL,
  created_at   INTEGER NOT NULL,
  refcount     INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE url_path (
  canonical_scheme  TEXT NOT NULL,
  canonical_host    TEXT NOT NULL,
  path              TEXT NOT NULL,
  blob_hash         TEXT REFERENCES blob(hash),
  upstream_url      TEXT NOT NULL,
  is_metadata       INTEGER NOT NULL,
  last_requested_at INTEGER,
  request_count     INTEGER NOT NULL DEFAULT 0,
  last_fetched_at   INTEGER,
  upstream_etag     TEXT,
  upstream_lastmod  TEXT,
  PRIMARY KEY (canonical_scheme, canonical_host, path)
);

CREATE INDEX idx_url_path_metadata ON url_path(is_metadata);
CREATE INDEX idx_url_path_last_req ON url_path(last_requested_at);

CREATE TABLE suite_freshness (
  canonical_scheme         TEXT NOT NULL,
  canonical_host           TEXT NOT NULL,
  suite_path               TEXT NOT NULL,
  last_check_at            INTEGER,
  last_success_at          INTEGER,
  inrelease_etag           TEXT,
  inrelease_lastmod        TEXT,
  inrelease_change_seen_at INTEGER,
  PRIMARY KEY (canonical_scheme, canonical_host, suite_path)
);

CREATE TABLE schema_version (
  version INTEGER PRIMARY KEY
);
INSERT INTO schema_version VALUES (1);
`,
	// v1 → v2: Phase 2 snapshot model. Pure additive DDL (SPEC2 §4.3.2):
	//   - suite_snapshot: per-adoption header row (verified Release-text
	//     blob, etag/lastmod, optional release_gpg_hash for detached
	//     adoptions).
	//   - snapshot_member: (snapshot_id, path) → blob_hash + declared
	//     sha256. The "atomic flip" target.
	//   - package_hash: (host, .deb path, snapshot_id) → declared sha256,
	//     materialized at adoption to validate request-path .deb fetches.
	//   - suite_freshness gains current_snapshot_id pointing at the
	//     suite's adopted snapshot (NULL = pre-Phase-2 / not yet adopted).
	//
	// AIDEV-NOTE: this migration is forward-only and pure DDL — no row
	// rewrites, no behavior change. Pre-existing url_path/blob/
	// suite_freshness rows survive untouched. SPEC2 §4.3.2 "trusted-
	// until-replaced" carries the implication: existing pool blobs keep
	// serving via Phase 1 url_path lookup until/unless a §6.1 hit-path
	// or §7.5 adoption rehash promotes or rejects them.
	`
CREATE TABLE suite_snapshot (
  snapshot_id        INTEGER PRIMARY KEY AUTOINCREMENT,
  canonical_scheme   TEXT NOT NULL,
  canonical_host     TEXT NOT NULL,
  suite_path         TEXT NOT NULL,
  inrelease_hash     TEXT REFERENCES blob(hash),
  inrelease_etag     TEXT,
  inrelease_lastmod  TEXT,
  release_hash       TEXT REFERENCES blob(hash),
  release_gpg_hash   TEXT REFERENCES blob(hash),
  created_at         INTEGER NOT NULL,
  adopted_at         INTEGER,
  -- Exactly one of (inrelease_hash) or (release_hash AND release_gpg_hash)
  -- must be populated. Uses IS NULL / IS NOT NULL exclusively, which are
  -- not subject to the 3VL pitfalls of equality across NULLs. Without
  -- this CHECK, an all-NULL row would slip through (and even bypass the
  -- COALESCE-based UNIQUE index, since COALESCE(NULL, NULL) = NULL and
  -- SQLite treats NULLs as distinct for UNIQUE purposes).
  CHECK (
    (inrelease_hash IS NOT NULL AND release_hash IS NULL AND release_gpg_hash IS NULL)
    OR
    (inrelease_hash IS NULL AND release_hash IS NOT NULL AND release_gpg_hash IS NOT NULL)
  )
);

CREATE INDEX idx_suite_snapshot_suite
  ON suite_snapshot(canonical_scheme, canonical_host, suite_path);

CREATE UNIQUE INDEX idx_suite_snapshot_natural
  ON suite_snapshot(canonical_scheme, canonical_host, suite_path,
                    COALESCE(inrelease_hash, release_hash));

CREATE TABLE snapshot_member (
  snapshot_id      INTEGER NOT NULL REFERENCES suite_snapshot(snapshot_id),
  path             TEXT NOT NULL,
  blob_hash        TEXT NOT NULL REFERENCES blob(hash),
  declared_sha256  TEXT NOT NULL
                     CHECK (length(declared_sha256) = 64
                            AND declared_sha256 NOT GLOB '*[^0-9a-f]*'),
  PRIMARY KEY (snapshot_id, path)
);

CREATE INDEX idx_snapshot_member_blob
  ON snapshot_member(blob_hash);

CREATE TABLE package_hash (
  canonical_scheme TEXT NOT NULL,
  canonical_host   TEXT NOT NULL,
  path             TEXT NOT NULL,
  declared_sha256  TEXT NOT NULL
                     CHECK (length(declared_sha256) = 64
                            AND declared_sha256 NOT GLOB '*[^0-9a-f]*'),
  snapshot_id      INTEGER NOT NULL REFERENCES suite_snapshot(snapshot_id),
  PRIMARY KEY (canonical_scheme, canonical_host, path, snapshot_id)
);

CREATE INDEX idx_package_hash_snapshot
  ON package_hash(snapshot_id);

ALTER TABLE suite_freshness
  ADD COLUMN current_snapshot_id INTEGER REFERENCES suite_snapshot(snapshot_id);
`,
	// v2 → v3: Phase 3 hot-package proactive refresh + opt-in strict-mode
	// proof column. SPEC3 §4.3.2.
	//
	// Pure additive DDL:
	//   - package_hash gains binary (Package, Architecture) so Phase 3
	//     hot-set matching can JOIN across snapshots by package identity
	//     (SPEC3 §7.5.3 Stage 1/2). Pre-v3 rows default to empty strings;
	//     the hot-set query filters them out explicitly.
	//   - idx_package_hash_pkg_arch covers Stage 2: the (scheme, host,
	//     snapshot_id, package_name, architecture) tuple used to resolve
	//     hot pairs to candidate-snapshot paths in O(log N). snapshot_id
	//     leads name+arch in the trailing tuple because the same
	//     (Package, Arch) pair appears across many snapshots over time.
	//   - suite_snapshot.package_coverage_complete is the per-snapshot
	//     proof strict mode (§6.1) keys on. Pre-v3 rows default to 0
	//     (unverified); strict mode for those hosts falls through to
	//     trust-upstream until a v3-populated snapshot adopts.
	//
	// AIDEV-NOTE: this migration is forward-only and pure DDL. ALTER ADD
	// COLUMN is O(1) — SQLite stores the new defaults implicitly. The
	// CREATE INDEX scans existing package_hash rows: sub-second for typical
	// caches, tens of seconds for very large ones. Operators with
	// long-running deployments should expect the v2→v3 startup to block
	// until the index build finishes; the schema_migrating Info line at
	// migrate() entry tells journal-driven deploy scripting which
	// from→to is in flight.
	`
ALTER TABLE package_hash ADD COLUMN package_name TEXT NOT NULL DEFAULT '';
ALTER TABLE package_hash ADD COLUMN architecture TEXT NOT NULL DEFAULT '';

CREATE INDEX idx_package_hash_pkg_arch
  ON package_hash(canonical_scheme, canonical_host,
                  snapshot_id, package_name, architecture);

ALTER TABLE suite_snapshot
  ADD COLUMN package_coverage_complete INTEGER NOT NULL DEFAULT 0
    CHECK (package_coverage_complete IN (0, 1));
`,
	// v3 → v4: Phase 4 GC subsystem schema delta. SPEC4 §4.3.2.
	//
	// Pure additive DDL plus two backfill UPDATEs:
	//   - blob.refcount_zeroed_at: the "since refcount reached 0" grace
	//     clock for blob GC (§9.6.2 reap predicate). Backfilled to
	//     created_at on rows already at refcount <= 0 — conservative
	//     (might reap one grace too soon, never one too late).
	//   - suite_snapshot.heartbeat_at: adoption-candidate liveness clock
	//     for snapshot GC (§9.6.3 sub-job A). Backfilled to created_at
	//     on every row; pre-v4 candidate rows are by definition orphans
	//     (the previous process is gone), so the next tick reaps them
	//     after the heartbeat-stale grace.
	//   - idx_blob_gc: partial covering index for the blob GC SELECT.
	//     The (refcount_zeroed_at, hash, size) column list serves the
	//     ORDER BY refcount_zeroed_at + lets SQLite emit hash and size
	//     directly from the index. The partial WHERE refcount <= 0
	//     keeps the index small (steady-state candidate set is tiny).
	//   - idx_url_path_blob: partial index on url_path(blob_hash)
	//     required by the blob GC NOT EXISTS subquery — without it,
	//     each candidate triggers a full url_path scan.
	//
	// AIDEV-NOTE: forward-only and atomic per the framework. Index
	// builds scan the underlying tables once each — sub-minute on
	// healthy fs even for million-row caches; minutes on long-running
	// caches with accumulated GC backlog. The migration is startup-
	// blocking. The schema_migrating Info line at migrate() entry
	// pairs with the schema migrated success line, giving operators
	// a journal pair to script the maintenance window against.
	`
ALTER TABLE blob           ADD COLUMN refcount_zeroed_at INTEGER;
ALTER TABLE suite_snapshot ADD COLUMN heartbeat_at       INTEGER;

UPDATE blob
   SET refcount_zeroed_at = created_at
 WHERE refcount <= 0;

UPDATE suite_snapshot
   SET heartbeat_at = created_at
 WHERE heartbeat_at IS NULL;

CREATE INDEX idx_blob_gc
  ON blob(refcount_zeroed_at, hash, size)
 WHERE refcount <= 0;

CREATE INDEX idx_url_path_blob
  ON url_path(blob_hash)
 WHERE blob_hash IS NOT NULL;
`,
	// v4 → v5: snapshot_skipped_member — the SPEC6_7 record of Release
	// members an adoption declared but did not fetch (4xx publication
	// artifacts, optional-member integrity skips). Pure additive DDL.
	//
	// The repair pass (SPEC6_7 §3) re-attempts rows whose reason is
	// 'optional_member_integrity' on freshness ticks; on success the
	// member is promoted into snapshot_member and its row here is
	// deleted. Rows die with their snapshot (snapshot-GC cascade).
	//
	// AIDEV-NOTE: declared_sha256 carries the same lowercase-hex CHECK
	// as blob.hash / snapshot_member.declared_sha256 — it is the trust
	// anchor a later repair fetch validates against, so a malformed
	// value must fail at the DB layer too, not just in Go.
	`
CREATE TABLE snapshot_skipped_member (
  snapshot_id      INTEGER NOT NULL REFERENCES suite_snapshot(snapshot_id),
  path             TEXT NOT NULL,
  declared_sha256  TEXT NOT NULL
                     CHECK (length(declared_sha256) = 64
                            AND declared_sha256 NOT GLOB '*[^0-9a-f]*'),
  size             INTEGER NOT NULL,
  reason           TEXT NOT NULL,
  detail           TEXT,
  skipped_at       INTEGER NOT NULL,
  retry_count      INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (snapshot_id, path)
);
`,
	// v5 → v6: version-aware retention (SPEC: version-aware-retention design).
	// Pure additive DDL, forward-only.
	//
	//   - package_hash.version: the Debian Version: string parsed from the
	//     binary Packages stanza. The retention mirror rule ranks the
	//     distinct versions of a (package_name, architecture) per suite and
	//     keeps the newest N (retention.max_versions_per_package). Existing
	//     rows default to '' — the "non-binary or pre-migration" marker; the
	//     mirror rule only applies to non-empty versions, so empty-version
	//     rows fall through to the existing snapshot-reference guard. Post-v6
	//     binary rows are guaranteed non-empty by the adoption builder.
	//   - url_path.dropped_at: the hold-grace clock. The url_path GC pass
	//     lazily stamps it when a row first fails both the recency and mirror
	//     guards, clears it when the row re-qualifies, and reaps the row once
	//     now - dropped_at >= hold_packages.window. NULL means "currently
	//     retained / not yet observed failing".
	//
	// AIDEV-NOTE: no backfill — the existing leak is reclaimed operationally
	// (wipe+rebuild or gradual re-adoption), not by ranging empty-version
	// rows. See the design doc §6.
	`
ALTER TABLE package_hash ADD COLUMN version    TEXT NOT NULL DEFAULT '';
ALTER TABLE url_path     ADD COLUMN dropped_at INTEGER;
`,
	// v6 → v7: flat repositories and suite lifecycle (design spec
	// 2026-09-27 §6). Additive DDL; backfills that need "now" run in the
	// Go step (migrationGoSteps[6]) so no SQL reads SQLite's clock.
	//
	// AIDEV-NOTE: suite_freshness.last_requested_at is the SUITE's
	// client-interest stamp, distinct from url_path.last_requested_at.
	// suite_snapshot.inrelease_hash is the single-anchor blob for both the
	// inline and the unsigned form; anchor_form says which file it is.
	// The trigger REJECTS a row without anchor_form (fail closed: a
	// guessed form could turn an unsigned snapshot into a vouching one),
	// and RAISE(ABORT) also defeats INSERT OR IGNORE. Every insert —
	// production and test fixtures — names its form.
	//
	// AIDEV-NOTE: the backfilled 'inline' is provisional for pre-v7 rows:
	// some hold a plain-text or R-1-polluted envelope. They wait in
	// legacy_trust_audit, which the startup audit drains before anything
	// serves (spec §6.1). No signed-seen marker is written here.
	`
ALTER TABLE suite_freshness ADD COLUMN last_requested_at      INTEGER;
ALTER TABLE suite_freshness ADD COLUMN adoption_fail_hash     TEXT;
ALTER TABLE suite_freshness ADD COLUMN adoption_fail_reason   TEXT;
ALTER TABLE suite_freshness ADD COLUMN adoption_fail_count    INTEGER NOT NULL DEFAULT 0;
ALTER TABLE suite_freshness ADD COLUMN adoption_fail_first_at INTEGER;
ALTER TABLE suite_freshness ADD COLUMN adoption_fail_last_at  INTEGER;
ALTER TABLE suite_freshness ADD COLUMN adoption_next_retry_at INTEGER;
ALTER TABLE suite_freshness ADD COLUMN adoption_fail_etag     TEXT;
ALTER TABLE suite_freshness ADD COLUMN adoption_fail_lastmod  TEXT;
ALTER TABLE suite_freshness ADD COLUMN check_fail_count       INTEGER NOT NULL DEFAULT 0;

ALTER TABLE suite_snapshot ADD COLUMN anchor_form TEXT NOT NULL DEFAULT ''
  CHECK (anchor_form IN ('', 'inline', 'detached', 'unsigned'));
ALTER TABLE suite_snapshot ADD COLUMN release_date INTEGER;
ALTER TABLE suite_snapshot ADD COLUMN retired_at   INTEGER;
UPDATE suite_snapshot
   SET anchor_form = CASE WHEN inrelease_hash IS NOT NULL THEN 'inline' ELSE 'detached' END;
CREATE TRIGGER suite_snapshot_anchor_form_required
BEFORE INSERT ON suite_snapshot
WHEN NEW.anchor_form = ''
BEGIN
  SELECT RAISE(ABORT, 'suite_snapshot.anchor_form required');
END;

DROP INDEX idx_suite_snapshot_natural;
CREATE UNIQUE INDEX idx_suite_snapshot_natural_v7
  ON suite_snapshot(canonical_scheme, canonical_host, suite_path,
                    COALESCE(inrelease_hash, release_hash), anchor_form)
  WHERE retired_at IS NULL;

ALTER TABLE package_hash ADD COLUMN flat_filename TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_package_hash_flat_filename
  ON package_hash(canonical_scheme, canonical_host, flat_filename)
  WHERE flat_filename <> '';

CREATE TABLE suite_signed_seen (
  canonical_scheme TEXT NOT NULL,
  canonical_host   TEXT NOT NULL,
  base             TEXT NOT NULL,
  last_seen_at     INTEGER NOT NULL,
  PRIMARY KEY (canonical_scheme, canonical_host, base)
);

-- Every adopted pre-v7 snapshot awaits the startup legacy trust audit
-- (design spec §6.1; freshness.RunLegacyTrustAudit drains it). Never-
-- adopted candidates are inert and their anchors unpinned: not queued.
CREATE TABLE legacy_trust_audit (
  snapshot_id INTEGER PRIMARY KEY
);
INSERT INTO legacy_trust_audit (snapshot_id)
  SELECT snapshot_id FROM suite_snapshot WHERE adopted_at IS NOT NULL;
`,
	// v7 → v8: URL-specific HTTP dates and legacy refresh publication fence.
	`
ALTER TABLE suite_freshness ADD COLUMN metadata_generation INTEGER NOT NULL DEFAULT 0;
CREATE TABLE metadata_clock (id INTEGER PRIMARY KEY CHECK (id = 1), generation INTEGER NOT NULL);
INSERT INTO metadata_clock VALUES (1, 0);
CREATE TRIGGER suite_metadata_generation AFTER INSERT ON suite_freshness BEGIN
  UPDATE metadata_clock SET generation = generation + 1 WHERE id = 1;
  UPDATE suite_freshness SET metadata_generation = (SELECT generation FROM metadata_clock WHERE id = 1)
    WHERE rowid = NEW.rowid;
END;
CREATE TABLE representation_metadata (
  canonical_scheme TEXT NOT NULL,
  canonical_host TEXT NOT NULL,
  path TEXT NOT NULL,
  blob_hash TEXT NOT NULL REFERENCES blob(hash) ON DELETE CASCADE,
  last_modified TEXT NOT NULL,
  observed_at INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (canonical_scheme, canonical_host, path, blob_hash)
);
CREATE INDEX idx_representation_blob ON representation_metadata(blob_hash);
CREATE INDEX idx_representation_observed ON representation_metadata(observed_at);
INSERT OR IGNORE INTO representation_metadata (canonical_scheme, canonical_host, path, blob_hash, last_modified)
  SELECT canonical_scheme, canonical_host, path, blob_hash, upstream_lastmod
  FROM url_path WHERE blob_hash IS NOT NULL AND upstream_lastmod IS NOT NULL;
INSERT OR IGNORE INTO representation_metadata (canonical_scheme, canonical_host, path, blob_hash, last_modified)
  SELECT canonical_scheme, canonical_host,
         suite_path || CASE WHEN anchor_form = 'inline' THEN '/InRelease' ELSE '/Release' END,
         COALESCE(inrelease_hash, release_hash), inrelease_lastmod
  FROM suite_snapshot WHERE inrelease_lastmod IS NOT NULL;
`,
	// v8 → v9: constant-size anonymous usage totals, independent of cache GC.
	`
CREATE TABLE usage_totals (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  since_unixtime INTEGER NOT NULL CHECK (since_unixtime > 0),
  fetched_bytes INTEGER NOT NULL CHECK (fetched_bytes >= 0),
  served_bytes INTEGER NOT NULL CHECK (served_bytes >= 0),
  cache_hit_bytes INTEGER NOT NULL CHECK (cache_hit_bytes BETWEEN 0 AND served_bytes),
  requests INTEGER NOT NULL CHECK (requests >= 0),
  cache_hit_requests INTEGER NOT NULL CHECK (cache_hit_requests BETWEEN 0 AND requests),
  fetch_nanoseconds INTEGER NOT NULL CHECK (fetch_nanoseconds >= 0),
  serve_nanoseconds INTEGER NOT NULL CHECK (serve_nanoseconds >= 0)
);
`,
	// v9 → v10: client interest survives package version and snapshot GC.
	`
CREATE TABLE hot_package (
  canonical_scheme TEXT NOT NULL,
  canonical_host TEXT NOT NULL,
  suite_path TEXT NOT NULL,
  package_name TEXT NOT NULL CHECK (package_name <> ''),
  architecture TEXT NOT NULL CHECK (architecture <> ''),
  last_requested_at INTEGER NOT NULL,
  PRIMARY KEY (canonical_scheme, canonical_host, suite_path, package_name, architecture),
  FOREIGN KEY (canonical_scheme, canonical_host, suite_path)
    REFERENCES suite_freshness(canonical_scheme, canonical_host, suite_path) ON DELETE CASCADE
);
INSERT INTO hot_package (canonical_scheme, canonical_host, suite_path, package_name, architecture, last_requested_at)
SELECT ph.canonical_scheme, ph.canonical_host, s.suite_path,
       ph.package_name, ph.architecture, MAX(u.last_requested_at)
  FROM url_path u JOIN package_hash ph
    ON ph.canonical_scheme = u.canonical_scheme AND ph.canonical_host = u.canonical_host
   AND ph.path = u.path AND ph.declared_sha256 = u.blob_hash
  JOIN suite_snapshot s ON s.snapshot_id = ph.snapshot_id
  JOIN suite_freshness sf ON sf.canonical_scheme = s.canonical_scheme
   AND sf.canonical_host = s.canonical_host AND sf.suite_path = s.suite_path
 WHERE u.last_requested_at IS NOT NULL AND ph.package_name <> '' AND ph.architecture <> ''
   AND s.adopted_at IS NOT NULL
 GROUP BY ph.canonical_scheme, ph.canonical_host, s.suite_path, ph.package_name, ph.architecture
 ON CONFLICT(canonical_scheme, canonical_host, suite_path, package_name, architecture)
 DO UPDATE SET last_requested_at = MAX(hot_package.last_requested_at, excluded.last_requested_at);
CREATE TRIGGER hot_package_insert AFTER INSERT ON url_path
 WHEN NEW.last_requested_at IS NOT NULL
 BEGIN
INSERT INTO hot_package (canonical_scheme, canonical_host, suite_path, package_name, architecture, last_requested_at)
SELECT ph.canonical_scheme, ph.canonical_host, s.suite_path,
       ph.package_name, ph.architecture, MAX(u.last_requested_at)
  FROM url_path u JOIN package_hash ph
    ON ph.canonical_scheme = u.canonical_scheme AND ph.canonical_host = u.canonical_host
   AND ph.path = u.path AND ph.declared_sha256 = u.blob_hash
  JOIN suite_snapshot s ON s.snapshot_id = ph.snapshot_id
  JOIN suite_freshness sf ON sf.canonical_scheme = s.canonical_scheme
   AND sf.canonical_host = s.canonical_host AND sf.suite_path = s.suite_path
 WHERE u.last_requested_at IS NOT NULL AND ph.package_name <> '' AND ph.architecture <> ''
   AND s.adopted_at IS NOT NULL
   AND u.canonical_scheme = NEW.canonical_scheme AND u.canonical_host = NEW.canonical_host AND u.path = NEW.path
 GROUP BY ph.canonical_scheme, ph.canonical_host, s.suite_path, ph.package_name, ph.architecture
 ON CONFLICT(canonical_scheme, canonical_host, suite_path, package_name, architecture)
 DO UPDATE SET last_requested_at = MAX(hot_package.last_requested_at, excluded.last_requested_at);
 END;
CREATE TRIGGER hot_package_touch AFTER UPDATE OF last_requested_at ON url_path
 WHEN NEW.last_requested_at IS NOT NULL
 BEGIN
INSERT INTO hot_package (canonical_scheme, canonical_host, suite_path, package_name, architecture, last_requested_at)
SELECT ph.canonical_scheme, ph.canonical_host, s.suite_path,
       ph.package_name, ph.architecture, MAX(u.last_requested_at)
  FROM url_path u JOIN package_hash ph
    ON ph.canonical_scheme = u.canonical_scheme AND ph.canonical_host = u.canonical_host
   AND ph.path = u.path AND ph.declared_sha256 = u.blob_hash
  JOIN suite_snapshot s ON s.snapshot_id = ph.snapshot_id
  JOIN suite_freshness sf ON sf.canonical_scheme = s.canonical_scheme
   AND sf.canonical_host = s.canonical_host AND sf.suite_path = s.suite_path
 WHERE u.last_requested_at IS NOT NULL AND ph.package_name <> '' AND ph.architecture <> ''
   AND s.adopted_at IS NOT NULL
   AND u.canonical_scheme = NEW.canonical_scheme AND u.canonical_host = NEW.canonical_host AND u.path = NEW.path
 GROUP BY ph.canonical_scheme, ph.canonical_host, s.suite_path, ph.package_name, ph.architecture
 ON CONFLICT(canonical_scheme, canonical_host, suite_path, package_name, architecture)
 DO UPDATE SET last_requested_at = MAX(hot_package.last_requested_at, excluded.last_requested_at);
 END;
`,
	// v10 → v11: one package list per suite (the package-list design,
	// docs/superpowers/specs/2026-11-18-package-list-per-suite-design.md).
	//   - package_list: a list's identity, never reused, not tied to a
	//     snapshot. suite_freshness.package_list_id names a suite's live
	//     list (NULL: none, as for a suite with no current snapshot or an
	//     unsigned one); a list no suite names is garbage for GC.
	//   - package_list_entry: package_hash's columns with the list in place
	//     of the snapshot. Only the current signed snapshots' rows are
	//     copied: no reader could see any other.
	//   - suite_freshness.package_list_generation: bumped by every writer
	//     of the suite's list, in its own transaction; the adoption commit
	//     applies a difference only to the list and generation it was
	//     computed against.
	//   - the hot_package triggers read the lists; package_hash is dropped,
	//     so a reader that was missed fails instead of answering wrong.
	//
	// AIDEV-NOTE: a migrated list takes its suite's current snapshot id as
	// its id (unique per suite; AUTOINCREMENT continues above the highest).
	// The joins on the suite's own key do two jobs. A list is given only to
	// the suite the snapshot belongs to, as declaredExactSQL always read it
	// (design review M-2), so the unique index below cannot fail. And only
	// rows whose scheme and host are the suite's are copied, so the new
	// primary key (list, path) cannot fail: every writer has always taken
	// both from the suite (buildPackageHashes, buildSourceHashes,
	// buildPdiffHashes). TestMigrationV11_OddRows pins both. The copy runs
	// before the index builds: measured on a 1.16M-row production database,
	// 292,712 rows copied, 8 to 11 s in all with the drop
	// (the plan, "Measured before planning").
	`
CREATE TABLE package_list (
  package_list_id INTEGER PRIMARY KEY AUTOINCREMENT
);
CREATE TABLE package_list_entry (
  package_list_id  INTEGER NOT NULL REFERENCES package_list(package_list_id),
  canonical_scheme TEXT NOT NULL,
  canonical_host   TEXT NOT NULL,
  path             TEXT NOT NULL,
  declared_sha256  TEXT NOT NULL
                     CHECK (length(declared_sha256) = 64
                            AND declared_sha256 NOT GLOB '*[^0-9a-f]*'),
  package_name     TEXT NOT NULL DEFAULT '',
  architecture     TEXT NOT NULL DEFAULT '',
  version          TEXT NOT NULL DEFAULT '',
  flat_filename    TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (package_list_id, path)
);
ALTER TABLE suite_freshness ADD COLUMN package_list_id INTEGER
  REFERENCES package_list(package_list_id);
ALTER TABLE suite_freshness ADD COLUMN package_list_generation INTEGER NOT NULL DEFAULT 0;
INSERT INTO package_list (package_list_id)
SELECT sf.current_snapshot_id
  FROM suite_freshness sf
  JOIN suite_snapshot ss ON ss.snapshot_id      = sf.current_snapshot_id
                        AND ss.canonical_scheme = sf.canonical_scheme
                        AND ss.canonical_host   = sf.canonical_host
                        AND ss.suite_path       = sf.suite_path
 WHERE ss.anchor_form <> 'unsigned';
UPDATE suite_freshness SET package_list_id = current_snapshot_id
 WHERE EXISTS (SELECT 1 FROM suite_snapshot ss
                WHERE ss.snapshot_id      = suite_freshness.current_snapshot_id
                  AND ss.canonical_scheme = suite_freshness.canonical_scheme
                  AND ss.canonical_host   = suite_freshness.canonical_host
                  AND ss.suite_path       = suite_freshness.suite_path
                  AND ss.anchor_form     <> 'unsigned');
CREATE UNIQUE INDEX idx_suite_freshness_package_list
  ON suite_freshness(package_list_id) WHERE package_list_id IS NOT NULL;
INSERT INTO package_list_entry
  (package_list_id, canonical_scheme, canonical_host, path, declared_sha256,
   package_name, architecture, version, flat_filename)
SELECT sf.package_list_id, p.canonical_scheme, p.canonical_host, p.path, p.declared_sha256,
       p.package_name, p.architecture, p.version, p.flat_filename
  FROM suite_freshness sf
 CROSS JOIN package_hash p
    ON p.canonical_scheme = sf.canonical_scheme
   AND p.canonical_host   = sf.canonical_host
   AND p.snapshot_id      = sf.package_list_id
 ORDER BY sf.package_list_id, p.path;
CREATE INDEX idx_package_list_entry_path
  ON package_list_entry(canonical_scheme, canonical_host, path);
CREATE INDEX idx_package_list_entry_pkg
  ON package_list_entry(package_list_id, package_name, architecture);
CREATE INDEX idx_package_list_entry_flat
  ON package_list_entry(canonical_scheme, canonical_host, flat_filename)
  WHERE flat_filename <> '';
DROP TRIGGER hot_package_insert;
DROP TRIGGER hot_package_touch;
CREATE TRIGGER hot_package_insert AFTER INSERT ON url_path
 WHEN NEW.last_requested_at IS NOT NULL
 BEGIN
INSERT INTO hot_package (canonical_scheme, canonical_host, suite_path, package_name, architecture, last_requested_at)
SELECT sf.canonical_scheme, sf.canonical_host, sf.suite_path,
       e.package_name, e.architecture, MAX(u.last_requested_at)
  FROM url_path u JOIN package_list_entry e
    ON e.canonical_scheme = u.canonical_scheme AND e.canonical_host = u.canonical_host
   AND e.path = u.path AND e.declared_sha256 = u.blob_hash
  JOIN suite_freshness sf ON sf.package_list_id = e.package_list_id
 WHERE u.last_requested_at IS NOT NULL AND e.package_name <> '' AND e.architecture <> ''
   AND u.canonical_scheme = NEW.canonical_scheme AND u.canonical_host = NEW.canonical_host AND u.path = NEW.path
 GROUP BY sf.canonical_scheme, sf.canonical_host, sf.suite_path, e.package_name, e.architecture
 ON CONFLICT(canonical_scheme, canonical_host, suite_path, package_name, architecture)
 DO UPDATE SET last_requested_at = MAX(hot_package.last_requested_at, excluded.last_requested_at);
 END;
CREATE TRIGGER hot_package_touch AFTER UPDATE OF last_requested_at ON url_path
 WHEN NEW.last_requested_at IS NOT NULL
 BEGIN
INSERT INTO hot_package (canonical_scheme, canonical_host, suite_path, package_name, architecture, last_requested_at)
SELECT sf.canonical_scheme, sf.canonical_host, sf.suite_path,
       e.package_name, e.architecture, MAX(u.last_requested_at)
  FROM url_path u JOIN package_list_entry e
    ON e.canonical_scheme = u.canonical_scheme AND e.canonical_host = u.canonical_host
   AND e.path = u.path AND e.declared_sha256 = u.blob_hash
  JOIN suite_freshness sf ON sf.package_list_id = e.package_list_id
 WHERE u.last_requested_at IS NOT NULL AND e.package_name <> '' AND e.architecture <> ''
   AND u.canonical_scheme = NEW.canonical_scheme AND u.canonical_host = NEW.canonical_host AND u.path = NEW.path
 GROUP BY sf.canonical_scheme, sf.canonical_host, sf.suite_path, e.package_name, e.architecture
 ON CONFLICT(canonical_scheme, canonical_host, suite_path, package_name, architecture)
 DO UPDATE SET last_requested_at = MAX(hot_package.last_requested_at, excluded.last_requested_at);
 END;
DROP TABLE package_hash;
`,
	// v11 → v12: per-list summary counts for the admin aggregate queries
	// (GetRepoCoverage and GetCacheSummaryByHostArch, issue #41).
	//   - package_list_summary: one row per (package_list_id, canonical_scheme,
	//     canonical_host, architecture) present in package_list_entry, holding
	//     its total row_count and case-sensitive pdiff_count.
	//   - Maintained in Go by every writer of package_list_entry
	//     (writePackageListTx, applyPackageListDiffTx, insertPackageHashTx)
	//     with zero per-row trigger overhead on bulk writes or GC chunk
	//     deletes; ON DELETE CASCADE removes a list's summary rows when
	//     RunPackageListGCChunk deletes its package_list header.
	//   - Backfilled once here from existing package_list_entry rows so
	//     repoCoverageRowsSQL and cacheSummaryCountsSQL read tens–hundreds of
	//     summary rows instead of scanning and external-sorting the full
	//     package_list_entry catalog.
	`
CREATE TABLE package_list_summary (
  package_list_id  INTEGER NOT NULL REFERENCES package_list(package_list_id) ON DELETE CASCADE,
  canonical_scheme TEXT NOT NULL,
  canonical_host   TEXT NOT NULL,
  architecture     TEXT NOT NULL,
  row_count        INTEGER NOT NULL CHECK (row_count > 0),
  pdiff_count      INTEGER NOT NULL CHECK (pdiff_count >= 0 AND pdiff_count <= row_count),
  PRIMARY KEY (package_list_id, canonical_scheme, canonical_host, architecture)
);
` + backfillPackageListSummarySQL + `;
`,
}

// migrationGoSteps holds optional Go code run inside migrations[from]'s
// transaction, after its SQL and before the version bump, with
// now = nowUnix(). Used for backfills that need the current time
// (production SQL must not read SQLite's clock — see
// TestNoSQLiteClockFunctionsInProductionCode). A failing step rolls the
// whole migration back.
var migrationGoSteps = map[int]func(ctx context.Context, tx *sql.Tx, now int64) error{
	6: migrateV7Backfill,
}

// interestWindowSeconds is the spec C4 eager-adoption interest window
// (7 days); the v7 backfill uses the same constant for suites with no
// client anchor stamp.
const interestWindowSeconds = 7 * 24 * 60 * 60

func migrateV7Backfill(ctx context.Context, tx *sql.Tx, now int64) error {
	if _, err := tx.ExecContext(ctx, `
UPDATE suite_freshness SET last_requested_at = COALESCE(
  (SELECT MAX(u.last_requested_at) FROM url_path u
    WHERE u.canonical_scheme = suite_freshness.canonical_scheme
      AND u.canonical_host   = suite_freshness.canonical_host
      AND u.path IN (suite_freshness.suite_path || '/InRelease',
                     suite_freshness.suite_path || '/Release')),
  ?)`, now-interestWindowSeconds); err != nil {
		return fmt.Errorf("backfill last_requested_at: %w", err)
	}
	// Signed-seen markers are NOT backfilled here: "adopted" is not
	// "signed", and the evidence lives in pool files (spec §6.1). The
	// startup legacy trust audit writes them.
	return nil
}

// migrate brings the database forward to CurrentSchemaVersion. It is safe
// to call on a fresh, partially-migrated, or already-current database.
//
// SPEC §10: emits a structured log line per applied migration so an
// operator watching the journal during a deploy sees exactly what
// happened on first contact with an old DB.
func migrate(ctx context.Context, db *sql.DB, logger *slog.Logger) error {
	current, err := readSchemaVersion(ctx, db)
	if err != nil {
		return fmt.Errorf("read schema_version: %w", err)
	}
	if current > CurrentSchemaVersion {
		return fmt.Errorf("database schema version %d is newer than this binary supports (%d); refusing to downgrade",
			current, CurrentSchemaVersion)
	}
	if current == CurrentSchemaVersion {
		logger.Debug("schema current", "version", current)
		return nil
	}
	for v := current; v < CurrentSchemaVersion; v++ {
		// schema_migrating Info pairs with the existing "schema migrated"
		// line on success, giving operators a journal pair (start/end) to
		// wait on during a deploy. SPEC3 §4.3.2: the v2→v3 index build
		// scans existing package_hash rows and may take tens of seconds
		// on large caches; the start line is what an `until` loop waits
		// for before timing the maintenance window.
		logger.Info("schema_migrating", "from", v, "to", v+1)
		if err := applyMigration(ctx, db, v); err != nil {
			return fmt.Errorf("migration %d→%d: %w", v, v+1, err)
		}
		logger.Info("schema migrated", "from", v, "to", v+1)
	}
	return nil
}

// readSchemaVersion returns 0 when the schema_version table is absent
// (a fresh database). Distinguishes "table missing" from real errors —
// corruption, I/O failure, or a cancelled context must NOT be silently
// treated as a fresh DB, because that would set off a doomed migration
// against an already-broken store.
func readSchemaVersion(ctx context.Context, db *sql.DB) (int, error) {
	// AIDEV-NOTE: probe sqlite_master rather than catching the
	// "no such table" error string. Driver-level error messages are not
	// part of the API contract; sqlite_master is.
	var name string
	err := db.QueryRowContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'schema_version'`,
	).Scan(&name)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return 0, nil // fresh DB — migration[0] will create the table
	case err != nil:
		return 0, fmt.Errorf("probe schema_version table: %w", err)
	}

	var v int
	err = db.QueryRowContext(ctx, `SELECT version FROM schema_version`).Scan(&v)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// Table exists but no row — interrupted migration. Treat as v0
		// and let migration[0] repopulate. The INSERT in migration[0]
		// is the only writer of this row in v1.
		return 0, nil
	case err != nil:
		return 0, fmt.Errorf("read schema_version row: %w", err)
	}
	return v, nil
}

// applyMigration runs migrations[from], then migrationGoSteps[from] if
// one is registered, inside a single transaction.
func applyMigration(ctx context.Context, db *sql.DB, from int) error {
	if from < 0 || from >= len(migrations) {
		return fmt.Errorf("no migration registered for version %d", from)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, migrations[from]); err != nil {
		return err
	}
	if step, ok := migrationGoSteps[from]; ok {
		if err := step(ctx, tx, nowUnix()); err != nil {
			return fmt.Errorf("migration %d go step: %w", from, err)
		}
	}
	// migrations[0] inserts the schema_version row itself; for later
	// versions this UPDATE is the source of truth.
	if from > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE schema_version SET version = ?`, from+1); err != nil {
			return err
		}
	}
	return tx.Commit()
}
