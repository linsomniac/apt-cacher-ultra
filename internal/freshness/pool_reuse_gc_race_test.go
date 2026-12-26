package freshness

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/linsomniac/apt-cacher-ultra/internal/cache"
)

func openFreshnessTestDB(t *testing.T, c *cache.Cache) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(c.DBDir(), "cache.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestAdoptMember_PoolUnlinkedBeforeHashFallsThroughToFetch(t *testing.T) {
	ctx := context.Background()
	body := []byte("Package: demo\nArchitecture: amd64\nVersion: 1.0\n\n")
	sha256Hex := shaOf(body)
	sha512Hex := sha512Of(body)

	for _, tc := range []struct {
		name   string
		sha512 string
	}{
		{name: "sha256_only"},
		{name: "sha256_and_sha512", sha512: sha512Hex},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newAdoptionTestEnv(t)
			if _, err := env.adopter.writeBlobBytes(ctx, body); err != nil {
				t.Fatalf("seed blob: %v", err)
			}
			const memberPath = "main/source/Sources"
			env.fetcher.put("http://archive.ubuntu.com/ubuntu/dists/noble/"+memberPath, body)

			var hookCalls int
			env.adopter.beforePoolRehash = func(h string) {
				hookCalls++
				if h == sha256Hex {
					if err := os.Remove(env.cache.BlobPath(h)); err != nil {
						t.Errorf("remove pooled blob: %v", err)
					}
				}
			}

			m := ReleaseMember{
				Path:   memberPath,
				SHA256: sha256Hex,
				SHA512: tc.sha512,
				Size:   int64(len(body)),
			}
			gotHash, reused, err := env.adopter.adoptMember(ctx, env.suite, m, probePath)
			if err != nil {
				t.Fatalf("adoptMember = %v, want clean fallthrough to upstream fetch", err)
			}
			if hookCalls != 1 {
				t.Fatalf("beforePoolRehash calls = %d, want 1", hookCalls)
			}
			if reused {
				t.Errorf("reused = true, want false after pool unlink")
			}
			if gotHash != sha256Hex {
				t.Errorf("hash = %s, want %s", gotHash, sha256Hex)
			}
			if calls := env.fetcher.calls.Load(); calls != 1 {
				t.Errorf("upstream fetch calls = %d, want 1", calls)
			}
			got, err := os.ReadFile(env.cache.BlobPath(sha256Hex))
			if err != nil || !bytes.Equal(got, body) {
				t.Errorf("pool file after fetch = %q (%v), want %q", got, err, body)
			}
			if _, err := env.cache.GetBlob(ctx, sha256Hex); err != nil {
				t.Errorf("GetBlob after fetch = %v, want row present", err)
			}
		})
	}

	t.Run("full_adoption_commits_instead_of_db_failed", func(t *testing.T) {
		env := newAdoptionTestEnv(t)
		sources := []byte("Package: src\nVersion: 1.0\n\n")
		other := []byte("Package: other\nVersion: 2.0\n\n")
		if _, err := env.adopter.writeBlobBytes(ctx, sources); err != nil {
			t.Fatalf("seed sources: %v", err)
		}
		releaseText, hashes := makeRelease(map[string][]byte{
			"main/source/Sources":     sources,
			"universe/source/Sources": other,
		})
		env.fetcher.put("http://archive.ubuntu.com/ubuntu/dists/noble/main/source/Sources", sources)
		env.fetcher.put("http://archive.ubuntu.com/ubuntu/dists/noble/universe/source/Sources", other)

		sourcesHash := hashes["main/source/Sources"]
		env.adopter.beforePoolRehash = func(h string) {
			if h == sourcesHash {
				if err := os.Remove(env.cache.BlobPath(h)); err != nil {
					t.Errorf("remove pooled blob: %v", err)
				}
			}
		}

		if err := env.adopter.Run(ctx, env.suite, releaseText, "", ""); err != nil {
			t.Fatalf("Run = %v, want clean commit after fallthrough", err)
		}
		if calls := env.fetcher.calls.Load(); calls != 2 {
			t.Errorf("upstream fetch calls = %d, want 2", calls)
		}
	})
}

func TestWriteBlobBytes_PoolUnlinkedBeforeHashFallsThroughToWrite(t *testing.T) {
	ctx := context.Background()
	env := newAdoptionTestEnv(t)
	body := []byte("InRelease bytes written from memory")
	wantHash := shaOf(body)

	if _, err := env.adopter.writeBlobBytes(ctx, body); err != nil {
		t.Fatalf("seed blob: %v", err)
	}

	var hookCalls int
	env.adopter.beforePoolRehash = func(h string) {
		hookCalls++
		if h == wantHash {
			if err := os.Remove(env.cache.BlobPath(h)); err != nil {
				t.Errorf("remove pooled blob: %v", err)
			}
		}
	}

	gotHash, err := env.adopter.writeBlobBytes(ctx, body)
	if err != nil {
		t.Fatalf("writeBlobBytes = %v, want clean fallthrough to write bytes", err)
	}
	if hookCalls != 1 {
		t.Fatalf("beforePoolRehash calls = %d, want 1", hookCalls)
	}
	if gotHash != wantHash {
		t.Errorf("hash = %s, want %s", gotHash, wantHash)
	}
	got, err := os.ReadFile(env.cache.BlobPath(wantHash))
	if err != nil || !bytes.Equal(got, body) {
		t.Errorf("pool file = %q (%v), want %q", got, err, body)
	}
	if _, err := env.cache.GetBlob(ctx, wantHash); err != nil {
		t.Errorf("GetBlob = %v, want row present", err)
	}
}

func TestPoolReuse_HeartbeatRefreshesZeroedAtBeforeRead(t *testing.T) {
	ctx := context.Background()

	t.Run("adoptMember", func(t *testing.T) {
		env := newAdoptionTestEnv(t)
		db := openFreshnessTestDB(t, env.cache)
		body := []byte("unreferenced pooled Sources bytes")
		hash, err := env.adopter.writeBlobBytes(ctx, body)
		if err != nil {
			t.Fatalf("seed blob: %v", err)
		}
		if _, err := db.Exec(`UPDATE blob SET refcount_zeroed_at = 1 WHERE hash = ?`, hash); err != nil {
			t.Fatalf("age refcount_zeroed_at: %v", err)
		}

		var hookRan bool
		env.adopter.beforePoolRehash = func(h string) {
			if h != hash {
				return
			}
			hookRan = true
			var zeroed sql.NullInt64
			if err := db.QueryRow(`SELECT refcount_zeroed_at FROM blob WHERE hash = ?`, hash).Scan(&zeroed); err != nil {
				t.Errorf("query refcount_zeroed_at: %v", err)
				return
			}
			if !zeroed.Valid || zeroed.Int64 <= 1 {
				t.Errorf("refcount_zeroed_at before hashFile = %v, want refreshed > 1", zeroed)
			}
			reaped, err := env.cache.RunBlobGCBatch(ctx, 100, 300)
			if err != nil {
				t.Errorf("RunBlobGCBatch: %v", err)
				return
			}
			if len(reaped) != 0 {
				t.Errorf("RunBlobGCBatch reaped %v while reading reused blob, want 0", reaped)
			}
		}

		m := ReleaseMember{Path: "main/source/Sources", SHA256: hash, Size: int64(len(body))}
		gotHash, reused, err := env.adopter.adoptMember(ctx, env.suite, m, probePath)
		if err != nil {
			t.Fatalf("adoptMember = %v, want nil", err)
		}
		if !hookRan {
			t.Fatal("beforePoolRehash hook did not run")
		}
		if !reused || gotHash != hash {
			t.Errorf("adoptMember = (%s, %v), want (%s, true)", gotHash, reused, hash)
		}
		if calls := env.fetcher.calls.Load(); calls != 0 {
			t.Errorf("upstream fetch calls = %d, want 0", calls)
		}
	})

	t.Run("writeBlobBytes", func(t *testing.T) {
		env := newAdoptionTestEnv(t)
		db := openFreshnessTestDB(t, env.cache)
		body := []byte("unreferenced pooled InRelease bytes")
		hash, err := env.adopter.writeBlobBytes(ctx, body)
		if err != nil {
			t.Fatalf("seed blob: %v", err)
		}
		if _, err := db.Exec(`UPDATE blob SET refcount_zeroed_at = 1 WHERE hash = ?`, hash); err != nil {
			t.Fatalf("age refcount_zeroed_at: %v", err)
		}

		var hookRan bool
		env.adopter.beforePoolRehash = func(h string) {
			if h != hash {
				return
			}
			hookRan = true
			var zeroed sql.NullInt64
			if err := db.QueryRow(`SELECT refcount_zeroed_at FROM blob WHERE hash = ?`, hash).Scan(&zeroed); err != nil {
				t.Errorf("query refcount_zeroed_at: %v", err)
				return
			}
			if !zeroed.Valid || zeroed.Int64 <= 1 {
				t.Errorf("refcount_zeroed_at before hashFile = %v, want refreshed > 1", zeroed)
			}
			reaped, err := env.cache.RunBlobGCBatch(ctx, 100, 300)
			if err != nil {
				t.Errorf("RunBlobGCBatch: %v", err)
				return
			}
			if len(reaped) != 0 {
				t.Errorf("RunBlobGCBatch reaped %v while reading reused blob, want 0", reaped)
			}
		}

		gotHash, err := env.adopter.writeBlobBytes(ctx, body)
		if err != nil {
			t.Fatalf("writeBlobBytes = %v, want nil", err)
		}
		if !hookRan {
			t.Fatal("beforePoolRehash hook did not run")
		}
		if gotHash != hash {
			t.Errorf("hash = %s, want %s", gotHash, hash)
		}
	})
}

func TestPoolReuse_ReapedDBRowRefusesDiskReuse(t *testing.T) {
	ctx := context.Background()

	t.Run("adoptMember", func(t *testing.T) {
		env := newAdoptionTestEnv(t)
		db := openFreshnessTestDB(t, env.cache)
		body := []byte("gc-reaped member awaiting post-commit unlink")
		hash, err := env.adopter.writeBlobBytes(ctx, body)
		if err != nil {
			t.Fatalf("seed blob: %v", err)
		}
		if _, err := db.Exec(`UPDATE blob SET refcount_zeroed_at = 1 WHERE hash = ?`, hash); err != nil {
			t.Fatalf("age refcount_zeroed_at: %v", err)
		}
		// Simulate RunBlobGCBatch committing DELETE before gc.runBlobPass unlinks the file.
		reaped, err := env.cache.RunBlobGCBatch(ctx, 100, 300)
		if err != nil || len(reaped) != 1 || reaped[0].Hash != hash {
			t.Fatalf("RunBlobGCBatch = %v, %v; want [%s]", reaped, err, hash)
		}
		if exists, err := env.cache.BlobExists(hash); err != nil || !exists {
			t.Fatalf("BlobExists = %v, %v; want file still on disk", exists, err)
		}
		if _, err := env.cache.GetBlob(ctx, hash); !errors.Is(err, cache.ErrNotFound) {
			t.Fatalf("GetBlob = %v, want ErrNotFound", err)
		}

		const memberPath = "main/source/Sources"
		env.fetcher.put("http://archive.ubuntu.com/ubuntu/dists/noble/"+memberPath, body)
		m := ReleaseMember{Path: memberPath, SHA256: hash, Size: int64(len(body))}

		gotHash, reused, err := env.adopter.adoptMember(ctx, env.suite, m, probePath)
		if err != nil {
			t.Fatalf("adoptMember = %v, want fallthrough fetch", err)
		}
		if reused {
			t.Errorf("reused = true, want false when DB blob row was already reaped")
		}
		if gotHash != hash {
			t.Errorf("hash = %s, want %s", gotHash, hash)
		}
		if calls := env.fetcher.calls.Load(); calls != 1 {
			t.Errorf("upstream fetch calls = %d, want 1", calls)
		}
		if _, err := env.cache.GetBlob(ctx, hash); err != nil {
			t.Errorf("GetBlob after refetch = %v, want row present", err)
		}
	})

	t.Run("writeBlobBytes", func(t *testing.T) {
		env := newAdoptionTestEnv(t)
		db := openFreshnessTestDB(t, env.cache)
		body := []byte("gc-reaped anchor awaiting post-commit unlink")
		hash, err := env.adopter.writeBlobBytes(ctx, body)
		if err != nil {
			t.Fatalf("seed blob: %v", err)
		}
		if _, err := db.Exec(`UPDATE blob SET refcount_zeroed_at = 1 WHERE hash = ?`, hash); err != nil {
			t.Fatalf("age refcount_zeroed_at: %v", err)
		}
		reaped, err := env.cache.RunBlobGCBatch(ctx, 100, 300)
		if err != nil || len(reaped) != 1 || reaped[0].Hash != hash {
			t.Fatalf("RunBlobGCBatch = %v, %v; want [%s]", reaped, err, hash)
		}

		// Removing tmp/ proves writeBlobBytes refuses disk reuse (which would
		// have returned nil via PutBlob without touching tmp/) and instead
		// falls through to NewTempBlob/Finalize/PutBlob.
		tmpDir := filepath.Join(env.cache.Dir(), "tmp")
		if err := os.RemoveAll(tmpDir); err != nil {
			t.Fatalf("remove tmp: %v", err)
		}
		if _, err := env.adopter.writeBlobBytes(ctx, body); err == nil {
			t.Fatal("writeBlobBytes reused a GC-reaped blob instead of falling through to NewTempBlob")
		}
		if _, err := env.cache.GetBlob(ctx, hash); !errors.Is(err, cache.ErrNotFound) {
			t.Fatalf("GetBlob = %v, want ErrNotFound (must not resurrect deleted row)", err)
		}

		// Once tmp/ is restored (and even after gc.runBlobPass unlinks the
		// file), writeBlobBytes cleanly writes the bytes and inserts the row.
		if err := os.MkdirAll(tmpDir, 0o750); err != nil {
			t.Fatalf("mkdir tmp: %v", err)
		}
		if err := os.Remove(env.cache.BlobPath(hash)); err != nil {
			t.Fatalf("unlink reaped blob: %v", err)
		}
		gotHash, err := env.adopter.writeBlobBytes(ctx, body)
		if err != nil {
			t.Fatalf("writeBlobBytes after unlink = %v, want nil", err)
		}
		if gotHash != hash {
			t.Errorf("hash = %s, want %s", gotHash, hash)
		}
		got, err := os.ReadFile(env.cache.BlobPath(hash))
		if err != nil || !bytes.Equal(got, body) {
			t.Errorf("pool file = %q (%v), want %q", got, err, body)
		}
		if _, err := env.cache.GetBlob(ctx, hash); err != nil {
			t.Errorf("GetBlob = %v, want row present", err)
		}
	})
}

func TestPoolReuse_NonENOENTErrorStillFailsClosed(t *testing.T) {
	ctx := context.Background()

	t.Run("adoptMember", func(t *testing.T) {
		env := newAdoptionTestEnv(t)
		body := []byte("non-enoent member bytes")
		hash, err := env.adopter.writeBlobBytes(ctx, body)
		if err != nil {
			t.Fatalf("seed blob: %v", err)
		}
		env.fetcher.put("http://archive.ubuntu.com/ubuntu/dists/noble/main/source/Sources", body)
		env.adopter.beforePoolRehash = func(h string) {
			if h != hash {
				return
			}
			p := env.cache.BlobPath(h)
			if err := os.Remove(p); err != nil {
				t.Errorf("remove: %v", err)
				return
			}
			if err := os.Mkdir(p, 0o750); err != nil {
				t.Errorf("mkdir: %v", err)
			}
		}

		m := ReleaseMember{Path: "main/source/Sources", SHA256: hash, Size: int64(len(body))}
		_, _, err = env.adopter.adoptMember(ctx, env.suite, m, probePath)
		if !errors.Is(err, ErrAdoptionDBFailed) {
			t.Fatalf("adoptMember = %v, want ErrAdoptionDBFailed on non-ENOENT rehash error", err)
		}
		if calls := env.fetcher.calls.Load(); calls != 0 {
			t.Errorf("upstream fetch calls = %d, want 0", calls)
		}
	})

	t.Run("writeBlobBytes", func(t *testing.T) {
		env := newAdoptionTestEnv(t)
		body := []byte("non-enoent anchor bytes")
		hash, err := env.adopter.writeBlobBytes(ctx, body)
		if err != nil {
			t.Fatalf("seed blob: %v", err)
		}
		env.adopter.beforePoolRehash = func(h string) {
			if h != hash {
				return
			}
			p := env.cache.BlobPath(h)
			if err := os.Remove(p); err != nil {
				t.Errorf("remove: %v", err)
				return
			}
			if err := os.Mkdir(p, 0o750); err != nil {
				t.Errorf("mkdir: %v", err)
			}
		}

		if _, err := env.adopter.writeBlobBytes(ctx, body); err == nil {
			t.Fatal("writeBlobBytes = nil, want error on non-ENOENT rehash failure")
		}
	})
}
