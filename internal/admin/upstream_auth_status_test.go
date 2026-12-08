package admin

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/config"
	"github.com/linsomniac/apt-cacher-ultra/internal/upstreamauth"
)

func withUpstreamAuth(s *upstreamauth.Set) adminOpt {
	return func(cfg *Config) { cfg.UpstreamAuth = s }
}

func statusUpstreamAuth(t *testing.T, base string) (map[string]any, string) {
	t.Helper()
	resp := mustGet(t, base+"/?format=json")
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode: %v\nbody: %s", err, body)
	}
	return got, string(body)
}

func mustMarshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestStatus_UpstreamAuth: the status JSON lists each [[upstream_auth]]
// rule as host, path_prefix, client_auth, credentials and, once upstream
// rejected the cache's own request in its scope, last_rejected_at. Nothing
// of the credentials file shows.
func TestStatus_UpstreamAuth(t *testing.T) {
	credsPath := filepath.Join(t.TempDir(), "secret-creds-file")
	if err := os.WriteFile(credsPath, []byte("machine idx.example login u password p\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	set, err := upstreamauth.New([]config.UpstreamAuthRule{
		{Host: "esm.example", PathPrefix: "/", ClientAuth: "upstream"},
		{Host: "idx.example", PathPrefix: "/repo/", ClientAuth: "none", CredentialsFile: credsPath},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, base, cleanup := startAdminServer(t, withUpstreamAuth(set))
	defer cleanup()

	got, body := statusUpstreamAuth(t, base)
	rules, ok := got["upstream_auth"].([]any)
	if !ok || len(rules) != 2 {
		t.Fatalf("upstream_auth = %v, want 2 rules", got["upstream_auth"])
	}
	want := []map[string]any{
		{"host": "esm.example", "path_prefix": "/", "client_auth": true, "credentials": false},
		{"host": "idx.example", "path_prefix": "/repo/", "client_auth": false, "credentials": true},
	}
	for i := range want {
		// A rule with credentials_file also reports when it was last
		// loaded (a time, never the path); the rest is compared exactly.
		if m, _ := rules[i].(map[string]any); m != nil {
			if _, has := m["credentials_loaded_at"]; has != (want[i]["credentials"] == true) {
				t.Errorf("upstream_auth[%d] credentials_loaded_at present = %v, want %v", i, has, want[i]["credentials"] == true)
			}
			delete(m, "credentials_loaded_at")
		}
		if g, w := mustMarshal(t, rules[i]), mustMarshal(t, want[i]); g != w {
			t.Errorf("upstream_auth[%d] = %s, want %s", i, g, w)
		}
	}
	if strings.Contains(body, "secret-creds-file") {
		t.Errorf("status carries the credentials file's name:\n%s", body)
	}

	set.Match("https", "esm.example", "/dists/x").NoteRejected(time.Date(2026, 12, 7, 1, 2, 3, 0, time.UTC))
	got, _ = statusUpstreamAuth(t, base)
	rules2, ok := got["upstream_auth"].([]any)
	if !ok || len(rules2) == 0 {
		t.Fatalf("upstream_auth = %v, want a nonempty list", got["upstream_auth"])
	}
	r0, _ := rules2[0].(map[string]any)
	if r0["last_rejected_at"] != "2026-12-07T01:02:03Z" {
		t.Errorf("last_rejected_at = %v, want 2026-12-07T01:02:03Z", r0["last_rejected_at"])
	}
}

// With no rule the upstream_auth key is absent: the status of a daemon
// without [[upstream_auth]] is unchanged.
func TestStatus_UpstreamAuth_AbsentWithoutRules(t *testing.T) {
	empty, err := upstreamauth.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, opt := range map[string]adminOpt{
		"nil_set":   withUpstreamAuth(nil),
		"empty_set": withUpstreamAuth(empty),
	} {
		t.Run(name, func(t *testing.T) {
			_, base, cleanup := startAdminServer(t, opt)
			defer cleanup()
			got, _ := statusUpstreamAuth(t, base)
			if _, present := got["upstream_auth"]; present {
				t.Errorf("upstream_auth present with no rule: %v", got["upstream_auth"])
			}
		})
	}
}
