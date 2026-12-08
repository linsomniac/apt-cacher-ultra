package upstreamauth

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/config"
)

func mustNew(t *testing.T, rules ...config.UpstreamAuthRule) *Set {
	t.Helper()
	s, err := New(rules)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

// credsFile writes a valid auth.conf entry for host and returns its path.
func credsFile(t *testing.T, host string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "auth.conf")
	if err := os.WriteFile(p, []byte("machine "+host+" login u password p\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestMatch_Scope(t *testing.T) {
	s := mustNew(t,
		config.UpstreamAuthRule{Host: "esm.ubuntu.com", PathPrefix: "/", ClientAuth: "upstream"},
		config.UpstreamAuthRule{Host: "esm.ubuntu.com", PathPrefix: "/apps/", ClientAuth: "none", CredentialsFile: credsFile(t, "esm.ubuntu.com")},
	)
	if r := s.Match("https", "esm.ubuntu.com", "/apps/ubuntu/pool/x.deb"); r == nil || r.PathPrefix != "/apps/" {
		t.Fatalf("apps match = %+v", r)
	}
	if r := s.Match("https", "esm.ubuntu.com", "/infra/x"); r == nil || r.PathPrefix != "/" {
		t.Fatalf("infra match = %+v", r)
	}
	for _, c := range []struct{ scheme, host, path string }{
		{"http", "esm.ubuntu.com", "/apps/x"},
		{"https", "evil-esm.ubuntu.com", "/apps/x"},
		{"https", "esm.ubuntu.com.evil.org", "/apps/x"},
		{"https", "ESM.ubuntu.com", "/apps/x"},
	} {
		if r := s.Match(c.scheme, c.host, c.path); r != nil {
			t.Errorf("Match(%v) = %+v, want nil", c, r)
		}
	}
}

func TestMatch_SegmentBoundary(t *testing.T) {
	s := mustNew(t, config.UpstreamAuthRule{Host: "h.example", PathPrefix: "/apps/", ClientAuth: "upstream"})
	for _, p := range []string{"/appsX/y", "/apps"} {
		if r := s.Match("https", "h.example", p); r != nil {
			t.Errorf("Match(%q) = %+v, want nil", p, r)
		}
	}
	if s.Match("https", "h.example", "/apps/y") == nil {
		t.Error("/apps/y should match")
	}
}

func TestNilSet(t *testing.T) {
	var s *Set
	if s.Match("https", "h", "/") != nil {
		t.Error("nil Set Match")
	}
	if s.HostHasClientAuth("https", "h") {
		t.Error("nil Set HostHasClientAuth")
	}
	if len(s.Status()) != 0 {
		t.Error("nil Set Status")
	}
	var r *Rule
	if r.ClientOnly() || r.HasCredentials() {
		t.Error("nil Rule")
	}
	r.NoteRejected(time.Now())
	if st := r.Status(); st.Host != "" || st.LastRejectedAt != nil {
		t.Errorf("nil Rule Status = %+v", st)
	}
	if len(mustNew(t).Status()) != 0 || mustNew(t).Match("https", "h", "/") != nil {
		t.Error("empty Set")
	}
}

func TestHostHasClientAuth(t *testing.T) {
	s := mustNew(t,
		config.UpstreamAuthRule{Host: "a.example", PathPrefix: "/", ClientAuth: "upstream"},
		config.UpstreamAuthRule{Host: "b.example", PathPrefix: "/", ClientAuth: "none", CredentialsFile: credsFile(t, "b.example")},
	)
	if !s.HostHasClientAuth("https", "a.example") {
		t.Error("a https want true")
	}
	if s.HostHasClientAuth("http", "a.example") {
		t.Error("a http want false")
	}
	if s.HostHasClientAuth("https", "b.example") {
		t.Error("b want false")
	}
	if s.HostHasClientAuth("https", "c.example") {
		t.Error("c want false")
	}
}

// HostHasRule: any rule for the host, whichever switches it has; https
// only; nil-safe.
func TestHostHasRule(t *testing.T) {
	s := mustNew(t,
		config.UpstreamAuthRule{Host: "a.example", PathPrefix: "/private/", ClientAuth: "upstream"},
		config.UpstreamAuthRule{Host: "b.example", PathPrefix: "/", ClientAuth: "none", CredentialsFile: credsFile(t, "b.example")},
	)
	for _, c := range []struct {
		scheme, host string
		want         bool
	}{
		{"https", "a.example", true},
		{"https", "b.example", true},
		{"http", "a.example", false},
		{"http", "b.example", false},
		{"https", "c.example", false},
		{"https", "sub.a.example", false},
	} {
		if got := s.HostHasRule(c.scheme, c.host); got != c.want {
			t.Errorf("HostHasRule(%q, %q) = %v, want %v", c.scheme, c.host, got, c.want)
		}
	}
	var nilSet *Set
	if nilSet.HostHasRule("https", "a.example") {
		t.Error("nil Set HostHasRule")
	}
	if mustNew(t).HostHasRule("https", "a.example") {
		t.Error("empty Set HostHasRule")
	}
}

// HostPort (final review F1): the one port the rules for a host apply to,
// 443 unless the rules name another; https only; nil-safe.
func TestHostPort(t *testing.T) {
	s := mustNew(t,
		config.UpstreamAuthRule{Host: "a.example", PathPrefix: "/private/", ClientAuth: "upstream"},
		config.UpstreamAuthRule{Host: "b.example", Port: 8443, PathPrefix: "/", ClientAuth: "upstream"},
		config.UpstreamAuthRule{Host: "b.example", Port: 8443, PathPrefix: "/x/", ClientAuth: "upstream"},
		config.UpstreamAuthRule{Host: "c.example", Port: 443, PathPrefix: "/", ClientAuth: "upstream"},
	)
	for _, c := range []struct {
		scheme, host string
		port         int
		ok           bool
	}{
		{"https", "a.example", 443, true},
		{"https", "b.example", 8443, true},
		{"https", "c.example", 443, true},
		{"http", "a.example", 0, false},
		{"https", "d.example", 0, false},
	} {
		if port, ok := s.HostPort(c.scheme, c.host); port != c.port || ok != c.ok {
			t.Errorf("HostPort(%q, %q) = %d, %v; want %d, %v", c.scheme, c.host, port, ok, c.port, c.ok)
		}
	}
	var nilSet *Set
	if _, ok := nilSet.HostPort("https", "a.example"); ok {
		t.Error("nil Set HostPort")
	}
	if _, ok := mustNew(t).HostPort("https", "a.example"); ok {
		t.Error("empty Set HostPort")
	}
}

// New refuses what the config loader refuses: a port out of range and two
// ports for one host (the cache key has no port).
func TestNew_Port(t *testing.T) {
	for name, rules := range map[string][]config.UpstreamAuthRule{
		"negative":  {{Host: "h.example", Port: -1, PathPrefix: "/", ClientAuth: "upstream"}},
		"too large": {{Host: "h.example", Port: 65536, PathPrefix: "/", ClientAuth: "upstream"}},
		"two ports": {
			{Host: "h.example", PathPrefix: "/a/", ClientAuth: "upstream"},
			{Host: "h.example", Port: 8443, PathPrefix: "/b/", ClientAuth: "upstream"},
		},
	} {
		if _, err := New(rules); err == nil {
			t.Errorf("%s: New accepted it", name)
		}
	}
	s := mustNew(t,
		config.UpstreamAuthRule{Host: "h.example", PathPrefix: "/a/", ClientAuth: "upstream"},
		config.UpstreamAuthRule{Host: "h.example", Port: 443, PathPrefix: "/b/", ClientAuth: "upstream"},
	)
	if r := s.Match("https", "h.example", "/a/x"); r == nil || r.Port != 443 {
		t.Fatalf("port 0 rule = %+v, want Port 443", r)
	}
}

// EffectivePort: an https URL's explicit port, or 443 without one; a port
// that cannot be dialled (0, out of range, not a number) is not ok.
func TestEffectivePort(t *testing.T) {
	for raw, want := range map[string]int{
		"https://h.example/x":                      443,
		"https://h.example:443/x":                  443,
		"https://h.example:0443/x":                 443,
		"https://h.example:8443/x":                 8443,
		"https://H.EXAMPLE:8443/x":                 8443,
		"https://[::1]:8443/x":                     8443,
		"https://[::1]/x":                          443,
		"https://h.example:/x":                     443,
		"https://h.example:0/x":                    0,
		"https://h.example:65536/x":                0,
		"https://h.example:99999999999999999999/x": 0,
		"http://h.example/x":                       0,
		"http://h.example:443/x":                   0,
	} {
		got, ok := EffectivePort(mustURL(t, raw))
		if got != want || ok != (want != 0) {
			t.Errorf("EffectivePort(%s) = %d, %v; want %d, %v", raw, got, ok, want, want != 0)
		}
	}
	if _, ok := EffectivePort(nil); ok {
		t.Error("nil URL")
	}
}

func TestClientOnly(t *testing.T) {
	cases := []struct {
		ca, cf string
		want   bool
	}{
		{"none", "", false},
		{"upstream", "", true},
		{"none", "/c", false},
		{"upstream", "/c", false},
	}
	for _, c := range cases {
		cf := c.cf
		if cf != "" {
			cf = credsFile(t, "h.example")
		}
		s := mustNew(t, config.UpstreamAuthRule{Host: "h.example", PathPrefix: "/", ClientAuth: c.ca, CredentialsFile: cf})
		r := s.Match("https", "h.example", "/x")
		if r.ClientOnly() != c.want {
			t.Errorf("%+v ClientOnly = %v", c, r.ClientOnly())
		}
		if r.HasCredentials() != (c.cf != "") {
			t.Errorf("%+v HasCredentials", c)
		}
	}
}

func TestNoteRejected(t *testing.T) {
	s := mustNew(t, config.UpstreamAuthRule{Host: "h.example", PathPrefix: "/", ClientAuth: "upstream"})
	r := s.Match("https", "h.example", "/x")
	if st := r.Status(); st.LastRejectedAt != nil || st.Host != "h.example" || !st.ClientAuth || st.Credentials {
		t.Fatalf("initial status %+v", st)
	}
	at := time.Date(2026, 12, 7, 1, 2, 3, 0, time.UTC)
	r.NoteRejected(at)
	if st := s.Status()[0]; st.LastRejectedAt == nil || !st.LastRejectedAt.Equal(at) {
		t.Fatalf("status after note %+v", st)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				r.NoteRejected(time.Now())
				_ = r.Status()
			}
		}()
	}
	wg.Wait()
}
