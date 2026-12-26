package cache

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func seedReadOnlyTestCache(t *testing.T, dir, dbDir string) (hash string, body string) {
	t.Helper()
	ctx := context.Background()
	c, err := OpenWithDBDir(ctx, dir, dbDir, discardSlog())
	if err != nil {
		t.Fatalf("OpenWithDBDir: %v", err)
	}
	body = "cached deb payload"
	w, err := c.NewTempBlob()
	if err != nil {
		_ = c.Close()
		t.Fatalf("NewTempBlob: %v", err)
	}
	if _, err := w.Write([]byte(body)); err != nil {
		_ = w.Abort()
		_ = c.Close()
		t.Fatalf("Write: %v", err)
	}
	hash, err = w.Finalize(int64(len(body)))
	if err != nil {
		_ = c.Close()
		t.Fatalf("Finalize: %v", err)
	}
	if err := c.PutBlob(ctx, hash, int64(len(body))); err != nil {
		_ = c.Close()
		t.Fatalf("PutBlob: %v", err)
	}
	if err := c.PutURLPath(ctx, URLPath{
		CanonicalScheme: "http",
		CanonicalHost:   "archive.ubuntu.com",
		Path:            "/pool/main/f/foo/foo_1.0_amd64.deb",
		BlobHash:        &hash,
		UpstreamURL:     "http://archive.ubuntu.com/pool/main/f/foo/foo_1.0_amd64.deb",
	}); err != nil {
		_ = c.Close()
		t.Fatalf("PutURLPath: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return hash, body
}

func assertNoSidecars(t *testing.T, dbDir string) {
	t.Helper()
	for _, name := range []string{"cache.db-wal", "cache.db-shm", "cache.db-journal"} {
		if _, err := os.Stat(filepath.Join(dbDir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("unexpected sidecar %s in %q: err=%v", name, dbDir, err)
		}
	}
}

func fileSHA256(t *testing.T, path string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %q: %v", path, err)
	}
	return sha256.Sum256(b)
}

func TestOpenReadOnly_MissingDBDoesNotCreateFilesOrDirs(t *testing.T) {
	ctx := context.Background()

	t.Run("missing_directories", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "no-such-cache")
		dbDir := filepath.Join(root, "no-such-db")

		c, err := OpenReadOnly(ctx, dir, dbDir)
		if err == nil {
			_ = c.Close()
			t.Fatal("OpenReadOnly succeeded on missing directories")
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("err = %v, want wrapping os.ErrNotExist", err)
		}
		for _, p := range []string{dir, dbDir} {
			if _, stErr := os.Stat(p); !errors.Is(stErr, os.ErrNotExist) {
				t.Errorf("OpenReadOnly created directory %q: %v", p, stErr)
			}
		}
	})

	t.Run("empty_existing_dir", func(t *testing.T) {
		dir := t.TempDir()
		c, err := OpenReadOnly(ctx, dir, "")
		if err == nil {
			_ = c.Close()
			t.Fatal("OpenReadOnly succeeded when cache.db does not exist")
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("err = %v, want wrapping os.ErrNotExist", err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		if len(entries) != 0 {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Errorf("OpenReadOnly created unexpected entries in empty dir: %v", names)
		}
	})
}

func TestOpenReadOnly_ReadOnlyDirAndDB(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	hash, _ := seedReadOnlyTestCache(t, dir, "")
	assertNoSidecars(t, dir)

	dbPath := filepath.Join(dir, "cache.db")
	beforeHash := fileSHA256(t, dbPath)

	// Restore permissions before t.TempDir cleanup removes the tree.
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o750)
		_ = os.Chmod(dbPath, 0o640)
	})
	if err := os.Chmod(dbPath, 0o444); err != nil {
		t.Fatalf("chmod cache.db 0444: %v", err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("chmod dir 0555: %v", err)
	}

	c, err := OpenReadOnly(ctx, dir, "")
	if err != nil {
		t.Fatalf("OpenReadOnly on 0555/0444 cache: %v", err)
	}
	defer func() { _ = c.Close() }()

	if err := c.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	debs, err := c.ListCachedDebs(ctx, "")
	if err != nil {
		t.Fatalf("ListCachedDebs: %v", err)
	}
	if len(debs) != 1 || debs[0].Filename != "foo_1.0_amd64.deb" || debs[0].BlobHash != hash {
		t.Fatalf("ListCachedDebs = %+v, want 1 row with hash %s", debs, hash)
	}
	matches, err := c.LookupCachedDebByName(ctx, "foo_1.0_amd64.deb")
	if err != nil {
		t.Fatalf("LookupCachedDebByName: %v", err)
	}
	if len(matches) != 1 || matches[0].BlobHash != hash {
		t.Fatalf("LookupCachedDebByName = %+v, want hash %s", matches, hash)
	}

	// Mutating Cache methods must fail immediately with ErrReadOnly.
	if err := c.PutBlob(ctx, hash, 1); !errors.Is(err, ErrReadOnly) {
		t.Errorf("PutBlob err = %v, want ErrReadOnly", err)
	}
	if err := c.PutURLPath(ctx, URLPath{
		CanonicalScheme: "http",
		CanonicalHost:   "archive.ubuntu.com",
		Path:            "/pool/other.deb",
		BlobHash:        &hash,
		UpstreamURL:     "http://archive.ubuntu.com/pool/other.deb",
	}); !errors.Is(err, ErrReadOnly) {
		t.Errorf("PutURLPath err = %v, want ErrReadOnly", err)
	}
	if err := c.TouchSuite(ctx, SuiteKey{
		CanonicalScheme: "http",
		CanonicalHost:   "archive.ubuntu.com",
		SuitePath:       "/dists/noble",
	}); !errors.Is(err, ErrReadOnly) {
		t.Errorf("TouchSuite err = %v, want ErrReadOnly", err)
	}

	// SQLite itself must also reject direct writes (mode=ro + query_only=ON).
	if _, err := c.db.ExecContext(ctx, `INSERT INTO blob (hash, size, created_at) VALUES (?, 1, 0)`,
		strings.Repeat("a", 64)); err == nil {
		t.Error("direct SQLite INSERT succeeded on read-only DB, want error")
	}

	// Close must be safe (no panic on nil closeCh) and idempotent.
	if err := c.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	assertNoSidecars(t, dir)
	if afterHash := fileSHA256(t, dbPath); afterHash != beforeHash {
		t.Error("cache.db bytes changed during read-only open/query/close")
	}
}

func TestOpenReadOnly_WritableCleanDBLeavesNoSidecars(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbDir := filepath.Join(t.TempDir(), "database ?#%")
	hash, _ := seedReadOnlyTestCache(t, dir, dbDir)
	assertNoSidecars(t, dbDir)

	dbPath := filepath.Join(dbDir, "cache.db")
	beforeHash := fileSHA256(t, dbPath)

	c, err := OpenReadOnly(ctx, dir, dbDir)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	debs, err := c.ListCachedDebs(ctx, "foo")
	if err != nil {
		_ = c.Close()
		t.Fatalf("ListCachedDebs: %v", err)
	}
	if len(debs) != 1 || debs[0].BlobHash != hash {
		_ = c.Close()
		t.Fatalf("ListCachedDebs = %+v", debs)
	}
	// Even while open, no WAL/SHM files should be created for a cleanly closed DB.
	assertNoSidecars(t, dbDir)
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertNoSidecars(t, dbDir)
	if afterHash := fileSHA256(t, dbPath); afterHash != beforeHash {
		t.Error("cache.db bytes changed during read-only open/query/close")
	}
}

func TestOpenReadOnly_LiveConcurrentWALReader(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	rw, err := Open(ctx, dir, discardSlog())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = rw.Close() }()

	put := func(path, body string) string {
		t.Helper()
		w, err := rw.NewTempBlob()
		if err != nil {
			t.Fatalf("NewTempBlob: %v", err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatalf("Write: %v", err)
		}
		h, err := w.Finalize(int64(len(body)))
		if err != nil {
			t.Fatalf("Finalize: %v", err)
		}
		if err := rw.PutBlob(ctx, h, int64(len(body))); err != nil {
			t.Fatalf("PutBlob: %v", err)
		}
		if err := rw.PutURLPath(ctx, URLPath{
			CanonicalScheme: "http",
			CanonicalHost:   "archive.ubuntu.com",
			Path:            path,
			BlobHash:        &h,
			UpstreamURL:     "http://archive.ubuntu.com" + path,
		}); err != nil {
			t.Fatalf("PutURLPath: %v", err)
		}
		return h
	}

	h1 := put("/pool/one_1.0_amd64.deb", "one")

	ro, err := OpenReadOnly(ctx, dir, "")
	if err != nil {
		t.Fatalf("OpenReadOnly alongside live writer: %v", err)
	}
	defer func() { _ = ro.Close() }()

	debs, err := ro.ListCachedDebs(ctx, "")
	if err != nil {
		t.Fatalf("ListCachedDebs #1: %v", err)
	}
	if len(debs) != 1 || debs[0].BlobHash != h1 {
		t.Fatalf("ListCachedDebs #1 = %+v, want h1=%s", debs, h1)
	}

	// A subsequent write committed to the active WAL must also become visible.
	h2 := put("/pool/two_2.0_amd64.deb", "two")
	debs, err = ro.ListCachedDebs(ctx, "")
	if err != nil {
		t.Fatalf("ListCachedDebs #2: %v", err)
	}
	if len(debs) != 2 || debs[0].BlobHash != h1 || debs[1].BlobHash != h2 {
		t.Fatalf("ListCachedDebs #2 = %+v, want [%s, %s]", debs, h1, h2)
	}
}

func TestOpenReadOnly_UnmigratedOlderSchemaDoesNotMutate(t *testing.T) {
	ctx := context.Background()

	t.Run("older_schema_v1", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "cache.db")

		// Seed a v1 schema DB directly and close it cleanly.
		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		if err := applyMigration(ctx, rawDB, 0); err != nil {
			_ = rawDB.Close()
			t.Fatalf("applyMigration(0): %v", err)
		}
		if err := rawDB.Close(); err != nil {
			t.Fatalf("rawDB.Close: %v", err)
		}

		beforeHash := fileSHA256(t, dbPath)

		c, err := OpenReadOnly(ctx, dir, "")
		if err == nil {
			_ = c.Close()
			t.Fatal("OpenReadOnly succeeded on unmigrated v1 schema")
		}
		if !strings.Contains(err.Error(), "needs migration") {
			t.Errorf("error = %q, want mention of migration", err)
		}

		// DB bytes and schema_version must be completely untouched, and no
		// subdirectories or WAL/SHM sidecar files may have been created.
		if afterHash := fileSHA256(t, dbPath); afterHash != beforeHash {
			t.Error("OpenReadOnly mutated unmigrated v1 cache.db")
		}
		for _, name := range []string{"pool", "tmp", "staging", "cache.db-wal", "cache.db-shm"} {
			if _, stErr := os.Stat(filepath.Join(dir, name)); !errors.Is(stErr, os.ErrNotExist) {
				t.Errorf("OpenReadOnly created %q on unmigrated DB: %v", name, stErr)
			}
		}

		verifyDB, err := openDBReadOnly(ctx, dbPath, true)
		if err != nil {
			t.Fatalf("reopen verify: %v", err)
		}
		defer func() { _ = verifyDB.Close() }()
		v, err := readSchemaVersion(ctx, verifyDB)
		if err != nil {
			t.Fatalf("readSchemaVersion: %v", err)
		}
		if v != 1 {
			t.Errorf("schema_version after OpenReadOnly = %d, want 1", v)
		}
	})

	t.Run("uninitialized_empty_db", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "cache.db")
		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		if _, err := rawDB.ExecContext(ctx, `CREATE TABLE unrelated (id INTEGER)`); err != nil {
			_ = rawDB.Close()
			t.Fatalf("create table: %v", err)
		}
		if err := rawDB.Close(); err != nil {
			t.Fatalf("rawDB.Close: %v", err)
		}
		beforeHash := fileSHA256(t, dbPath)

		c, err := OpenReadOnly(ctx, dir, "")
		if err == nil {
			_ = c.Close()
			t.Fatal("OpenReadOnly succeeded on uninitialized DB")
		}
		if !strings.Contains(err.Error(), "uninitialized") {
			t.Errorf("error = %q, want mention of uninitialized", err)
		}
		if afterHash := fileSHA256(t, dbPath); afterHash != beforeHash {
			t.Error("OpenReadOnly mutated uninitialized cache.db")
		}
	})

	t.Run("future_schema_version", func(t *testing.T) {
		dir := t.TempDir()
		rw, err := Open(ctx, dir, discardSlog())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := rw.db.ExecContext(ctx, `UPDATE schema_version SET version = ?`, CurrentSchemaVersion+1); err != nil {
			_ = rw.Close()
			t.Fatalf("bump version: %v", err)
		}
		if err := rw.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		dbPath := filepath.Join(dir, "cache.db")
		beforeHash := fileSHA256(t, dbPath)

		c, err := OpenReadOnly(ctx, dir, "")
		if err == nil {
			_ = c.Close()
			t.Fatal("OpenReadOnly succeeded on future schema version")
		}
		if !strings.Contains(err.Error(), "newer than this binary supports") {
			t.Errorf("error = %q, want mention of newer schema", err)
		}
		if afterHash := fileSHA256(t, dbPath); afterHash != beforeHash {
			t.Error("OpenReadOnly mutated future-schema cache.db")
		}
		assertNoSidecars(t, dir)
	})
}
