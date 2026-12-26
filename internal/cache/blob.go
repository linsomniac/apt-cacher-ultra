package cache

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// poolTouchPruneThreshold triggers opportunistic pruning of stale
	// un-committed touch entries in a shard so aborted fetches that never
	// reach PutBlob cannot grow shard.touches without bound.
	poolTouchPruneThreshold = 64

	// poolTouchPruneIntervalSeconds rate-limits full-shard prune scans in
	// recordBlobTouchLocked so bursty Finalize loops stay O(1) amortized.
	poolTouchPruneIntervalSeconds = 60

	// poolTouchMaxAgeSeconds is the fallback retention window (1 hour) used
	// when pruning a shard outside UnlinkReapedBlob.
	poolTouchMaxAgeSeconds = 3600
)

type blobTouch struct {
	seq uint64
	at  int64
}

type poolShard struct {
	mu              sync.Mutex
	touches         map[string]blobTouch
	lastPrune       int64
	lastUnlinkPrune int64
}

// poolShardFor returns the shard guarding hash's pool/<hash[:2]>/<hash>
// path. Caller must have validated hash via validBlobHash first.
func (c *Cache) poolShardFor(hash string) *poolShard {
	return &c.poolShards[hexNibble(hash[0])<<4|hexNibble(hash[1])]
}

func hexNibble(b byte) byte {
	if b >= '0' && b <= '9' {
		return b - '0'
	}
	return b - 'a' + 10
}

// recordBlobTouchLocked stamps hash as recently written or pinned for reuse
// under shard.mu. Caller must hold shard.mu and have validated hash.
func (c *Cache) recordBlobTouchLocked(shard *poolShard, hash string, now int64) {
	if shard.touches == nil {
		shard.touches = make(map[string]blobTouch)
	} else if len(shard.touches) >= poolTouchPruneThreshold &&
		(now-shard.lastPrune >= poolTouchPruneIntervalSeconds || now < shard.lastPrune) {
		cutoff := now - poolTouchMaxAgeSeconds
		for k, v := range shard.touches {
			if v.at < cutoff {
				delete(shard.touches, k)
			}
		}
		shard.lastPrune = now
	}
	shard.touches[hash] = blobTouch{
		seq: c.poolTouchSeq.Add(1),
		at:  now,
	}
}

// clearBlobTouchUpTo removes hash's in-memory touch once PutBlob has
// committed the blob row in SQLite, provided no newer Finalize/TouchPoolBlob
// occurred after maxSeq. Once PutBlob commits, SQLite's blob row (checked via
// HashKnown inside UnlinkReapedBlob) protects the pool file from a racing
// post-COMMIT unlink.
func (c *Cache) clearBlobTouchUpTo(hash string, maxSeq uint64) {
	shard := c.poolShardFor(hash)
	shard.mu.Lock()
	if touch, ok := shard.touches[hash]; ok && touch.seq <= maxSeq {
		delete(shard.touches, hash)
	}
	shard.mu.Unlock()
}

// promoteTempBlob moves tmpPath into pool/<hashHex[:2]>/<hashHex> (or
// deduplicates against an already-present pool file) while holding the hash's
// pool shard lock and recording a recent touch. This prevents a concurrent
// UnlinkReapedBlob from removing the file between Finalize* and PutBlob.
func (c *Cache) promoteTempBlob(tmpPath, hashHex string) (deduped bool, err error) {
	dstPath := c.BlobPath(hashHex)
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o750); err != nil {
		_ = os.Remove(tmpPath)
		return false, fmt.Errorf("cache: mkdir bucket: %w", err)
	}

	shard := c.poolShardFor(hashHex)
	shard.mu.Lock()
	// AIDEV-NOTE: another fetch may have raced us to the same content.
	// Rename will overwrite the destination atomically on Linux, which is
	// fine — both files have the same content by definition. Still, prefer
	// to leave the existing file alone so concurrent readers' open file
	// descriptors stay valid. Holding shard.mu across Stat/Rename and
	// recordBlobTouchLocked ensures a concurrent UnlinkReapedBlob either
	// runs before Stat (so Rename recreates the file) or runs after
	// recordBlobTouchLocked (so it sees the touch and skips os.Remove).
	if _, err := os.Stat(dstPath); err == nil {
		c.recordBlobTouchLocked(shard, hashHex, nowUnix())
		shard.mu.Unlock()
		_ = os.Remove(tmpPath)
		return true, nil
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		shard.mu.Unlock()
		_ = os.Remove(tmpPath)
		return false, fmt.Errorf("cache: rename into pool: %w", err)
	}
	c.recordBlobTouchLocked(shard, hashHex, nowUnix())
	shard.mu.Unlock()
	return false, nil
}

// ErrSizeMismatch is returned by BlobWriter.Finalize when the written
// byte-count differs from the upstream's declared Content-Length.
var ErrSizeMismatch = errors.New("cache: blob size mismatch")

// ErrHashMismatch is returned by BlobWriter.FinalizeExpectingHash when
// the temp's computed sha256 disagrees with the caller's expected
// value. The temp is removed before this returns; pool/ is not
// touched. Callers must use this in preference to Finalize +
// post-hoc DiscardFinalizedBlob whenever they have an authoritative
// expected hash to compare against — calling DiscardFinalizedBlob on
// a hash that already had a legitimate pool blob (preserved by
// Finalize's dedup branch) would remove the unrelated blob.
var ErrHashMismatch = errors.New("cache: blob hash mismatch")

// ErrInvalidHash is returned when a caller hands the cache something that
// is not a valid sha256 hex digest.
var ErrInvalidHash = errors.New("cache: invalid blob hash")

// validBlobHash reports whether s is exactly 64 lowercase hex characters
// (a sha256 hex digest). This is the canonical form the schema CHECK
// constraint enforces; callers must pass it through here before any path
// computation or SQL interpolation, as a defense-in-depth against path
// traversal if a malformed value ever reaches the API.
func validBlobHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// BlobPath returns the absolute on-disk path the cache will store the blob
// at when finalized. Panics on a malformed hash; that should never reach
// this function because every entry point validates first.
func (c *Cache) BlobPath(hash string) string {
	if !validBlobHash(hash) {
		// AIDEV-NOTE: panicking here turns "bad hash leaked into BlobPath"
		// from a quiet path-traversal bug into a visible test/CI failure.
		// Callers must validate at their boundary; nothing inside the
		// cache package should produce a non-hex hash.
		panic(fmt.Errorf("%w: %q", ErrInvalidHash, hash))
	}
	return filepath.Join(c.dir, "pool", hash[:2], hash)
}

// BlobExists reports whether a finalized blob with this hash is on disk.
// Returns ErrInvalidHash if the hash is not 64 hex chars, so callers can
// distinguish "not in the cache" from "you passed garbage".
func (c *Cache) BlobExists(hash string) (bool, error) {
	if !validBlobHash(hash) {
		return false, fmt.Errorf("%w: %q", ErrInvalidHash, hash)
	}
	st, err := os.Stat(c.BlobPath(hash))
	switch {
	case err == nil:
		return st.Mode().IsRegular(), nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, err
	}
}

// NewTempBlob creates a fresh, empty file under tmp/ ready to receive a
// download. Caller writes into the returned BlobWriter and then calls
// Finalize (success) or Abort (failure or shutdown). The temp filename
// uses cryptographically random bytes so concurrent downloads cannot
// collide across goroutines or restarts.
func (c *Cache) NewTempBlob() (*BlobWriter, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return nil, fmt.Errorf("cache: tmp id: %w", err)
	}
	name := hex.EncodeToString(buf[:])
	tmpPath := filepath.Join(c.dir, "tmp", name)
	f, err := os.OpenFile(tmpPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return nil, fmt.Errorf("cache: open tmp blob: %w", err)
	}
	return &BlobWriter{
		cache:    c,
		tmpPath:  tmpPath,
		file:     f,
		hasher:   sha256.New(),
		finished: false,
	}, nil
}

// BlobWriter accumulates bytes for a download, hashing as it goes. Closing
// (via Finalize or Abort) is mandatory; leaking a BlobWriter leaves a
// partial file under tmp/ that the next SweepTmp will reclaim.
type BlobWriter struct {
	cache    *Cache
	tmpPath  string
	file     *os.File
	hasher   hash.Hash
	written  int64
	finished bool
}

// Write writes p to the temp file and feeds the hasher. Concurrent calls
// from multiple goroutines on the same BlobWriter are not supported.
func (w *BlobWriter) Write(p []byte) (int, error) {
	if w.finished {
		return 0, errors.New("cache: BlobWriter already closed")
	}
	n, err := w.file.Write(p)
	if n > 0 {
		w.hasher.Write(p[:n])
		w.written += int64(n)
	}
	return n, err
}

// Written returns the cumulative bytes written so far. Useful for
// resumable Range fetches that need to report progress.
func (w *BlobWriter) Written() int64 { return w.written }

// HashSum returns the running sha256 of bytes written so far, as a
// 64-char lowercase hex string. Non-mutating: hash.Hash.Sum copies its
// internal state rather than consuming it, so HashSum is safe to call
// multiple times (and a subsequent Finalize/FinalizeExpectingHash will
// see the same hash).
//
// Intended for callers that need to peek the hash before deciding
// between Finalize variants or Abort — e.g. SPEC2 §6.2 .deb miss-path
// post-fetch dispatch, where an authoritative DeclaredHashesForPath
// re-query may show a snapshot conflict (≥ 2 distinct rows) and we
// want the observed hash for the package_hash_conflict log line
// before Abort drops the temp.
//
// Calling HashSum after a successful Finalize variant returns the
// same hash, but the caller already has it as the return value.
func (w *BlobWriter) HashSum() string {
	return hex.EncodeToString(w.hasher.Sum(nil))
}

// Truncate resets the BlobWriter to its zero state: temp file emptied,
// hasher reset, written counter back to 0. The fetch layer calls this
// when a resume retry's If-Range validator no longer matches and the
// partial bytes must be discarded before restarting from byte 0
// (SPEC §6.3). Truncating after Finalize/Abort is an error.
func (w *BlobWriter) Truncate() error {
	if w.finished {
		return errors.New("cache: BlobWriter already closed")
	}
	if err := w.file.Truncate(0); err != nil {
		return fmt.Errorf("cache: truncate tmp blob: %w", err)
	}
	if _, err := w.file.Seek(0, 0); err != nil {
		return fmt.Errorf("cache: seek tmp blob: %w", err)
	}
	w.hasher = sha256.New()
	w.written = 0
	return nil
}

// Finalize fsyncs the temp file, verifies the byte count against
// expectedSize (when nonzero), and atomically moves the file into pool/
// under its content-addressed path. If a blob with the same hash is
// already present, the temp is removed and the existing path is returned.
func (w *BlobWriter) Finalize(expectedSize int64) (string, error) {
	if w.finished {
		return "", errors.New("cache: BlobWriter already closed")
	}
	w.finished = true

	if expectedSize > 0 && w.written != expectedSize {
		_ = w.file.Close()
		_ = os.Remove(w.tmpPath)
		return "", fmt.Errorf("%w: wrote %d bytes, expected %d",
			ErrSizeMismatch, w.written, expectedSize)
	}

	if err := w.file.Sync(); err != nil {
		_ = w.file.Close()
		_ = os.Remove(w.tmpPath)
		return "", fmt.Errorf("cache: fsync tmp blob: %w", err)
	}
	if err := w.file.Close(); err != nil {
		_ = os.Remove(w.tmpPath)
		return "", fmt.Errorf("cache: close tmp blob: %w", err)
	}

	hashHex := hex.EncodeToString(w.hasher.Sum(nil))
	deduped, err := w.cache.promoteTempBlob(w.tmpPath, hashHex)
	if err != nil {
		return "", err
	}
	// SPEC §10: blob write event still emitted on dedup path so log
	// consumers see one line per successful Finalize regardless of
	// whether bytes actually landed in pool/.
	w.cache.logger.Debug("blob written", "hash", hashHex, "size_bytes", w.written, "deduped", deduped)
	return hashHex, nil
}

// FinalizeExpectingHash is the safe finalize for callers that know
// what hash the temp must have to be admissible. It runs the same
// fsync/close sequence as Finalize, but if the computed hash differs
// from expected the temp is removed and ErrHashMismatch is returned —
// pool/ is never touched, regardless of whether a blob already exists
// at the destination path.
//
// Use this in preference to Finalize + post-hoc DiscardFinalizedBlob
// for any hash-validated path (SPEC2 §6.2 .deb miss validation, §6.2
// metadata recovery). Finalize's dedup branch preserves an existing
// pool/<hash> when the rename target already has the same content,
// so a post-hoc DiscardFinalizedBlob on a mismatched fetch could
// remove an unrelated valid blob whose content happens to share the
// fetched hash (real-world: an upstream that serves the literal
// bytes of a different cached object, e.g. via misrouted Remap
// rules). FinalizeExpectingHash sidesteps that by gating on the
// hash before any rename or dedup happens.
//
// expected must be a 64-char lowercase sha256 hex; an empty string is
// rejected with ErrInvalidHash. expectedSize is treated identically to
// Finalize: 0 disables the check, otherwise mismatch returns
// ErrSizeMismatch and the temp is removed.
func (w *BlobWriter) FinalizeExpectingHash(expected string, expectedSize int64) (string, error) {
	if w.finished {
		return "", errors.New("cache: BlobWriter already closed")
	}
	if !validBlobHash(expected) {
		// Don't move the temp; the caller misused us.
		return "", fmt.Errorf("%w: %q", ErrInvalidHash, expected)
	}
	w.finished = true

	if expectedSize > 0 && w.written != expectedSize {
		_ = w.file.Close()
		_ = os.Remove(w.tmpPath)
		return "", fmt.Errorf("%w: wrote %d bytes, expected %d",
			ErrSizeMismatch, w.written, expectedSize)
	}
	if err := w.file.Sync(); err != nil {
		_ = w.file.Close()
		_ = os.Remove(w.tmpPath)
		return "", fmt.Errorf("cache: fsync tmp blob: %w", err)
	}
	if err := w.file.Close(); err != nil {
		_ = os.Remove(w.tmpPath)
		return "", fmt.Errorf("cache: close tmp blob: %w", err)
	}

	hashHex := hex.EncodeToString(w.hasher.Sum(nil))
	if hashHex != expected {
		// Remove the temp and surface the mismatch. Crucially, no
		// rename happened, so any pre-existing pool/<expected> or
		// pool/<hashHex> file is left untouched.
		_ = os.Remove(w.tmpPath)
		return hashHex, fmt.Errorf("%w: got %s, want %s", ErrHashMismatch, hashHex, expected)
	}

	deduped, err := w.cache.promoteTempBlob(w.tmpPath, hashHex)
	if err != nil {
		return "", err
	}
	w.cache.logger.Debug("blob written", "hash", hashHex, "size_bytes", w.written, "deduped", deduped)
	return hashHex, nil
}

// Abort discards the in-progress blob without finalizing. Idempotent.
func (w *BlobWriter) Abort() error {
	if w.finished {
		return nil
	}
	w.finished = true
	cerr := w.file.Close()
	rerr := os.Remove(w.tmpPath)
	if cerr != nil && !errors.Is(cerr, os.ErrClosed) {
		return cerr
	}
	if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return rerr
	}
	return nil
}

// TouchPoolBlob checks whether pool/<hash[:2]>/<hash> is present as a regular
// file and, if so, records a recent touch under the hash's pool shard lock so
// a concurrent UnlinkReapedBlob will not remove it while a reuse path rehashes
// the file and re-registers the blob row via PutBlob.
//
// Returns ErrInvalidHash for a malformed hash, (false, nil) when the file is
// absent (or not a regular file), and (true, nil) when the file exists and has
// been pinned in memory against immediate GC unlinking.
func (c *Cache) TouchPoolBlob(hash string) (bool, error) {
	if !validBlobHash(hash) {
		return false, fmt.Errorf("%w: %q", ErrInvalidHash, hash)
	}
	dstPath := c.BlobPath(hash)
	shard := c.poolShardFor(hash)
	shard.mu.Lock()
	defer shard.mu.Unlock()

	st, err := os.Stat(dstPath)
	switch {
	case err == nil:
		if !st.Mode().IsRegular() {
			return false, nil
		}
		c.recordBlobTouchLocked(shard, hash, nowUnix())
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, err
	}
}

// UnlinkReapedBlob removes pool/<hash[:2]>/<hash> after RunBlobGCBatch has
// committed deleting its blob row, serialized against concurrent Finalize,
// FinalizeExpectingHash, and TouchPoolBlob calls via the hash's pool shard
// lock.
//
// If hash was touched at or after cutoffUnix (an in-flight fetch/reuse whose
// PutBlob has not yet committed) or its blob row has already been re-inserted
// in SQLite (HashKnown == true), UnlinkReapedBlob skips os.Remove and returns
// (false, nil) so a live pool file is never unlinked out from under a new row.
// An already-absent pool file (os.ErrNotExist) also returns (false, nil).
//
// Runs strictly outside the SQLite writer goroutine (ruling PD-5); HashKnown
// uses the read connection pool directly.
func (c *Cache) UnlinkReapedBlob(ctx context.Context, hash string, cutoffUnix int64) (bool, error) {
	if !validBlobHash(hash) {
		return false, fmt.Errorf("%w: %q", ErrInvalidHash, hash)
	}
	dstPath := c.BlobPath(hash)
	shard := c.poolShardFor(hash)
	shard.mu.Lock()
	defer shard.mu.Unlock()

	if touch, ok := shard.touches[hash]; ok {
		if touch.at >= cutoffUnix {
			return false, nil
		}
		delete(shard.touches, hash)
	}
	if len(shard.touches) >= poolTouchPruneThreshold && cutoffUnix != shard.lastUnlinkPrune {
		for k, v := range shard.touches {
			if v.at < cutoffUnix {
				delete(shard.touches, k)
			}
		}
		shard.lastUnlinkPrune = cutoffUnix
	}

	known, err := c.HashKnown(ctx, hash)
	if err != nil {
		return false, err
	}
	if known {
		return false, nil
	}

	if err := os.Remove(dstPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// DiscardFinalizedBlob removes the on-disk pool/<hash> file without
// touching the blob table — a no-op if the file isn't there. Used by
// SPEC2 §6.2 .deb miss-path validation: the bytes have been Finalize'd
// (so they live in pool/) but the hash doesn't match the snapshot's
// declared value, so we drop them before any DB row references them.
//
// Idempotent and safe under concurrency: a parallel fetch that just
// re-finalized the same hash will simply re-create the file. Safe to
// call without holding any singleflight lock.
//
// AIDEV-NOTE: validBlobHash is enforced before the os.Remove so a
// caller mistake cannot turn this into a path-traversal primitive.
func (c *Cache) DiscardFinalizedBlob(hash string) error {
	if !validBlobHash(hash) {
		return fmt.Errorf("%w: %q", ErrInvalidHash, hash)
	}
	dstPath := c.BlobPath(hash)
	shard := c.poolShardFor(hash)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	delete(shard.touches, hash)
	if err := os.Remove(dstPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cache: remove blob: %w", err)
	}
	return nil
}

// SweepTmp deletes any file under tmp/ whose mtime is older than maxAge.
// Run at startup to reap orphans from a previous crash (SPEC §4.2).
func (c *Cache) SweepTmp(maxAge time.Duration) error {
	tmpDir := filepath.Join(c.dir, "tmp")
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return fmt.Errorf("cache: read tmp/: %w", err)
	}
	cutoff := time.Now().Add(-maxAge)
	var firstErr error
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if info.IsDir() {
			continue
		}
		if info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(tmpDir, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// hashReader is a small helper for callers who want to compute the sha256
// of an io.Reader without buffering the whole thing.
//
// AIDEV-NOTE: BlobWriter already does inline hashing during Write, so
// this is only used in tests and out-of-band integrity checks.
func hashReader(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
