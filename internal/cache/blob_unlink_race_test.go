package cache

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func finalizeContent(t *testing.T, c *Cache, content string, expectedHash string) string {
	t.Helper()
	w, err := c.NewTempBlob()
	if err != nil {
		t.Fatalf("NewTempBlob: %v", err)
	}
	if _, err := w.Write([]byte(content)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	var (
		hash string
	)
	if expectedHash != "" {
		hash, err = w.FinalizeExpectingHash(expectedHash, int64(len(content)))
	} else {
		hash, err = w.Finalize(int64(len(content)))
	}
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	return hash
}

func TestUnlinkReapedBlob_UnlinksGenuinelyReapedBlob(t *testing.T) {
	c := openCache(t)
	ctx := context.Background()
	const t0 = int64(1_700_000_000)
	defer stubNow(t, t0)()

	hash := seedBlob(t, c, "genuinely dead blob")
	// PutBlob cleared the in-memory touch from Finalize.
	shard := c.poolShardFor(hash)
	shard.mu.Lock()
	_, stillTouched := shard.touches[hash]
	shard.mu.Unlock()
	if stillTouched {
		t.Fatalf("PutBlob left stale touch entry for %s", hash)
	}

	forceBlobState(t, c, hash, 0, sql.NullInt64{Int64: 1, Valid: true})
	reaped, err := c.RunBlobGCBatch(ctx, 100, 60)
	if err != nil {
		t.Fatalf("RunBlobGCBatch: %v", err)
	}
	if len(reaped) != 1 || reaped[0].Hash != hash {
		t.Fatalf("RunBlobGCBatch = %+v, want [%s]", reaped, hash)
	}

	unlinked, err := c.UnlinkReapedBlob(ctx, hash, t0-60)
	if err != nil {
		t.Fatalf("UnlinkReapedBlob: %v", err)
	}
	if !unlinked {
		t.Errorf("UnlinkReapedBlob returned unlinked=false, want true")
	}
	if poolFileExists(t, c, hash) {
		t.Errorf("pool file %s still exists after UnlinkReapedBlob", hash)
	}

	// Second call treats os.ErrNotExist cleanly.
	unlinked2, err := c.UnlinkReapedBlob(ctx, hash, t0-60)
	if err != nil {
		t.Fatalf("second UnlinkReapedBlob: %v", err)
	}
	if unlinked2 {
		t.Errorf("second UnlinkReapedBlob returned unlinked=true for absent file")
	}

	// Malformed hash rejected with ErrInvalidHash.
	if _, err := c.UnlinkReapedBlob(ctx, "../escape", t0-60); !errors.Is(err, ErrInvalidHash) {
		t.Errorf("UnlinkReapedBlob(invalid) = %v, want ErrInvalidHash", err)
	}
}

func TestUnlinkReapedBlob_SkipsWhenReFinalizedBeforePutBlob(t *testing.T) {
	for _, tc := range []struct {
		name          string
		expectingHash bool
	}{
		{name: "Finalize", expectingHash: false},
		{name: "FinalizeExpectingHash", expectingHash: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := openCache(t)
			ctx := context.Background()
			const t0 = int64(1_700_000_000)
			defer stubNow(t, t0)()

			const body = "re-finalized between COMMIT and unlink"
			hash := seedBlob(t, c, body)
			forceBlobState(t, c, hash, 0, sql.NullInt64{Int64: 1, Valid: true})

			reaped, err := c.RunBlobGCBatch(ctx, 100, 60)
			if err != nil {
				t.Fatalf("RunBlobGCBatch: %v", err)
			}
			if len(reaped) != 1 || reaped[0].Hash != hash {
				t.Fatalf("RunBlobGCBatch = %+v, want [%s]", reaped, hash)
			}

			// Simulate a concurrent fetch re-finalizing the same bytes before
			// PutBlob has committed (and before GC reaches UnlinkReapedBlob).
			expected := ""
			if tc.expectingHash {
				expected = hash
			}
			gotHash := finalizeContent(t, c, body, expected)
			if gotHash != hash {
				t.Fatalf("re-finalized hash = %s, want %s", gotHash, hash)
			}

			unlinked, err := c.UnlinkReapedBlob(ctx, hash, t0-60)
			if err != nil {
				t.Fatalf("UnlinkReapedBlob: %v", err)
			}
			if unlinked {
				t.Fatalf("UnlinkReapedBlob unlinked recently re-finalized blob %s", hash)
			}
			got, err := os.ReadFile(c.BlobPath(hash))
			if err != nil {
				t.Fatalf("ReadFile after skipped unlink: %v", err)
			}
			if string(got) != body {
				t.Fatalf("pool content = %q, want %q", got, body)
			}

			// PutBlob subsequently commits; both DB row and pool file remain intact.
			if err := c.PutBlob(ctx, hash, int64(len(body))); err != nil {
				t.Fatalf("PutBlob: %v", err)
			}
			if !chaosBlobRowExists(t, c, hash) || !poolFileExists(t, c, hash) {
				t.Fatalf("post-PutBlob invariant broken: row=%v file=%v",
					chaosBlobRowExists(t, c, hash), poolFileExists(t, c, hash))
			}
		})
	}
}

func TestUnlinkReapedBlob_SkipsPreCommitFinalizeQueuedBehindGC(t *testing.T) {
	c := openCache(t)
	ctx := context.Background()
	const t0 = int64(1_700_000_000)
	defer stubNow(t, t0)()

	const body = "finalized before GC commit, PutBlob queued behind GC"
	hash := seedBlob(t, c, body)
	forceBlobState(t, c, hash, 0, sql.NullInt64{Int64: 1, Valid: true})

	// Window 1: Fetch calls Finalize (dedups against the on-disk file and
	// records a touch), BEFORE RunBlobGCBatch commits deleting the old row,
	// while Fetch's PutBlob has not yet reached the writer goroutine.
	if got := finalizeContent(t, c, body, ""); got != hash {
		t.Fatalf("finalize = %s, want %s", got, hash)
	}

	reaped, err := c.RunBlobGCBatch(ctx, 100, 60)
	if err != nil {
		t.Fatalf("RunBlobGCBatch: %v", err)
	}
	if len(reaped) != 1 || reaped[0].Hash != hash {
		t.Fatalf("RunBlobGCBatch = %+v, want [%s]", reaped, hash)
	}

	// GC runs UnlinkReapedBlob before Fetch's PutBlob lands.
	unlinked, err := c.UnlinkReapedBlob(ctx, hash, t0-60)
	if err != nil {
		t.Fatalf("UnlinkReapedBlob: %v", err)
	}
	if unlinked {
		t.Fatalf("UnlinkReapedBlob deleted blob with in-flight pre-COMMIT Finalize")
	}
	if !poolFileExists(t, c, hash) {
		t.Fatalf("pool file %s vanished", hash)
	}

	// Queued PutBlob now executes; pool file must still be present.
	if err := c.PutBlob(ctx, hash, int64(len(body))); err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	if !poolFileExists(t, c, hash) {
		t.Fatalf("pool file %s missing after PutBlob", hash)
	}
}

func TestUnlinkReapedBlob_SkipsWhenReInsertedViaPutBlob(t *testing.T) {
	c := openCache(t)
	ctx := context.Background()
	const t0 = int64(1_700_000_000)
	defer stubNow(t, t0)()

	const body = "re-finalized and re-inserted before unlink"
	hash := seedBlob(t, c, body)
	forceBlobState(t, c, hash, 0, sql.NullInt64{Int64: 1, Valid: true})

	reaped, err := c.RunBlobGCBatch(ctx, 100, 60)
	if err != nil {
		t.Fatalf("RunBlobGCBatch: %v", err)
	}
	if len(reaped) != 1 {
		t.Fatalf("RunBlobGCBatch = %+v, want 1", reaped)
	}

	// Both Finalize and PutBlob complete before UnlinkReapedBlob runs.
	// PutBlob clears the in-memory touch, so HashKnown must protect the file.
	finalizeContent(t, c, body, hash)
	if err := c.PutBlob(ctx, hash, int64(len(body))); err != nil {
		t.Fatalf("PutBlob: %v", err)
	}

	unlinked, err := c.UnlinkReapedBlob(ctx, hash, t0-60)
	if err != nil {
		t.Fatalf("UnlinkReapedBlob: %v", err)
	}
	if unlinked {
		t.Fatalf("UnlinkReapedBlob unlinked re-inserted blob %s", hash)
	}
	if !poolFileExists(t, c, hash) {
		t.Fatalf("pool file %s missing despite live blob row", hash)
	}
}

func TestUnlinkReapedBlob_SkipsWhenTouchedForReuse(t *testing.T) {
	c := openCache(t)
	ctx := context.Background()
	const t0 = int64(1_700_000_000)
	defer stubNow(t, t0)()

	const body = "reused via TouchPoolBlob between COMMIT and unlink"
	hash := seedBlob(t, c, body)
	forceBlobState(t, c, hash, 0, sql.NullInt64{Int64: 1, Valid: true})

	if _, err := c.RunBlobGCBatch(ctx, 100, 60); err != nil {
		t.Fatalf("RunBlobGCBatch: %v", err)
	}

	exists, err := c.TouchPoolBlob(hash)
	if err != nil || !exists {
		t.Fatalf("TouchPoolBlob(%s) = (%v, %v), want (true, nil)", hash, exists, err)
	}

	unlinked, err := c.UnlinkReapedBlob(ctx, hash, t0-60)
	if err != nil {
		t.Fatalf("UnlinkReapedBlob: %v", err)
	}
	if unlinked {
		t.Fatalf("UnlinkReapedBlob deleted blob pinned by TouchPoolBlob")
	}
	if !poolFileExists(t, c, hash) {
		t.Fatalf("pool file %s missing after TouchPoolBlob", hash)
	}

	// Absent blob returns (false, nil) without inserting a stale touch.
	absent := "ab" + fmt.Sprintf("%062x", 1)
	if ok, err := c.TouchPoolBlob(absent); err != nil || ok {
		t.Fatalf("TouchPoolBlob(absent) = (%v, %v), want (false, nil)", ok, err)
	}
	shard := c.poolShardFor(absent)
	shard.mu.Lock()
	_, hasAbsent := shard.touches[absent]
	shard.mu.Unlock()
	if hasAbsent {
		t.Errorf("TouchPoolBlob recorded touch for absent hash %s", absent)
	}

	// Invalid hash rejected with ErrInvalidHash.
	if _, err := c.TouchPoolBlob("not-a-hash"); !errors.Is(err, ErrInvalidHash) {
		t.Errorf("TouchPoolBlob(invalid) = %v, want ErrInvalidHash", err)
	}
}

func TestPoolTouchMap_ExpiredAndBoundedPruning(t *testing.T) {
	t.Run("expired_touch_unlinked", func(t *testing.T) {
		c := openCache(t)
		ctx := context.Background()

		restore := stubNow(t, 1000)
		hash := finalizeContent(t, c, "aborted fetch never called PutBlob", "")
		restore()

		// Advance past cutoff: stale touch is pruned and orphan file is unlinked.
		unlinked, err := c.UnlinkReapedBlob(ctx, hash, 1500)
		if err != nil {
			t.Fatalf("UnlinkReapedBlob: %v", err)
		}
		if !unlinked {
			t.Fatalf("expected stale-touched orphan to be unlinked")
		}
		if poolFileExists(t, c, hash) {
			t.Fatalf("pool file %s still exists after expired-touch unlink", hash)
		}
	})

	t.Run("opportunistic_shard_prune", func(t *testing.T) {
		c := openCache(t)
		bucketDir := filepath.Join(c.Dir(), "pool", "00")
		if err := os.MkdirAll(bucketDir, 0o750); err != nil {
			t.Fatalf("mkdir bucket: %v", err)
		}

		// Touch > poolTouchPruneThreshold distinct hashes in shard 0x00 at t=1000
		// without ever calling PutBlob (modeling abandoned touches).
		restore := stubNow(t, 1000)
		const n = poolTouchPruneThreshold + 16
		for i := 0; i < n; i++ {
			h := fmt.Sprintf("00%062x", i)
			if err := os.WriteFile(filepath.Join(bucketDir, h), []byte("x"), 0o640); err != nil {
				t.Fatalf("write %s: %v", h, err)
			}
			ok, err := c.TouchPoolBlob(h)
			if err != nil || !ok {
				t.Fatalf("TouchPoolBlob(%s) = (%v, %v)", h, ok, err)
			}
		}
		restore()

		// Advance past poolTouchMaxAgeSeconds and touch one fresh hash in the
		// same shard: all n stale entries must be pruned.
		restore = stubNow(t, 1000+poolTouchMaxAgeSeconds+10)
		defer restore()

		fresh := fmt.Sprintf("00%062x", n+1)
		if err := os.WriteFile(filepath.Join(bucketDir, fresh), []byte("y"), 0o640); err != nil {
			t.Fatalf("write fresh: %v", err)
		}
		if ok, err := c.TouchPoolBlob(fresh); err != nil || !ok {
			t.Fatalf("TouchPoolBlob(fresh) = (%v, %v)", ok, err)
		}

		shard := c.poolShardFor(fresh)
		shard.mu.Lock()
		gotLen := len(shard.touches)
		_, hasFresh := shard.touches[fresh]
		shard.mu.Unlock()
		if gotLen != 1 || !hasFresh {
			t.Fatalf("shard.touches len=%d hasFresh=%v, want len=1 with only fresh hash", gotLen, hasFresh)
		}
	})
}

func TestUnlinkReapedBlob_ConcurrentFinalizeAndUnlink_NoMissingLiveBlob(t *testing.T) {
	c := openCache(t)
	ctx := context.Background()

	// Exercise both race windows under -race across 60 iterations:
	//   - Window 1: Finalize*/TouchPoolBlob + PutBlob + PutURLPath racing
	//     RunBlobGCBatch + UnlinkReapedBlob from the same start barrier.
	//   - Window 2: RunBlobGCBatch commits first, then UnlinkReapedBlob races
	//     Finalize*/TouchPoolBlob + PutBlob + PutURLPath directly.
	const iterations = 60
	for i := 0; i < iterations; i++ {
		body := []byte(fmt.Sprintf("concurrent-gc-unlink-race-blob-%03d", i))
		hash := seedBlob(t, c, string(body))
		forceBlobState(t, c, hash, 0, sql.NullInt64{Int64: 1, Valid: true})
		urlPath := fmt.Sprintf("/pool/main/c/concurrent_%03d.deb", i)
		window2 := i%2 == 1

		batchCutoff := nowUnix() - 60
		var preReaped []ReapedBlob
		if window2 {
			var err error
			preReaped, err = c.RunBlobGCBatch(ctx, 100, 60)
			if err != nil {
				t.Fatalf("iter %d RunBlobGCBatch: %v", i, err)
			}
		}

		start := make(chan struct{})
		var (
			wg       sync.WaitGroup
			gcErr    error
			fetchErr error
		)
		wg.Add(2)

		// Goroutine A: GC path.
		go func() {
			defer wg.Done()
			<-start
			reaped := preReaped
			if !window2 {
				var err error
				reaped, err = c.RunBlobGCBatch(ctx, 100, 60)
				if err != nil {
					gcErr = err
					return
				}
			}
			for _, r := range reaped {
				if _, err := c.UnlinkReapedBlob(ctx, r.Hash, batchCutoff); err != nil {
					gcErr = err
					return
				}
			}
		}()

		// Goroutine B: Fetch / reuse path (rotates Finalize,
		// FinalizeExpectingHash, and TouchPoolBlob reuse + fallback).
		go func() {
			defer wg.Done()
			<-start
			switch i % 3 {
			case 0:
				w, err := c.NewTempBlob()
				if err != nil {
					fetchErr = err
					return
				}
				if _, err := w.Write(body); err != nil {
					_ = w.Abort()
					fetchErr = err
					return
				}
				if _, err := w.Finalize(int64(len(body))); err != nil {
					fetchErr = err
					return
				}
			case 1:
				w, err := c.NewTempBlob()
				if err != nil {
					fetchErr = err
					return
				}
				if _, err := w.Write(body); err != nil {
					_ = w.Abort()
					fetchErr = err
					return
				}
				if _, err := w.FinalizeExpectingHash(hash, int64(len(body))); err != nil {
					fetchErr = err
					return
				}
			case 2:
				exists, err := c.TouchPoolBlob(hash)
				if err != nil {
					fetchErr = err
					return
				}
				if exists {
					// File was pinned; verify readable before PutBlob.
					if got, rerr := os.ReadFile(c.BlobPath(hash)); rerr != nil {
						fetchErr = fmt.Errorf("pinned pool blob unreadable: %w", rerr)
						return
					} else if !bytes.Equal(got, body) {
						fetchErr = fmt.Errorf("pinned pool blob content mismatch")
						return
					}
				} else {
					// Already unlinked before TouchPoolBlob; fallback to fetch.
					w, err := c.NewTempBlob()
					if err != nil {
						fetchErr = err
						return
					}
					if _, err := w.Write(body); err != nil {
						_ = w.Abort()
						fetchErr = err
						return
					}
					if _, err := w.FinalizeExpectingHash(hash, int64(len(body))); err != nil {
						fetchErr = err
						return
					}
				}
			}

			if err := c.PutBlob(ctx, hash, int64(len(body))); err != nil {
				fetchErr = err
				return
			}
			h := hash
			if err := c.PutURLPath(ctx, URLPath{
				CanonicalScheme: "http",
				CanonicalHost:   "race.example",
				Path:            urlPath,
				BlobHash:        &h,
				UpstreamURL:     "http://race.example" + urlPath,
			}); err != nil {
				fetchErr = err
			}
		}()

		close(start)
		wg.Wait()

		if gcErr != nil {
			t.Fatalf("iter %d gc error: %v", i, gcErr)
		}
		if fetchErr != nil {
			t.Fatalf("iter %d fetch error: %v", i, fetchErr)
		}

		// Invariant: the committed live blob row (pinned by url_path) must
		// have its intact pool file on disk.
		known, err := c.HashKnown(ctx, hash)
		if err != nil || !known {
			t.Fatalf("iter %d HashKnown = (%v, %v), want (true, nil)", i, known, err)
		}
		got, err := os.ReadFile(c.BlobPath(hash))
		if err != nil {
			t.Fatalf("iter %d (window2=%v mode=%d): live blob %s missing from pool/: %v",
				i, window2, i%3, hash, err)
		}
		if !bytes.Equal(got, body) {
			t.Fatalf("iter %d pool content mismatch", i)
		}
	}
}
