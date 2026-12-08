package main

import (
	"context"
	"net"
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
