package fetch

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/linsomniac/apt-cacher-ultra/internal/config"
	"github.com/linsomniac/apt-cacher-ultra/internal/upstreamauth"
)

// The cache's own credentials (Options.Authorizer, Task 12): authorize asks
// the Authorizer when the Target carries no Authorization of its own, for
// Fetch, Conditional and Probe alike, and then applies the one sending rule
// (https, the canonical host) and the redirect rule unchanged. The redirect
// table, the upstream.proxy test and the never-logged test in auth_test.go
// run once per authSource.

// staticAuthorizer answers value for every URL of host, whatever its scheme,
// path or port: the sending rule is fetch's to enforce, not the
// Authorizer's. Its whole host is one "rule", so a hop on it gets value too.
// It records what it was asked.
type staticAuthorizer struct {
	host, value string

	mu    sync.Mutex
	asked []string // canonicalHost + " " + URL, or "hop " + canonicalHost + " " + first + " -> " + hop, in order
}

func (a *staticAuthorizer) Authorization(canonicalHost string, u *url.URL) string {
	a.mu.Lock()
	a.asked = append(a.asked, canonicalHost+" "+u.String())
	a.mu.Unlock()
	if canonicalHost == a.host {
		return a.value
	}
	return ""
}

func (a *staticAuthorizer) HopAuthorization(canonicalHost string, first, hop *url.URL) string {
	a.mu.Lock()
	a.asked = append(a.asked, "hop "+canonicalHost+" "+first.String()+" -> "+hop.String())
	a.mu.Unlock()
	if canonicalHost == a.host {
		return a.value
	}
	return ""
}

func (a *staticAuthorizer) calls() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.asked...)
}

// nilSafeAuthorizer is a pointer type whose method works on a nil receiver,
// as *upstreamauth.Set's does: a typed nil in Options.Authorizer.
type nilSafeAuthorizer struct{ value string }

func (a *nilSafeAuthorizer) Authorization(string, *url.URL) string {
	if a == nil {
		return ""
	}
	return a.value
}

func (a *nilSafeAuthorizer) HopAuthorization(string, *url.URL, *url.URL) string {
	if a == nil {
		return ""
	}
	return a.value
}

// authSource is where a test's credential (testAuth) comes from: the
// Target's own Authorization (a client's header), or the client's
// Authorizer (the cache's credentials).
type authSource struct {
	name string
	// apply puts testAuth into opts or tg for this source and returns opts.
	apply func(opts Options, tg *Target) Options
}

var authSources = []authSource{
	{"target", func(o Options, tg *Target) Options {
		tg.Authorization = testAuth
		return o
	}},
	{"authorizer", func(o Options, tg *Target) Options {
		o.Authorizer = &staticAuthorizer{host: tg.CanonicalHost, value: testAuth}
		return o
	}},
}

// allCalls runs Fetch, Conditional and Probe for tg on c and fails the test
// on an error.
func allCalls(t *testing.T, c *Client, tg *Target) {
	t.Helper()
	if _, err := c.Fetch(context.Background(), tg, &bufDst{}); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if _, err := c.Conditional(context.Background(), tg, "", "", 1024); err != nil {
		t.Fatalf("Conditional: %v", err)
	}
	if _, err := c.Probe(context.Background(), tg); err != nil {
		t.Fatalf("Probe: %v", err)
	}
}

// wantAuths checks that e saw exactly three requests (Fetch, Conditional,
// Probe) and that each carried want ("" for none).
func wantAuths(t *testing.T, e *authEnv, want string) {
	t.Helper()
	got := e.requests()
	if len(got) != 3 {
		t.Fatalf("requests=%+v, want 3 (Fetch, Conditional, Probe)", got)
	}
	for i, r := range got {
		if r.auth != want {
			t.Errorf("request %d (%+v): Authorization=%q, want %q", i, r, r.auth, want)
		}
	}
}

func TestAuthorizer_AllCalls(t *testing.T) {
	const clientAuth = "Bearer the-clients-own"

	t.Run("Fetch, Conditional and Probe send it", func(t *testing.T) {
		e := newAuthEnv(t)
		a := &staticAuthorizer{host: "a.test", value: testAuth}
		c := e.client(t, Options{Authorizer: a})
		allCalls(t, c, &Target{CanonicalHost: "a.test", URL: "https://a.test/x"})
		wantAuths(t, e, testAuth)
		for i, q := range a.calls() {
			if q != "a.test https://a.test/x" {
				t.Errorf("Authorizer call %d asked %q, want the canonical host and the request URL", i, q)
			}
		}
	})

	t.Run("over http none does", func(t *testing.T) {
		e := newAuthEnv(t)
		c := e.client(t, Options{Authorizer: &staticAuthorizer{host: "a.test", value: testAuth}})
		allCalls(t, c, &Target{CanonicalHost: "a.test", URL: "http://a.test/x"})
		wantAuths(t, e, "")
	})

	t.Run("Target.Authorization wins", func(t *testing.T) {
		e := newAuthEnv(t)
		c := e.client(t, Options{Authorizer: &staticAuthorizer{host: "a.test", value: testAuth}})
		allCalls(t, c, &Target{CanonicalHost: "a.test", URL: "https://a.test/x", Authorization: clientAuth})
		wantAuths(t, e, clientAuth)
	})

	t.Run("NoAuthorizer suppresses it", func(t *testing.T) {
		e := newAuthEnv(t)
		c := e.client(t, Options{Authorizer: &staticAuthorizer{host: "a.test", value: testAuth}})
		allCalls(t, c, &Target{CanonicalHost: "a.test", URL: "https://a.test/x", NoAuthorizer: true})
		wantAuths(t, e, "")
	})

	t.Run("NoAuthorizer keeps the Target's own", func(t *testing.T) {
		e := newAuthEnv(t)
		c := e.client(t, Options{Authorizer: &staticAuthorizer{host: "a.test", value: testAuth}})
		allCalls(t, c, &Target{CanonicalHost: "a.test", URL: "https://a.test/x", Authorization: clientAuth, NoAuthorizer: true})
		wantAuths(t, e, clientAuth)
	})

	t.Run("an Authorizer answering nothing sends nothing", func(t *testing.T) {
		e := newAuthEnv(t)
		c := e.client(t, Options{Authorizer: &staticAuthorizer{host: "other.test", value: testAuth}})
		allCalls(t, c, &Target{CanonicalHost: "a.test", URL: "https://a.test/x"})
		wantAuths(t, e, "")
	})

	for name, a := range map[string]Authorizer{
		"no Authorizer":    nil,
		"a typed nil":      (*nilSafeAuthorizer)(nil),
		"an empty answer":  &nilSafeAuthorizer{},
		"the nil-safe one": &nilSafeAuthorizer{value: testAuth},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAuthEnv(t)
			c := e.client(t, Options{Authorizer: a})
			allCalls(t, c, &Target{CanonicalHost: "a.test", URL: "https://a.test/x"})
			want := ""
			if name == "the nil-safe one" {
				want = testAuth
			}
			wantAuths(t, e, want)
		})
	}

	// The redirect rule applies to the Authorizer's value as to a Target's:
	// TestFetch_RedirectRule runs its table once per authSource. This pins
	// that the Authorizer is asked only for the request the fetch starts
	// with, never for a hop (a hop back to the canonical host after leaving
	// it must not get the header again).
	// Fix round 1 (ruling R2) changed this on purpose: it used to pin "asked
	// once per request, never for a redirect hop". Now the Authorizer is
	// asked for the first request and again for every hop while the chain
	// is still the same origin, and never once it has left (A -> A -> B ->
	// A: asked for the first two only). Amendment R2': the hop is asked
	// through HopAuthorization, with the chain's first URL.
	t.Run("asked per request and per same-origin hop, never after leaving", func(t *testing.T) {
		e := newAuthEnv(t)
		a := &staticAuthorizer{host: "a.test", value: testAuth}
		c := e.client(t, Options{Authorizer: a})
		start := redirectTo("https://a.test", redirectTo("https://a.test/x", redirectTo("https://b.test", "https://a.test/final")))
		if _, err := c.Fetch(context.Background(), &Target{CanonicalHost: "a.test", URL: start}, &bufDst{}); err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		calls := a.calls()
		if len(calls) != 2 || calls[0] != "a.test "+start || !strings.HasPrefix(calls[1], "hop a.test "+start+" -> https://a.test/x/r?") {
			t.Errorf("Authorizer asked %q, want the first request and the same-origin hop (with the first URL)", calls)
		}
		got := e.requests()
		if len(got) != 4 || got[0].auth != testAuth || got[1].auth != testAuth || got[2].auth != "" || got[3].auth != "" {
			t.Errorf("hops=%+v, want the header on the two same-origin requests only", got)
		}
	})
}

func basicAuth(l, p string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(l+":"+p))
}

// writeCreds writes an apt auth.conf holding content into t's temp dir.
func writeCreds(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "auth.conf")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// twoRuleSet is a real *upstreamauth.Set for a.test with two credentials
// rules, /a/ and /b/, each with its own file; aAuth is A's header. A's file
// has a second, earlier entry for /a/x/ (axAuth), so a hop inside A can be
// seen re-picking its entry. B's header is never expected on a hop.
func twoRuleSet(t *testing.T) (set *upstreamauth.Set, aAuth, axAuth string) {
	t.Helper()
	set, err := upstreamauth.New([]config.UpstreamAuthRule{
		{Host: "a.test", PathPrefix: "/a/", ClientAuth: "none",
			CredentialsFile: writeCreds(t, "machine a.test/a/x/ login ax password AX-pass\nmachine a.test login a password A-pass\n")},
		{Host: "a.test", PathPrefix: "/b/", ClientAuth: "none", CredentialsFile: writeCreds(t, "machine a.test login b password B-pass\n")},
	})
	if err != nil {
		t.Fatalf("upstreamauth.New: %v", err)
	}
	return set, basicAuth("a", "A-pass"), basicAuth("ax", "AX-pass")
}

// TestAuthorizer_RedirectReDecides (Fix round 1, ruling R2 as amended by
// R2'): when the header came from the Authorizer, a same-origin redirect
// hop carries a credential only inside the rule the chain's first URL
// matched, re-picked for the hop's URL from that rule's file; a hop into
// another rule or no rule, or onto a dot-dot path, carries none, and a
// request that started without one never gains one. Once the chain has
// left the origin nothing is sent again. A Target's own header follows
// same-origin hops as before, and a NoAuthorizer request never gains one.
// The Authorizer is the real *upstreamauth.Set: two rules on one host, and
// one rule whose file has two path entries (the Ubuntu Pro shape).
func TestAuthorizer_RedirectReDecides(t *testing.T) {
	set, aAuth, axAuth := twoRuleSet(t)
	pro, err := upstreamauth.New([]config.UpstreamAuthRule{{Host: "a.test", PathPrefix: "/", ClientAuth: "none",
		CredentialsFile: writeCreds(t, "machine a.test/apps/ubuntu/ login bearer password APPS\nmachine a.test/infra/ubuntu/ login bearer password INFRA\n")}})
	if err != nil {
		t.Fatal(err)
	}
	appsAuth, infraAuth := basicAuth("bearer", "APPS"), basicAuth("bearer", "INFRA")
	type rhop struct{ host, path, auth string }
	for _, tc := range []struct {
		name         string
		start        string
		targetAuth   string
		noAuthorizer bool
		hops         []rhop
		set          *upstreamauth.Set // nil: twoRuleSet's
	}{
		{"within A, entry re-picked", redirectTo("https://a.test/a", "https://a.test/a/x/y"),
			"", false, []rhop{{"a.test", "/a/r", aAuth}, {"a.test", "/a/x/y", axAuth}}, nil},
		{"into no rule", redirectTo("https://a.test/a", "https://a.test/none/x"),
			"", false, []rhop{{"a.test", "/a/r", aAuth}, {"a.test", "/none/x", ""}}, nil},
		{"from rule A into rule B", redirectTo("https://a.test/a", "https://a.test/b/x"),
			"", false, []rhop{{"a.test", "/a/r", aAuth}, {"a.test", "/b/x", ""}}, nil},
		{"A, out of scope, back into A", redirectTo("https://a.test/a", redirectTo("https://a.test/none", "https://a.test/a/final")),
			"", false, []rhop{{"a.test", "/a/r", aAuth}, {"a.test", "/none/r", ""}, {"a.test", "/a/final", aAuth}}, nil},
		{"Pro shape: apps to infra, one rule, re-picked", redirectTo("https://a.test/apps/ubuntu", "https://a.test/infra/ubuntu/pool/x.deb"),
			"", false, []rhop{{"a.test", "/apps/ubuntu/r", appsAuth}, {"a.test", "/infra/ubuntu/pool/x.deb", infraAuth}}, pro},
		{"Pro shape: no entry to apps never gains one", redirectTo("https://a.test/fips/ubuntu", "https://a.test/apps/ubuntu/x.deb"),
			"", false, []rhop{{"a.test", "/fips/ubuntu/r", ""}, {"a.test", "/apps/ubuntu/x.deb", ""}}, pro},
		{"A, other origin, back into A", redirectTo("https://a.test/a", redirectTo("https://b.test", "https://a.test/a/final")),
			"", false, []rhop{{"a.test", "/a/r", aAuth}, {"b.test", "/r", ""}, {"a.test", "/a/final", ""}}, nil},
		{"A, other port, back into A", redirectTo("https://a.test/a", redirectTo("https://a.test:8443/a", "https://a.test/a/final")),
			"", false, []rhop{{"a.test", "/a/r", aAuth}, {"a.test:8443", "/a/r", ""}, {"a.test", "/a/final", ""}}, nil},
		{"into an encoded dot-dot path", redirectTo("https://a.test/a", "https://a.test/a/%2e%2e/b/x"),
			"", false, []rhop{{"a.test", "/a/r", aAuth}, {"a.test", "/a/../b/x", ""}}, nil},
		{"into a ..; path", redirectTo("https://a.test/a", "https://a.test/a/..;/b/x"),
			"", false, []rhop{{"a.test", "/a/r", aAuth}, {"a.test", "/a/..;/b/x", ""}}, nil},
		// Amendment R2' replaced round 1's "out of scope into A" pin (which
		// gave A's value on the hop): a request that started without the
		// cache's credential never gains one.
		{"no rule into A never gains one", redirectTo("https://a.test/none", "https://a.test/a/x"),
			"", false, []rhop{{"a.test", "/none/r", ""}, {"a.test", "/a/x", ""}}, nil},
		{"NoAuthorizer never gains one", redirectTo("https://a.test/none", "https://a.test/a/x"),
			"", true, []rhop{{"a.test", "/none/r", ""}, {"a.test", "/a/x", ""}}, nil},
		{"NoAuthorizer in scope never gains one", redirectTo("https://a.test/a", "https://a.test/b/x"),
			"", true, []rhop{{"a.test", "/a/r", ""}, {"a.test", "/b/x", ""}}, nil},
		{"a Target's own follows same-origin hops", redirectTo("https://a.test/a", "https://a.test/none/x"),
			testAuth, false, []rhop{{"a.test", "/a/r", testAuth}, {"a.test", "/none/x", testAuth}}, nil},
		{"a Target's own is still dropped on leaving", redirectTo("https://a.test/a", redirectTo("https://b.test", "https://a.test/a/x")),
			testAuth, false, []rhop{{"a.test", "/a/r", testAuth}, {"b.test", "/r", ""}, {"a.test", "/a/x", ""}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthEnv(t)
			s := set
			if tc.set != nil {
				s = tc.set
			}
			c := e.client(t, Options{Authorizer: s})
			tg := &Target{CanonicalHost: "a.test", URL: tc.start, Authorization: tc.targetAuth, NoAuthorizer: tc.noAuthorizer}
			check := func(call string, hops []rhop) {
				t.Helper()
				got := e.requests()
				if len(got) != len(hops) {
					t.Fatalf("%s: requests=%+v, want %d hops", call, got, len(hops))
				}
				for i, h := range hops {
					if got[i].host != h.host || got[i].path != h.path || got[i].auth != h.auth {
						t.Errorf("%s hop %d: %+v, want host=%s path=%s auth=%q", call, i, got[i], h.host, h.path, h.auth)
					}
				}
			}
			if _, err := c.Fetch(context.Background(), tg, &bufDst{}); err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			check("Fetch", tc.hops)
			e.reset()
			if _, err := c.Conditional(context.Background(), tg, "", "", 1024); err != nil {
				t.Fatalf("Conditional: %v", err)
			}
			check("Conditional", tc.hops)
			// Probe follows the same-origin hops under the same rule, and
			// stops at the first redirect that leaves the origin: it never
			// asks that redirect's target. To another host that redirect
			// is its result; to another port of a.test it is an error.
			e.reset()
			probeHops, wantErr := tc.hops, false
			for i, h := range tc.hops {
				if h.host != "a.test" {
					probeHops, wantErr = tc.hops[:i], strings.HasPrefix(h.host, "a.test:")
					break
				}
			}
			_, err := c.Probe(context.Background(), tg)
			if wantErr != errors.Is(err, ErrProbeRedirect) || (!wantErr && err != nil) {
				t.Fatalf("Probe: err=%v, want ErrProbeRedirect=%v", err, wantErr)
			}
			check("Probe", probeHops)
		})
	}
}

// Final review F5: when a redirect hop goes without the cache's own
// credential that the fetch started with, a DEBUG line
// upstream_auth_credentials_dropped_on_redirect says so, with the canonical
// host, the hop's host and path (no query) and the reason: left_origin (the
// chain left the first URL's scheme, host or port) or outside_rule (same
// origin, but the first URL's rule gives the hop nothing). Never the
// credential. Nothing for a hop that keeps it, for a Target's own header,
// or for a fetch that started without one.
func TestAuthorizer_DropOnRedirectLogged(t *testing.T) {
	type drop struct{ host, path, reason string }
	for _, tc := range []struct {
		name       string
		start      string
		targetAuth string
		want       []drop
	}{
		{"out of scope and back into A", redirectTo("https://a.test/a", redirectTo("https://a.test/none", "https://a.test/a/final")), "",
			[]drop{{"a.test", "/none/r", "outside_rule"}}},
		{"into rule B", redirectTo("https://a.test/a", "https://a.test/b/x"), "",
			[]drop{{"a.test", "/b/x", "outside_rule"}}},
		{"other origin and back", redirectTo("https://a.test/a", redirectTo("https://b.test", "https://a.test/a/final")), "",
			[]drop{{"b.test", "/r", "left_origin"}, {"a.test", "/a/final", "left_origin"}}},
		{"other port", redirectTo("https://a.test/a", "https://a.test:8443/a/x"), "",
			[]drop{{"a.test:8443", "/a/x", "left_origin"}}},
		{"within A: kept", redirectTo("https://a.test/a", "https://a.test/a/x/y"), "", nil},
		{"no rule into A: had none", redirectTo("https://a.test/none", "https://a.test/a/x"), "", nil},
		{"a Target's own header", redirectTo("https://a.test/a", redirectTo("https://b.test", "https://a.test/a/x")), testAuth, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthEnv(t)
			set, aAuth, axAuth := twoRuleSet(t)
			logs := &lockedLogBuf{}
			c := e.client(t, Options{Authorizer: set, Logger: slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
			if _, err := c.Fetch(context.Background(), &Target{CanonicalHost: "a.test", URL: tc.start, Authorization: tc.targetAuth}, &bufDst{}); err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			var got []drop
			for _, line := range strings.Split(logs.String(), "\n") {
				if !strings.Contains(line, `"upstream_auth_credentials_dropped_on_redirect"`) {
					continue
				}
				var m map[string]any
				if err := json.Unmarshal([]byte(line), &m); err != nil {
					t.Fatal(err)
				}
				if m["level"] != "DEBUG" || m["canonical_host"] != "a.test" {
					t.Errorf("line %s: want level DEBUG, canonical_host a.test", line)
				}
				if strings.Contains(line, "to=") || strings.Contains(line, "?") {
					t.Errorf("line %s carries the hop's query", line)
				}
				h, _ := m["host"].(string)
				p, _ := m["path"].(string)
				r, _ := m["reason"].(string)
				got = append(got, drop{h, p, r})
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("dropped lines %v, want %v", got, tc.want)
			}
			for _, secret := range []string{aAuth, axAuth, strings.TrimPrefix(aAuth, "Basic "), "A-pass", testAuth} {
				if strings.Contains(logs.String(), secret) {
					t.Errorf("the log carries a credential (%q)", secret)
				}
			}
		})
	}
}

// lockedLogBuf is a goroutine-safe log sink.
type lockedLogBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedLogBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLogBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// Probe follows a same-origin redirect under the download's redirect rule:
// the Authorizer is asked once for the first request and once, as a hop,
// for the redirect's target.
func TestAuthorizer_ProbeHopReDecides(t *testing.T) {
	e := newAuthEnv(t)
	a := &staticAuthorizer{host: "a.test", value: testAuth}
	c := e.client(t, Options{Authorizer: a})
	start := redirectTo("https://a.test", "https://a.test/final")
	res, err := c.Probe(context.Background(), &Target{CanonicalHost: "a.test", URL: start})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if res.Status != http.StatusOK {
		t.Errorf("status=%d, want the redirect target's 200", res.Status)
	}
	if got := e.requests(); len(got) != 2 || got[0].auth != testAuth || got[1].auth != testAuth {
		t.Errorf("requests=%+v, want two HEADs with the header", got)
	}
	want := []string{"a.test " + start, "hop a.test " + start + " -> https://a.test/final"}
	if got := a.calls(); !reflect.DeepEqual(got, want) {
		t.Errorf("Authorizer asked %v, want %v", got, want)
	}
}
