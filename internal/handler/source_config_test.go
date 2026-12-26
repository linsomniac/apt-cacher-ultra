package handler

import (
	"bytes"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/linsomniac/apt-cacher-ultra/internal/cache"
	"github.com/linsomniac/apt-cacher-ultra/internal/simtest"
)

func TestServeHTTP_ExcludedArchitectureDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		name, suite, path, arch string
		arches                  []string
		enabled, wantHint       bool
	}{
		{"binary only", "/dists/forky", "/main/source/Sources.gz", "source", []string{"amd64"}, true, true},
		{"flat source", "/flat", "/Sources.gz", "source", []string{"amd64"}, true, true},
		{"flat packages", "/flat", "/Packages.gz", "all", []string{"amd64"}, true, false},
		{"excluded binary", "/dists/forky", "/main/binary-riscv64/Packages.xz", "riscv64", []string{"amd64", "source"}, true, true},
		{"excluded binary zst", "/dists/forky", "/main/binary-riscv64/Packages.zst", "riscv64", []string{"amd64"}, true, true},
		{"included binary", "/dists/forky", "/main/binary-riscv64/Packages", "riscv64", []string{"riscv64"}, true, false},
		{"always included", "/dists/forky", "/main/binary-all/Packages", "all", []string{"amd64"}, true, false},
		{"unfiltered codec", "/dists/forky", "/main/binary-riscv64/Packages.br", "riscv64", []string{"amd64"}, true, false},
		{"default all", "/dists/forky", "/main/binary-riscv64/Packages.gz", "riscv64", nil, true, false},
		{"adoption disabled", "/dists/stable", "/main/source/Sources.gz", "source", []string{"amd64"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			deps := newTestHandler(t, nil, nil)
			defer deps.Close()
			h, err := New(Config{
				Parser: deps.parser, Cache: deps.cache, Fetch: deps.fetch, HostLimiter: deps.sem,
				Logger:          slog.New(slog.NewJSONHandler(&logs, nil)),
				AdoptionEnabled: tc.enabled, AdoptionArchitectures: tc.arches,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			suite := tc.suite
			blob := writeBlob(t, h, simtest.ClearsignedFixture("Origin: test\n"))
			commitInlineSnapshot(t, h, "http", "127.0.0.1", suite, blob, []cache.SnapshotMember{
				{Path: "InRelease", BlobHash: blob, DeclaredSHA256: blob},
			}, nil)
			if strings.Contains(logs.String(), "arch_not_in_allowlist") {
				t.Fatal("configuration warning without a source-index request")
			}
			path := suite + tc.path
			w := httptest.NewRecorder()
			h.ServeHTTP(w, proxyReq("GET", "http://127.0.0.1", path))
			if w.Code != 404 {
				t.Fatalf("%s: status = %d, want 404", path, w.Code)
			}
			out := logs.String()
			if !strings.Contains(out, `"msg":"snapshot_index_target_404"`) || !strings.Contains(out, `"architecture":"`+tc.arch+`"`) {
				t.Fatalf("missing source-index alert: %s", out)
			}
			if got := strings.Contains(out, `"reason":"arch_not_in_allowlist"`); got != tc.wantHint {
				t.Fatalf("configuration reason present = %v, want %v: %s", got, tc.wantHint, out)
			}
			if got := strings.Contains(out, "in adoption.architectures, restart"); got != tc.wantHint {
				t.Fatalf("configuration hint present = %v, want %v: %s", got, tc.wantHint, out)
			}
			if got := strings.Contains(w.Body.String(), `include "`+tc.arch+`" in adoption.architectures`); got != tc.wantHint {
				t.Fatalf("configuration hint in 404 body = %v, want %v: %q", got, tc.wantHint, w.Body.String())
			}
		})
	}
}
