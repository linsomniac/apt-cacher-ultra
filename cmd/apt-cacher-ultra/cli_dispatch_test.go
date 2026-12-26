package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/linsomniac/apt-cacher-ultra/internal/cache"
)

func TestRunCLI_RejectsMissingOrUnknownSubcommandsAndPositionalArgs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		args           []string
		wantCode       int
		wantStderrSubs []string
	}{
		{
			name:           "ca missing subcommand",
			args:           []string{"ca"},
			wantCode:       1,
			wantStderrSubs: []string{"usage:", "ca print"},
		},
		{
			name:           "ca unknown subcommand",
			args:           []string{"ca", "typo"},
			wantCode:       1,
			wantStderrSubs: []string{"unknown subcommand", `"typo"`, "usage:", "ca print"},
		},
		{
			name:           "packages missing subcommand",
			args:           []string{"packages"},
			wantCode:       1,
			wantStderrSubs: []string{"usage:", "packages <list|copy>"},
		},
		{
			name:           "packages unknown subcommand",
			args:           []string{"packages", "typo"},
			wantCode:       1,
			wantStderrSubs: []string{"unknown subcommand", `"typo"`, "usage:", "packages <list|copy>"},
		},
		{
			name:           "acme missing subcommand",
			args:           []string{"acme"},
			wantCode:       1,
			wantStderrSubs: []string{"usage: apt-cacher-ultra acme dns-providers"},
		},
		{
			name:           "acme unknown subcommand",
			args:           []string{"acme", "typo"},
			wantCode:       1,
			wantStderrSubs: []string{"usage: apt-cacher-ultra acme dns-providers"},
		},
		{
			name:           "unknown top-level positional arg",
			args:           []string{"unknown"},
			wantCode:       2,
			wantStderrSubs: []string{"unexpected argument", `"unknown"`, "Usage: apt-cacher-ultra"},
		},
		{
			name:           "stray positional arg after -config",
			args:           []string{"-config", "/tmp/config.toml", "extra"},
			wantCode:       2,
			wantStderrSubs: []string{"unexpected argument", `"extra"`, "Usage: apt-cacher-ultra"},
		},
		{
			name:           "subcommand placed after -config",
			args:           []string{"-config", "/tmp/config.toml", "ca", "print"},
			wantCode:       2,
			wantStderrSubs: []string{"unexpected argument", `"ca"`, "Usage: apt-cacher-ultra"},
		},
		{
			name:           "stray positional arg with --print-apt-conf",
			args:           []string{"--print-apt-conf", "extra"},
			wantCode:       2,
			wantStderrSubs: []string{"unexpected argument", `"extra"`, "Usage: apt-cacher-ultra"},
		},
		{
			name:           "stray positional arg with -version",
			args:           []string{"-version", "extra"},
			wantCode:       2,
			wantStderrSubs: []string{"unexpected argument", `"extra"`, "Usage: apt-cacher-ultra"},
		},
		{
			name:           "ca print stray positional arg",
			args:           []string{"ca", "print", "extra"},
			wantCode:       3,
			wantStderrSubs: []string{"unexpected positional", `"extra"`, "Usage: apt-cacher-ultra ca print"},
		},
		{
			name:           "unknown top-level flag",
			args:           []string{"-bogus-flag"},
			wantCode:       2,
			wantStderrSubs: []string{"flag provided but not defined", "-bogus-flag", "Usage: apt-cacher-ultra"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			daemonStarted := false
			var stdout, stderr bytes.Buffer
			code := runCLI(tc.args, &stdout, &stderr, func(cfgPath string) error {
				daemonStarted = true
				return nil
			})
			if daemonStarted {
				t.Fatalf("daemon must not start for args %q", tc.args)
			}
			if code != tc.wantCode {
				t.Errorf("exit code = %d, want %d; stderr=%q", code, tc.wantCode, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout should be empty, got %q", stdout.String())
			}
			for _, sub := range tc.wantStderrSubs {
				if !strings.Contains(stderr.String(), sub) {
					t.Errorf("stderr missing %q; got %q", sub, stderr.String())
				}
			}
		})
	}
}

func TestRunCLI_ValidInvocationsPreserved(t *testing.T) {
	t.Parallel()

	t.Run("default daemon launch", func(t *testing.T) {
		t.Parallel()
		var gotCfg string
		var stdout, stderr bytes.Buffer
		code := runCLI(nil, &stdout, &stderr, func(cfgPath string) error {
			gotCfg = cfgPath
			return nil
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		if gotCfg != "/etc/apt-cacher-ultra/config.toml" {
			t.Errorf("configPath = %q, want default path", gotCfg)
		}
	})

	t.Run("daemon launch with --config", func(t *testing.T) {
		t.Parallel()
		var gotCfg string
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"--config", "/custom/config.toml"}, &stdout, &stderr, func(cfgPath string) error {
			gotCfg = cfgPath
			return nil
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		if gotCfg != "/custom/config.toml" {
			t.Errorf("configPath = %q, want /custom/config.toml", gotCfg)
		}
	})

	t.Run("-version prints version without starting daemon", func(t *testing.T) {
		t.Parallel()
		daemonStarted := false
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"-version"}, &stdout, &stderr, func(string) error {
			daemonStarted = true
			return nil
		})
		if daemonStarted {
			t.Fatalf("daemon must not start for -version")
		}
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		if strings.TrimSpace(stdout.String()) != Version {
			t.Errorf("stdout = %q, want %q", stdout.String(), Version)
		}
	})

	t.Run("-h prints usage and exits 0 without starting daemon", func(t *testing.T) {
		t.Parallel()
		daemonStarted := false
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"-h"}, &stdout, &stderr, func(string) error {
			daemonStarted = true
			return nil
		})
		if daemonStarted {
			t.Fatalf("daemon must not start for -h")
		}
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "Usage: apt-cacher-ultra") {
			t.Errorf("stderr should include usage, got %q", stderr.String())
		}
	})

	t.Run("--print-apt-conf routes without starting daemon", func(t *testing.T) {
		t.Parallel()
		cfg, _ := writeAptConfFixture(t, "127.0.0.1:3142", "", false, "")
		daemonStarted := false
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"--print-apt-conf", "-config", cfg}, &stdout, &stderr, func(string) error {
			daemonStarted = true
			return nil
		})
		if daemonStarted {
			t.Fatalf("daemon must not start for --print-apt-conf")
		}
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), `Acquire::http::Proxy "http://127.0.0.1:3142"`) {
			t.Errorf("stdout missing proxy snippet: %q", stdout.String())
		}
	})

	t.Run("acme dns-providers routes without starting daemon", func(t *testing.T) {
		t.Parallel()
		daemonStarted := false
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"acme", "dns-providers"}, &stdout, &stderr, func(string) error {
			daemonStarted = true
			return nil
		})
		if daemonStarted {
			t.Fatalf("daemon must not start for acme dns-providers")
		}
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		if strings.TrimSpace(stdout.String()) == "" {
			t.Errorf("expected non-empty provider list")
		}
	})

	t.Run("ca print routes without starting daemon", func(t *testing.T) {
		t.Parallel()
		cfg := writeMinimalConfig(t, true, "allow_unconstrained_ca = true\n")
		daemonStarted := false
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"ca", "print", "-config", cfg}, &stdout, &stderr, func(string) error {
			daemonStarted = true
			return nil
		})
		if daemonStarted {
			t.Fatalf("daemon must not start for ca print")
		}
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		if !strings.HasPrefix(stdout.String(), "-----BEGIN CERTIFICATE-----") {
			t.Errorf("expected PEM certificate, got %q", stdout.String())
		}
	})

	t.Run("packages list routes without starting daemon", func(t *testing.T) {
		t.Parallel()
		cfg, cacheDir := writePackagesConfig(t)
		seedCacheDebs(t, cacheDir, func(c *cache.Cache, put func(scheme, host, path, content string) string) {})
		daemonStarted := false
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"packages", "list", "-config", cfg}, &stdout, &stderr, func(string) error {
			daemonStarted = true
			return nil
		})
		if daemonStarted {
			t.Fatalf("daemon must not start for packages list")
		}
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "NAME") {
			t.Errorf("expected table header, got %q", stdout.String())
		}
	})

	t.Run("packages copy routes without starting daemon", func(t *testing.T) {
		t.Parallel()
		cfg, cacheDir := writePackagesConfig(t)
		seedCacheDebs(t, cacheDir, func(c *cache.Cache, put func(scheme, host, path, content string) string) {
			put("http", "archive.ubuntu.com", "/pool/foo_1.0_amd64.deb", "deb-body")
		})
		dest := filepath.Join(t.TempDir(), "foo.deb")
		daemonStarted := false
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"packages", "copy", "-config", cfg, "foo_1.0_amd64.deb", dest}, &stdout, &stderr, func(string) error {
			daemonStarted = true
			return nil
		})
		if daemonStarted {
			t.Fatalf("daemon must not start for packages copy")
		}
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		got, err := os.ReadFile(dest)
		if err != nil {
			t.Fatalf("read copied deb: %v", err)
		}
		if string(got) != "deb-body" {
			t.Errorf("copied contents = %q, want %q", got, "deb-body")
		}
	})
}
