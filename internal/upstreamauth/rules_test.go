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
