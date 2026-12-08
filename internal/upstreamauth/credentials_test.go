package upstreamauth

import (
	"bytes"
	"encoding/base64"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/config"
)

// proFile is what the Ubuntu Pro client writes.
const proFile = "machine esm.ubuntu.com/apps/ubuntu/ login bearer password AbC123  # ubuntu-pro-client\n" +
	"machine esm.ubuntu.com/infra/ubuntu/ login bearer password XyZ789  # ubuntu-pro-client\n"

func basic(login, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(login+":"+pass))
}

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeClock is a goroutine-safe injectable clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock { return &fakeClock{t: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)} }
func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// credRule builds a one-rule Set for host over a credentials file holding
// content, with a logger writing to the returned buffer.
func credRule(t *testing.T, host, content string) (*Set, string, *fakeClock, *lockedBuf) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "auth.conf")
	writeFile(t, path, content)
	clk := newClock()
	logs := &lockedBuf{}
	s, err := NewWithOptions([]config.UpstreamAuthRule{{Host: host, PathPrefix: "/", ClientAuth: "none", CredentialsFile: path}},
		Options{Logger: slog.New(slog.NewTextHandler(logs, nil)), Now: clk.Now})
	if err != nil {
		t.Fatalf("NewWithOptions: %v", err)
	}
	return s, path, clk, logs
}

func TestCredentials_ProFile(t *testing.T) {
	s, _, _, _ := credRule(t, "esm.ubuntu.com", proFile)
	for u, want := range map[string]string{
		"https://esm.ubuntu.com/apps/ubuntu/pool/x.deb":  basic("bearer", "AbC123"),
		"https://esm.ubuntu.com/infra/ubuntu/pool/x.deb": basic("bearer", "XyZ789"),
		"https://esm.ubuntu.com/fips/ubuntu/pool/x.deb":  "",
	} {
		if got := s.Authorization("esm.ubuntu.com", mustURL(t, u)); got != want {
			t.Errorf("%s: got %q, want %q", u, got, want)
		}
	}
}

// One test per property of apt 2.8.x's MaybeAddAuth matching.
func TestPick_AptRules(t *testing.T) {
	cases := []struct {
		name  string
		entry Entry
		url   string
		want  bool
	}{
		{"host only, any path", Entry{Host: "h.example"}, "https://h.example/a/b", true},
		{"host only, url with port", Entry{Host: "h.example"}, "https://h.example:8443/a", true},
		{"port entry, same port", Entry{Host: "h.example", Port: "8443"}, "https://h.example:8443/a", true},
		{"port entry, other port", Entry{Host: "h.example", Port: "8443"}, "https://h.example:9443/a", false},
		{"port entry, url without port", Entry{Host: "h.example", Port: "443"}, "https://h.example/a", false},
		{"path prefix", Entry{Host: "h.example", Path: "/apps/"}, "https://h.example/apps/x", true},
		{"path is a plain string prefix, not a segment", Entry{Host: "h.example", Path: "/apps"}, "https://h.example/apps2/x", true},
		{"path not a prefix", Entry{Host: "h.example", Path: "/apps/"}, "https://h.example/infra/x", false},
		{"path longer than url path", Entry{Host: "h.example", Path: "/apps/x/"}, "https://h.example/apps/x", false},
		{"path entry without port, url with port", Entry{Host: "h.example", Path: "/apps/"}, "https://h.example:8443/apps/x", false},
		{"path entry with port, url without port", Entry{Host: "h.example", Port: "8443", Path: "/apps/"}, "https://h.example/apps/x", false},
		{"path entry, same port", Entry{Host: "h.example", Port: "8443", Path: "/apps/"}, "https://h.example:8443/apps/x", true},
		{"path entry, other port", Entry{Host: "h.example", Port: "8443", Path: "/apps/"}, "https://h.example:9443/apps/x", false},
		{"default port written out, host-only entry", Entry{Host: "h.example"}, "https://h.example:443/apps/x", true},
		{"default port written out, h:443 entry", Entry{Host: "h.example", Port: "443"}, "https://h.example:443/apps/x", true},
		{"default port written out, path entry without port", Entry{Host: "h.example", Path: "/apps/"}, "https://h.example:443/apps/x", false},
		{"leading-zero url port, port entry", Entry{Host: "h.example", Port: "8443"}, "https://h.example:08443/a", true},
		{"leading-zero url port, host-only entry", Entry{Host: "h.example"}, "https://h.example:08443/a", true},
		{"leading-zero url port, path entry with port", Entry{Host: "h.example", Port: "8443", Path: "/apps/"}, "https://h.example:08443/apps/x", true},
		{"leading-zero url port, path entry without port", Entry{Host: "h.example", Path: "/apps/"}, "https://h.example:08443/apps/x", false},
		{"overflowing url port, path entry without port", Entry{Host: "h.example", Path: "/apps/"}, "https://h.example:99999999999999999999/apps/x", false},
		{"overflowing url port, host-only entry", Entry{Host: "h.example"}, "https://h.example:99999999999999999999/apps/x", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.entry.Login, c.entry.Password = "u", "p"
			got := pickEntry([]credEntry{newCredEntry(c.entry)}, mustURL(t, c.url)) != nil
			if got != c.want {
				t.Fatalf("pick = %v, want %v", got, c.want)
			}
		})
	}
}

func TestCredentials_FileOrderWins(t *testing.T) {
	s, _, _, _ := credRule(t, "h.example",
		"machine h.example/pool/ login first password 1\nmachine h.example login second password 2\n")
	if got := s.Authorization("h.example", mustURL(t, "https://h.example/pool/x")); got != basic("first", "1") {
		t.Errorf("both match: got %q", got)
	}
	if got := s.Authorization("h.example", mustURL(t, "https://h.example/other/x")); got != basic("second", "2") {
		t.Errorf("only second matches: got %q", got)
	}
}

// Apt takes the first matching entry, not the most specific one: the
// shorter, earlier entry wins over a longer path that comes later.
func TestCredentials_FirstMatchWinsNotLongest(t *testing.T) {
	s, _, _, _ := credRule(t, "h.example",
		"machine h.example login first password 1\nmachine h.example/pool/ login second password 2\n")
	if got := s.Authorization("h.example", mustURL(t, "https://h.example/pool/x")); got != basic("first", "1") {
		t.Errorf("got %q, want the first entry", got)
	}
}

// Credentials are never returned for a path with a ".." segment.
func TestAuthorization_DotDotSegment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.conf")
	writeFile(t, path, "machine h.example login u password p\n")
	s, err := New([]config.UpstreamAuthRule{{Host: "h.example", PathPrefix: "/public/", ClientAuth: "none", CredentialsFile: path}})
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]bool{
		"https://h.example/public/../private/x":      false,
		"https://h.example/public/%2e%2e/private/x":  false,
		"https://h.example/public/%2E%2E/private/x":  false,
		"https://h.example/public/..%2fprivate/x":    false,
		"https://h.example/public/..%2Fprivate/x":    false,
		"https://h.example/public/..\\private/x":     false,
		"https://h.example/public/..%5cprivate/x":    false,
		"https://h.example/public/x/..":              false,
		"https://h.example/public/a\\..\\b":          false,
		"https://h.example/public/./x":               true,
		"https://h.example/public//x":                true,
		"https://h.example/public/a..b/x":            true,
		"https://h.example/public/..hidden/x":        true,
		"https://h.example/public/x..":               true,
		"https://h.example/public/.../x":             true,
		"https://h.example/public/x?q=../../private": true,
	}
	for raw, allowed := range cases {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		got := s.Authorization("h.example", u)
		if allowed && got != basic("u", "p") {
			t.Errorf("%s: got %q, want the credential", raw, got)
		}
		if !allowed && got != "" {
			t.Errorf("%s: got a credential for a .. path", raw)
		}
	}
}

// HasDotDotSegment on decoded paths: a ".." segment, split on "/" and "\",
// and (Fix round 1, R3) a segment whose text before its first ";" is ".."
// — Tomcat-family servers (Artifactory, Nexus) strip ";params" per segment
// before resolving the path, so "..;x" is ".." to them.
func TestHasDotDotSegment(t *testing.T) {
	for p, want := range map[string]bool{
		"/public/../private/x":      true,
		"/public/x/..":              true,
		"..":                        true,
		"/a\\..\\b":                 true,
		"/public/..;/private/x":     true,
		"/public/..;x/private/x":    true,
		"/public/..;jsessionid=1/x": true,
		"/public/..;":               true,
		"/public/./x":               false,
		"/public//x":                false,
		"/public/a..b/x":            false,
		"/public/..hidden/x":        false,
		"/public/x..":               false,
		"/public/.../x":             false,
		"/public/x;../y":            false,
		"/public/.;/x":              false,
		"/public/...;/x":            false,
		"":                          false,
		"/":                         false,
	} {
		if got := HasDotDotSegment(p); got != want {
			t.Errorf("HasDotDotSegment(%q) = %v, want %v", p, got, want)
		}
	}
}

// Fix round 1, R3: the ";" form through Authorization, encoded too (the
// path is decoded, so %3b is ";"), and no credential for a URL with an
// Opaque part, which net/http sends as the request target instead of Path.
func TestAuthorization_DotDotParamAndOpaque(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.conf")
	writeFile(t, path, "machine h.example login u password p\n")
	s, err := New([]config.UpstreamAuthRule{{Host: "h.example", PathPrefix: "/public/", ClientAuth: "none", CredentialsFile: path}})
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		"https://h.example/public/..;/private/x",
		"https://h.example/public/..;x/private/x",
		"https://h.example/public/..%3b/private/x",
		"https://h.example/public/..%3Bx/private/x",
		"https://h.example/public/%2e%2e;/private/x",
	} {
		if got := s.Authorization("h.example", mustURL(t, raw)); got != "" {
			t.Errorf("%s: got a credential for a ..; path", raw)
		}
	}
	opaque := &url.URL{Scheme: "https", Host: "h.example", Path: "/public/x", Opaque: "//h.example/private/x"}
	if got := s.Authorization("h.example", opaque); got != "" {
		t.Errorf("Opaque URL: got a credential, want none")
	}
	// Sanity: the same rule answers for a plain in-scope URL.
	if got := s.Authorization("h.example", mustURL(t, "https://h.example/public/x")); got != basic("u", "p") {
		t.Errorf("plain URL: got %q, want the credential", got)
	}
}

// HopAuthorization (Fix round 1, amendment R2'): a same-origin redirect
// hop gets a credential only inside the rule its chain's first URL matched,
// re-picked for the hop's URL from that rule's file. Another rule, no rule,
// a dot-dot hop, a first URL that got no credential: nothing.
func TestHopAuthorization(t *testing.T) {
	dir := t.TempDir()
	file := func(name, content string) string {
		p := filepath.Join(dir, name)
		writeFile(t, p, content)
		return p
	}
	s, err := New([]config.UpstreamAuthRule{
		{Host: "h.example", PathPrefix: "/a/", ClientAuth: "none", CredentialsFile: file("a.conf", "machine h.example login a password A\n")},
		{Host: "h.example", PathPrefix: "/b/", ClientAuth: "upstream", CredentialsFile: file("b.conf", "machine h.example login b password B\n")},
		{Host: "h.example", PathPrefix: "/c/", ClientAuth: "upstream"},
		{Host: "esm.ubuntu.com", PathPrefix: "/", ClientAuth: "none", CredentialsFile: file("pro.conf", proFile)},
	})
	if err != nil {
		t.Fatal(err)
	}
	a, apps, infra := basic("a", "A"), basic("bearer", "AbC123"), basic("bearer", "XyZ789")
	for _, c := range []struct {
		name, host, first, hop, want string
	}{
		{"same rule, another path", "h.example", "https://h.example/a/x", "https://h.example/a/y/z", a},
		{"same rule, back after leaving it", "h.example", "https://h.example/a/x", "https://h.example/a/final", a},
		{"rule A to rule B", "h.example", "https://h.example/a/x", "https://h.example/b/y", ""},
		{"rule B to rule A", "h.example", "https://h.example/b/x", "https://h.example/a/y", ""},
		{"rule A to no rule", "h.example", "https://h.example/a/x", "https://h.example/none/y", ""},
		{"no rule to rule A", "h.example", "https://h.example/none/x", "https://h.example/a/y", ""},
		{"rule A to a client-only rule", "h.example", "https://h.example/a/x", "https://h.example/c/y", ""},
		{"hop with a dot-dot segment", "h.example", "https://h.example/a/x", "https://h.example/a/%2e%2e/b/y", ""},
		{"hop with a ..; segment", "h.example", "https://h.example/a/x", "https://h.example/a/..;/b/y", ""},
		{"first with a dot-dot segment", "h.example", "https://h.example/a/%2e%2e/b/x", "https://h.example/a/y", ""},
		{"first with a ..; segment", "h.example", "https://h.example/a/..;/x", "https://h.example/a/y", ""},
		{"http first", "h.example", "http://h.example/a/x", "https://h.example/a/y", ""},
		{"http hop", "h.example", "https://h.example/a/x", "http://h.example/a/y", ""},
		{"hop on another host", "h.example", "https://h.example/a/x", "https://other.example/a/y", ""},
		{"another canonical host", "other.example", "https://h.example/a/x", "https://h.example/a/y", ""},
		{"Pro file: apps to infra, same rule, re-picked", "esm.ubuntu.com",
			"https://esm.ubuntu.com/apps/ubuntu/pool/x.deb", "https://esm.ubuntu.com/infra/ubuntu/pool/y.deb", infra},
		{"Pro file: apps to apps", "esm.ubuntu.com",
			"https://esm.ubuntu.com/apps/ubuntu/pool/x.deb", "https://esm.ubuntu.com/apps/ubuntu/dists/z", apps},
		{"Pro file: apps to no entry", "esm.ubuntu.com",
			"https://esm.ubuntu.com/apps/ubuntu/pool/x.deb", "https://esm.ubuntu.com/fips/ubuntu/pool/y.deb", ""},
	} {
		if got := s.HopAuthorization(c.host, mustURL(t, c.first), mustURL(t, c.hop)); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	u := mustURL(t, "https://h.example/a/x")
	if got := s.HopAuthorization("h.example", nil, u); got != "" {
		t.Errorf("nil first: got %q", got)
	}
	if got := s.HopAuthorization("h.example", u, nil); got != "" {
		t.Errorf("nil hop: got %q", got)
	}
	var nilSet *Set
	if got := nilSet.HopAuthorization("h.example", u, u); got != "" {
		t.Errorf("nil Set: got %q", got)
	}
}

// Final review F1: a rule's credential goes only to the rule's port (443
// unless configured). A path-less, port-less stanza, which apt lets cover
// any port, no longer reaches another port; HopAuthorization goes through
// the same check. With the default port written out (":443"), a stanza
// with a path and no port gives nothing, as in apt (pickEntry's rule,
// unchanged).
func TestAuthorization_RulePort(t *testing.T) {
	dir := t.TempDir()
	file := func(name, content string) string {
		p := filepath.Join(dir, name)
		writeFile(t, p, content)
		return p
	}
	cred := basic("u", "p")
	for _, c := range []struct {
		name    string
		port    int
		content string
		urls    map[string]string
	}{
		{"default port, path-less stanza", 0, "machine h.example login u password p\n", map[string]string{
			"https://h.example/pool/x":      cred,
			"https://h.example:443/pool/x":  cred,
			"https://h.example:0443/pool/x": cred,
			"https://h.example:8443/pool/x": "",
			"https://h.example:0/pool/x":    "",
		}},
		{"default port, path stanza without port", 0, "machine h.example/pool/ login u password p\n", map[string]string{
			"https://h.example/pool/x":      cred,
			"https://h.example:443/pool/x":  "",
			"https://h.example:8443/pool/x": "",
		}},
		{"port 8443, path-less stanza", 8443, "machine h.example login u password p\n", map[string]string{
			"https://h.example:8443/pool/x": cred,
			"https://h.example/pool/x":      "",
			"https://h.example:443/pool/x":  "",
			"https://h.example:9443/pool/x": "",
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, err := New([]config.UpstreamAuthRule{{Host: "h.example", Port: c.port, PathPrefix: "/", ClientAuth: "none",
				CredentialsFile: file(strings.ReplaceAll(c.name, " ", "_"), c.content)}})
			if err != nil {
				t.Fatal(err)
			}
			for raw, want := range c.urls {
				if got := s.Authorization("h.example", mustURL(t, raw)); got != want {
					t.Errorf("Authorization(%s) = %q, want %q", raw, got, want)
				}
			}
		})
	}
	s, err := New([]config.UpstreamAuthRule{{Host: "h.example", PathPrefix: "/", ClientAuth: "none",
		CredentialsFile: file("hop.conf", "machine h.example login u password p\n")}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ first, hop, want string }{
		{"https://h.example/a", "https://h.example/b", cred},
		{"https://h.example/a", "https://h.example:8443/b", ""},
		{"https://h.example:8443/a", "https://h.example:8443/b", ""},
		{"https://h.example:8443/a", "https://h.example/b", ""},
	} {
		if got := s.HopAuthorization("h.example", mustURL(t, c.first), mustURL(t, c.hop)); got != c.want {
			t.Errorf("HopAuthorization(%s -> %s) = %q, want %q", c.first, c.hop, got, c.want)
		}
	}
}

func TestCredentials_IgnoresOtherHostsAndHTTP(t *testing.T) {
	s, _, _, _ := credRule(t, "h.example",
		"machine other.example login o password 1\nmachine http://h.example login h password 2\nmachine h.example login ok password 3\n")
	if got := s.Authorization("h.example", mustURL(t, "https://h.example/x")); got != basic("ok", "3") {
		t.Errorf("got %q", got)
	}
	path := filepath.Join(t.TempDir(), "auth.conf")
	writeFile(t, path, "machine other.example login o password 1\nmachine http://h.example login h password 2\nmachine HTTPS://h.example login h password 4\n")
	_, err := New([]config.UpstreamAuthRule{{Host: "h.example", PathPrefix: "/", ClientAuth: "none", CredentialsFile: path}})
	if err == nil {
		t.Fatal("a file with no usable entry for the host loaded")
	}
}

func TestCredentials_StartErrors(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.conf")
	writeFile(t, bad, "machine h.example login u password SECRETPW bogus\n")
	for name, path := range map[string]string{"missing": filepath.Join(dir, "missing.conf"), "unparsable": bad} {
		t.Run(name, func(t *testing.T) {
			_, err := New([]config.UpstreamAuthRule{
				{Host: "h.example", PathPrefix: "/", CredentialsFile: path},
			})
			if err == nil {
				t.Fatal("no error")
			}
			msg := err.Error()
			if !strings.Contains(msg, "upstream_auth[0].credentials_file") || !strings.Contains(msg, path) {
				t.Errorf("error %q lacks the field or the path", msg)
			}
			if strings.Contains(msg, "SECRETPW") {
				t.Errorf("error quotes the password: %v", err)
			}
		})
	}
}

func TestCredentials_NoFileWithoutCredentialsFile(t *testing.T) {
	s, err := New([]config.UpstreamAuthRule{{Host: "h.example", PathPrefix: "/", ClientAuth: "upstream"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Authorization("h.example", mustURL(t, "https://h.example/x")); got != "" {
		t.Errorf("got %q", got)
	}
	if st := s.Status()[0]; st.CredentialsLoadedAt != nil {
		t.Errorf("CredentialsLoadedAt = %v for a rule with no file", st.CredentialsLoadedAt)
	}
	if _, err := New(nil); err != nil {
		t.Fatal(err)
	}
}

func TestCredentials_Reload(t *testing.T) {
	s, path, clk, logs := credRule(t, "h.example", "machine h.example login u password old\n")
	u := mustURL(t, "https://h.example/x")
	first := s.Status()[0].CredentialsLoadedAt
	if first == nil || !first.Equal(clk.Now()) {
		t.Fatalf("initial CredentialsLoadedAt = %v", first)
	}
	if got := s.Authorization("h.example", u); got != basic("u", "old") {
		t.Fatalf("got %q", got)
	}
	writeFile(t, path, "machine h.example login u password newer\n")
	// Within the second: not even a stat.
	clk.Advance(500 * time.Millisecond)
	if got := s.Authorization("h.example", u); got != basic("u", "old") {
		t.Fatalf("within the check interval got %q", got)
	}
	clk.Advance(2 * time.Second)
	if got := s.Authorization("h.example", u); got != basic("u", "newer") {
		t.Fatalf("after reload got %q", got)
	}
	if at := s.Status()[0].CredentialsLoadedAt; at == nil || !at.After(*first) || !at.Equal(clk.Now()) {
		t.Fatalf("CredentialsLoadedAt = %v, want %v", at, clk.Now())
	}
	if !strings.Contains(logs.String(), "upstream_auth_credentials_reloaded") || strings.Contains(logs.String(), "newer") {
		t.Fatalf("logs: %s", logs.String())
	}
}

func TestCredentials_BadReloadKeepsLastGood(t *testing.T) {
	s, path, clk, logs := credRule(t, "h.example", "machine h.example login u password old\n")
	u := mustURL(t, "https://h.example/x")
	check := func(step, want string, warns int) {
		t.Helper()
		clk.Advance(2 * time.Second)
		for i := 0; i < 3; i++ { // repeated calls while nothing changes
			if got := s.Authorization("h.example", u); got != want {
				t.Fatalf("%s: got %q, want %q", step, got, want)
			}
			clk.Advance(2 * time.Second)
		}
		if n := strings.Count(logs.String(), "upstream_auth_credentials_reload_failed"); n != warns {
			t.Fatalf("%s: %d WARN lines, want %d:\n%s", step, n, warns, logs.String())
		}
	}
	check("unchanged", basic("u", "old"), 0)
	writeFile(t, path, "")
	check("truncated", basic("u", "old"), 1)
	writeFile(t, path, "machine h.example login u password")
	check("half an entry", basic("u", "old"), 2)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	check("deleted", basic("u", "old"), 3)
	tmp := path + ".new"
	writeFile(t, tmp, "machine h.example login u password fresh\n")
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	check("renamed in", basic("u", "fresh"), 3)
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, "reload_failed") && (!strings.Contains(l, "path=") || !strings.Contains(l, "err=")) {
			t.Errorf("WARN line lacks path or err: %s", l)
		}
	}
	if strings.Contains(logs.String(), "fresh") || strings.Contains(logs.String(), "password old") {
		t.Errorf("logs carry file content:\n%s", logs.String())
	}
}

func TestCredentials_ReloadedFileVariants(t *testing.T) {
	for name, content := range map[string]string{
		"crlf":     "machine h.example login u password v2\r\n",
		"tabs":     "machine\th.example\tlogin\tu\tpassword\tv2\n",
		"comments": "# header\nmachine h.example login u password v2 # trailing\n",
	} {
		t.Run(name, func(t *testing.T) {
			s, path, clk, _ := credRule(t, "h.example", "machine h.example login u password v1\n")
			writeFile(t, path, content)
			clk.Advance(2 * time.Second)
			if got := s.Authorization("h.example", mustURL(t, "https://h.example/x")); got != basic("u", "v2") {
				t.Fatalf("got %q", got)
			}
		})
	}
}

func TestCredentials_ReloadWithoutUsableEntryKeepsLastGood(t *testing.T) {
	s, path, clk, logs := credRule(t, "h.example", "machine h.example login u password old\n")
	writeFile(t, path, "machine other.example login u password x\n")
	clk.Advance(2 * time.Second)
	if got := s.Authorization("h.example", mustURL(t, "https://h.example/x")); got != basic("u", "old") {
		t.Fatalf("got %q", got)
	}
	if !strings.Contains(logs.String(), "upstream_auth_credentials_reload_failed") {
		t.Fatalf("no WARN: %s", logs.String())
	}
}

func TestSetAuthorization(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.conf")
	writeFile(t, path, "machine h.example login u password p\n")
	s, err := New([]config.UpstreamAuthRule{{Host: "h.example", PathPrefix: "/pool/", ClientAuth: "none", CredentialsFile: path}})
	if err != nil {
		t.Fatal(err)
	}
	for u, want := range map[string]string{
		"https://h.example/pool/x":  basic("u", "p"),
		"http://h.example/pool/x":   "",
		"https://h.example/other/x": "",
		"https://other.example/x":   "",
	} {
		if got := s.Authorization("h.example", mustURL(t, u)); got != want {
			t.Errorf("%s: got %q, want %q", u, got, want)
		}
	}
	if got := s.Authorization("H.example", mustURL(t, "https://h.example/pool/x")); got != "" {
		t.Errorf("mixed-case canonical host: got %q", got)
	}
	var nilSet *Set
	if got := nilSet.Authorization("h.example", mustURL(t, "https://h.example/pool/x")); got != "" {
		t.Errorf("nil set: %q", got)
	}
	var nilRule *Rule
	if got := nilRule.Authorization(mustURL(t, "https://h.example/pool/x")); got != "" {
		t.Errorf("nil rule: %q", got)
	}
	if got := s.Authorization("h.example", nil); got != "" {
		t.Errorf("nil url: %q", got)
	}
}

func TestSetAuthorization_ConcurrentWithReload(t *testing.T) {
	s, path, clk, _ := credRule(t, "h.example", "machine h.example login u password p0\n")
	u := mustURL(t, "https://h.example/x")
	var stop atomic.Bool
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				if got := s.Authorization("h.example", u); !strings.HasPrefix(got, "Basic ") {
					t.Errorf("got %q", got)
					return
				}
				_ = s.Status()
			}
		}()
	}
	for i := 1; i <= 30; i++ {
		writeFile(t, path, "machine h.example login u password p"+strings.Repeat("x", i)+"\n")
		clk.Advance(2 * time.Second)
		time.Sleep(time.Millisecond)
	}
	stop.Store(true)
	wg.Wait()
}
