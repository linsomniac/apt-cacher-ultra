package gc

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/cache"
)

func withAfterBlobGCBatchHook(t *testing.T, hook func(reaped []cache.ReapedBlob)) {
	t.Helper()
	prev := testAfterBlobGCBatchHook
	testAfterBlobGCBatchHook = hook
	t.Cleanup(func() { testAfterBlobGCBatchHook = prev })
}

func newTestBlobPassGC(t *testing.T, c *cache.Cache) *GC {
	t.Helper()
	logger, _ := captureLogger()
	g, err := New(Config{
		Cache:               c,
		Logger:              logger,
		Enabled:             true,
		Interval:            time.Hour,
		BatchSize:           100,
		SnapshotBatchSize:   10,
		MaxTickDuration:     time.Minute,
		BlobGrace:           time.Minute,
		KeepDisplaced:       3,
		PoolScanWorkers:     2,
		HeartbeatStaleGrace: 30 * time.Minute,
	})
	if err != nil {
		t.Fatalf("gc.New: %v", err)
	}
	return g
}

func writeTempFinalize(t *testing.T, c *cache.Cache, content, expectedHash string) string {
	t.Helper()
	w, err := c.NewTempBlob()
	if err != nil {
		t.Fatalf("NewTempBlob: %v", err)
	}
	if _, err := w.Write([]byte(content)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	var hash string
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

// TestRunBlobPass_PreservesReFinalizedBlobBetweenCommitAndUnlink proves that
// when a concurrent fetch re-finalizes a blob in the window between
// RunBlobGCBatch's COMMIT and runBlobPass's unlink loop (even before PutBlob
// runs), runBlobPass does not delete the live pool file while genuinely
// unreferenced reaped blobs in the same batch are still unlinked.
func TestRunBlobPass_PreservesReFinalizedBlobBetweenCommitAndUnlink(t *testing.T) {
	c := openTestCache(t)
	ctx := context.Background()
	db := dbOf(t, c)

	const keepBody = "re-finalized before runBlobPass unlink"
	keep := seedReapableBlob(t, c, keepBody)
	dead := seedReapableBlob(t, c, "genuinely dead blob in same batch")

	hookFired := false
	withAfterBlobGCBatchHook(t, func(reaped []cache.ReapedBlob) {
		if hookFired {
			return
		}
		hookFired = true
		if got := writeTempFinalize(t, c, keepBody, ""); got != keep {
			t.Errorf("re-finalized hash = %s, want %s", got, keep)
		}
	})

	g := newTestBlobPassGC(t, c)
	res, hit, unlinkErrors, err := g.runBlobPass(ctx, time.Now().Add(time.Minute), "test")
	if err != nil {
		t.Fatalf("runBlobPass: %v", err)
	}
	if hit {
		t.Fatalf("unexpected deadline hit")
	}
	if !hookFired {
		t.Fatalf("testAfterBlobGCBatchHook did not fire")
	}
	if res.count != 2 {
		t.Errorf("res.count = %d, want 2", res.count)
	}
	if unlinkErrors != 0 {
		t.Errorf("unlinkErrors = %d, want 0", unlinkErrors)
	}

	// Genuinely dead blob is unlinked from disk and absent from DB.
	if blobRowExists(t, db, dead) {
		t.Errorf("dead blob row still exists")
	}
	if fileExists(t, c.BlobPath(dead)) {
		t.Errorf("dead blob pool file was not unlinked")
	}

	// Re-finalized blob's pool file survived the post-COMMIT unlink loop.
	got, err := os.ReadFile(c.BlobPath(keep))
	if err != nil {
		t.Fatalf("keep blob pool file vanished: %v", err)
	}
	if string(got) != keepBody {
		t.Errorf("keep blob content = %q, want %q", got, keepBody)
	}
}

// TestRunBlobPass_PreservesReInsertedBlobBetweenCommitAndUnlink proves that
// when FinalizeExpectingHash + PutBlob both commit in the window between
// RunBlobGCBatch's COMMIT and runBlobPass's unlink loop (clearing the
// in-memory touch and re-creating the DB row), runBlobPass sees HashKnown and
// preserves the pool file while still unlinking genuinely dead blobs.
func TestRunBlobPass_PreservesReInsertedBlobBetweenCommitAndUnlink(t *testing.T) {
	c := openTestCache(t)
	ctx := context.Background()
	db := dbOf(t, c)

	const keepBody = "re-inserted via PutBlob before runBlobPass unlink"
	keep := seedReapableBlob(t, c, keepBody)
	dead := seedReapableBlob(t, c, "dead blob alongside re-inserted blob")

	hookFired := false
	withAfterBlobGCBatchHook(t, func(reaped []cache.ReapedBlob) {
		if hookFired {
			return
		}
		hookFired = true
		if got := writeTempFinalize(t, c, keepBody, keep); got != keep {
			t.Errorf("re-finalized hash = %s, want %s", got, keep)
		}
		if err := c.PutBlob(ctx, keep, int64(len(keepBody))); err != nil {
			t.Errorf("PutBlob: %v", err)
		}
	})

	g := newTestBlobPassGC(t, c)
	res, hit, unlinkErrors, err := g.runBlobPass(ctx, time.Now().Add(time.Minute), "test")
	if err != nil {
		t.Fatalf("runBlobPass: %v", err)
	}
	if hit {
		t.Fatalf("unexpected deadline hit")
	}
	if !hookFired {
		t.Fatalf("testAfterBlobGCBatchHook did not fire")
	}
	if res.count != 2 {
		t.Errorf("res.count = %d, want 2", res.count)
	}
	if unlinkErrors != 0 {
		t.Errorf("unlinkErrors = %d, want 0", unlinkErrors)
	}

	if fileExists(t, c.BlobPath(dead)) {
		t.Errorf("dead blob pool file was not unlinked")
	}
	if !blobRowExists(t, db, keep) {
		t.Errorf("re-inserted keep blob row missing")
	}
	if !fileExists(t, c.BlobPath(keep)) {
		t.Errorf("re-inserted keep blob pool file vanished")
	}
}

// TestRunBlobPass_PreservesHotReuseBlobBetweenCommitAndUnlink proves that a
// reuse path calling TouchPoolBlob in the commit-to-unlink window prevents
// runBlobPass from unlinking the pool file before rehashing and PutBlob finish.
func TestRunBlobPass_PreservesHotReuseBlobBetweenCommitAndUnlink(t *testing.T) {
	c := openTestCache(t)
	ctx := context.Background()

	const keepBody = "hot-reused blob pinned via TouchPoolBlob"
	keep := seedReapableBlob(t, c, keepBody)
	dead := seedReapableBlob(t, c, "dead blob alongside hot-reused blob")

	hookFired := false
	withAfterBlobGCBatchHook(t, func(reaped []cache.ReapedBlob) {
		if hookFired {
			return
		}
		hookFired = true
		ok, err := c.TouchPoolBlob(keep)
		if err != nil || !ok {
			t.Errorf("TouchPoolBlob(%s) = (%v, %v), want (true, nil)", keep, ok, err)
		}
	})

	g := newTestBlobPassGC(t, c)
	res, hit, unlinkErrors, err := g.runBlobPass(ctx, time.Now().Add(time.Minute), "test")
	if err != nil {
		t.Fatalf("runBlobPass: %v", err)
	}
	if hit {
		t.Fatalf("unexpected deadline hit")
	}
	if !hookFired {
		t.Fatalf("testAfterBlobGCBatchHook did not fire")
	}
	if res.count != 2 {
		t.Errorf("res.count = %d, want 2", res.count)
	}
	if unlinkErrors != 0 {
		t.Errorf("unlinkErrors = %d, want 0", unlinkErrors)
	}

	if fileExists(t, c.BlobPath(dead)) {
		t.Errorf("dead blob pool file was not unlinked")
	}
	if !fileExists(t, c.BlobPath(keep)) {
		t.Errorf("hot-reused keep blob pool file vanished")
	}
}
