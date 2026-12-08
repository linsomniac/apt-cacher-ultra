package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/config"
	"github.com/linsomniac/apt-cacher-ultra/internal/fetch"
)

// TestServe_UpstreamAuthHostNotAllowed: an [[upstream_auth]] rule for a
// host upstream.allowed_host_regex refuses is a startup error naming both
// keys, not a scope that silently never matches.
func TestServe_UpstreamAuthHostNotAllowed(t *testing.T) {
	cfg := minimalCfg(t.TempDir(), nil) // allows ^127\.0\.0\.1$ only
	cfg.UpstreamAuth = []config.UpstreamAuthRule{
		{Host: "127.0.0.1", PathPrefix: "/", ClientAuth: "upstream"},
		{Host: "private.example.com", PathPrefix: "/repo/", ClientAuth: "upstream"},
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = serveListeners(ctx, cfg, silentBuildLogger(), ln, nil, nil, nil)
	if err == nil || ctx.Err() != nil {
		t.Fatalf("serveListeners = %v, want a startup error", err)
	}
	for _, want := range []string{"upstream_auth[1].host", "private.example.com", "upstream.allowed_host_regex"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

// TestServe_UpstreamAuthHostRemapped (final review F4): a rule for a host a
// [[remap]] (the user's or a built-in one) maps to another canonical host
// could never match (requests are keyed under the remap's target), so it
// is a startup error naming the key, the host written and the host to
// write instead. A host that remaps to itself is fine.
func TestServe_UpstreamAuthHostRemapped(t *testing.T) {
	for name, c := range map[string]struct {
		remap []config.RemapRule
		host  string
		canon string
	}{
		"user remap":     {[]config.RemapRule{{MatchHostRegex: `^mirror\.example\.com$`, CanonicalHost: "127.0.0.1"}}, "mirror.example.com", "127.0.0.1"},
		"built-in remap": {nil, "us.archive.ubuntu.com", "archive.ubuntu.com"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := minimalCfg(t.TempDir(), nil)
			cfg.Upstream.AllowedHostRegex = append(cfg.Upstream.AllowedHostRegex, `^mirror\.example\.com$`, `archive\.ubuntu\.com$`)
			cfg.Remap = c.remap
			cfg.UpstreamAuth = []config.UpstreamAuthRule{
				{Host: "127.0.0.1", PathPrefix: "/", ClientAuth: "upstream"},
				{Host: c.host, PathPrefix: "/", ClientAuth: "upstream"},
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err = serveListeners(ctx, cfg, silentBuildLogger(), ln, nil, nil, nil)
			if err == nil || ctx.Err() != nil {
				t.Fatalf("serveListeners = %v, want a startup error", err)
			}
			for _, want := range []string{"upstream_auth[1].host", `"` + c.host + `"`, `"` + c.canon + `"`} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %q", err, want)
				}
			}
		})
	}
	// A canonical host a built-in remap maps to itself passes the check:
	// the start-up error is the next rule's (an allowlist refusal).
	cfg := minimalCfg(t.TempDir(), nil)
	cfg.Upstream.AllowedHostRegex = append(cfg.Upstream.AllowedHostRegex, `^archive\.ubuntu\.com$`)
	cfg.UpstreamAuth = []config.UpstreamAuthRule{
		{Host: "archive.ubuntu.com", PathPrefix: "/", ClientAuth: "upstream"},
		{Host: "private.example.com", PathPrefix: "/", ClientAuth: "upstream"},
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = serveListeners(ctx, cfg, silentBuildLogger(), ln, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "upstream_auth[1].host") || strings.Contains(err.Error(), "remapped") {
		t.Fatalf("serveListeners = %v, want the allowlist error of upstream_auth[1]", err)
	}
}

// TestServe_UpstreamAuthCredentialsFileUnloadable: a credentials_file that
// cannot be loaded — missing, or unusable — is a startup error naming the
// config key and the path, never the file's content.
func TestServe_UpstreamAuthCredentialsFileUnloadable(t *testing.T) {
	dir := t.TempDir()
	unusable := filepath.Join(dir, "unusable.conf")
	// An unknown token makes the file unparsable; the password must not
	// appear in the error.
	if err := os.WriteFile(unusable, []byte("machine 127.0.0.1 login u password s3cret-in-file bogus-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"missing":  filepath.Join(dir, "missing.conf"),
		"unusable": unusable,
	} {
		t.Run(name, func(t *testing.T) {
			cfg := minimalCfg(t.TempDir(), nil)
			cfg.UpstreamAuth = []config.UpstreamAuthRule{
				{Host: "127.0.0.1", PathPrefix: "/", ClientAuth: "none", CredentialsFile: path},
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err = serveListeners(ctx, cfg, silentBuildLogger(), ln, nil, nil, nil)
			if err == nil || ctx.Err() != nil {
				t.Fatalf("serveListeners = %v, want a startup error", err)
			}
			for _, want := range []string{"upstream_auth[0].credentials_file", path} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %q", err, want)
				}
			}
			for _, secret := range []string{"s3cret-in-file", "bogus-token"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error %q quotes the file's content %q", err, secret)
				}
			}
		})
	}
}

// TestUpstreamAuthStartAttrs: the start line's upstream_auth field lists
// each rule's host, path_prefix, client_auth and whether it has a
// credentials file — never the file's path — and is absent without rules,
// so the line of a daemon without [[upstream_auth]] is unchanged.
func TestUpstreamAuthStartAttrs(t *testing.T) {
	if got := upstreamAuthStartAttrs(nil); got != nil {
		t.Errorf("no rules: %v, want nothing", got)
	}
	got := upstreamAuthStartAttrs([]config.UpstreamAuthRule{
		{Host: "esm.example", PathPrefix: "/", ClientAuth: "upstream"},
		{Host: "idx.example", PathPrefix: "/repo/", ClientAuth: "none", CredentialsFile: "/etc/secret/path.conf"},
		{Host: "both.example", PathPrefix: "/", ClientAuth: "upstream", CredentialsFile: "/etc/secret/path.conf"},
	})
	if len(got) != 2 || got[0] != "upstream_auth" {
		t.Fatalf("attrs %v, want one upstream_auth field", got)
	}
	b, err := json.Marshal(got[1])
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"host":"esm.example","path_prefix":"/","client_auth":"upstream","credentials":false},` +
		`{"host":"idx.example","path_prefix":"/repo/","client_auth":"none","credentials":true},` +
		`{"host":"both.example","path_prefix":"/","client_auth":"upstream","credentials":true}]`
	if string(b) != want {
		t.Errorf("upstream_auth = %s, want %s", b, want)
	}
	if strings.Contains(fmt.Sprint(got), "secret") {
		t.Errorf("attrs %v carry the credentials file's path", got)
	}
}

// TestHandlerConfig_CarriesTheClientCheck: the check's dependencies reach
// the handler: the fetch client as Prober, its own per-host limiter (not
// the download limiter) and min(connect + idle-read timeout, 30 s).
func TestHandlerConfig_CarriesTheClientCheck(t *testing.T) {
	cfg := minimalCfg(t.TempDir(), nil)
	cfg.Upstream.ConnectTimeout.Duration = 5 * time.Second
	cfg.Upstream.IdleReadTimeout.Duration = 7 * time.Second
	c, fetcher, hosts := newAdoptionWiringDeps(t)
	hc := handlerConfig(cfg, nil, c, fetcher, hosts, silentBuildLogger(), nil, nil)
	if p, ok := hc.Prober.(*fetch.Client); !ok || p != fetcher {
		t.Errorf("Prober=%v, want the fetch client", hc.Prober)
	}
	if hc.CheckLimiter == nil || hc.CheckLimiter == hosts {
		t.Errorf("CheckLimiter=%p (host limiter %p), want its own", hc.CheckLimiter, hosts)
	}
	if hc.CheckTimeout != 12*time.Second {
		t.Errorf("CheckTimeout=%v, want 12s", hc.CheckTimeout)
	}
	cfg.Upstream.IdleReadTimeout.Duration = time.Minute
	if hc := handlerConfig(cfg, nil, c, fetcher, hosts, silentBuildLogger(), nil, nil); hc.CheckTimeout != 30*time.Second {
		t.Errorf("CheckTimeout=%v, want the 30s cap", hc.CheckTimeout)
	}
}
