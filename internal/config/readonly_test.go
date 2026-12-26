package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadReadOnly_SkipsWriteProbes(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "cache")
	dbDir := filepath.Join(root, "db")
	for _, d := range []string{cacheDir, dbDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("mkdir %q: %v", d, err)
		}
	}
	// Default tls_mitm.enabled is true and defaults ca_storage_dir to
	// <cache.dir>/ca; LoadReadOnly must skip write probes for cache.dir,
	// cache.db_dir, and tls_mitm.ca_storage_dir.
	cfgPath := writeTOML(t, root, "config.toml", fmt.Sprintf("[cache]\ndir = %q\ndb_dir = %q\n", cacheDir, dbDir))

	t.Cleanup(func() {
		_ = os.Chmod(cacheDir, 0o750)
		_ = os.Chmod(dbDir, 0o750)
	})
	if err := os.Chmod(cacheDir, 0o555); err != nil {
		t.Fatalf("chmod cacheDir: %v", err)
	}
	if err := os.Chmod(dbDir, 0o555); err != nil {
		t.Fatalf("chmod dbDir: %v", err)
	}

	if os.Geteuid() != 0 {
		if _, err := Load(cfgPath); err == nil || !strings.Contains(err.Error(), "not writable") {
			t.Fatalf("Load on read-only dirs: err = %v, want not writable", err)
		}
	}

	cfg, err := LoadReadOnly(cfgPath)
	if err != nil {
		t.Fatalf("LoadReadOnly on read-only dirs: %v", err)
	}
	if cfg.Cache.Dir != cacheDir || cfg.Cache.DBDir != dbDir {
		t.Fatalf("unexpected cache dirs: dir=%q db_dir=%q", cfg.Cache.Dir, cfg.Cache.DBDir)
	}

	// Ensure no write-probe files exist in either directory.
	for _, d := range []string{cacheDir, dbDir} {
		entries, err := os.ReadDir(d)
		if err != nil {
			t.Fatalf("ReadDir %q: %v", d, err)
		}
		if len(entries) != 0 {
			t.Errorf("unexpected entries in %q: %v", d, entries)
		}
	}
}

func TestLoadReadOnly_StillRejectsMissingCacheDir(t *testing.T) {
	root := t.TempDir()
	missing := filepath.Join(root, "does-not-exist")
	cfgPath := writeTOML(t, root, "config.toml", fmt.Sprintf("[cache]\ndir = %q\n", missing))

	if _, err := LoadReadOnly(cfgPath); err == nil {
		t.Fatal("LoadReadOnly succeeded for missing cache.dir")
	}
}
