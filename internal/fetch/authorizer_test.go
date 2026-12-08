package fetch

import (
	"context"
	"net/url"
	"sync"
	"testing"
)

// The cache's own credentials (Options.Authorizer, Task 12): authorize asks
// the Authorizer when the Target carries no Authorization of its own, for
// Fetch, Conditional and Probe alike, and then applies the one sending rule
// (https, the canonical host) and the redirect rule unchanged. The redirect
// table, the upstream.proxy test and the never-logged test in auth_test.go
// run once per authSource.

// staticAuthorizer answers value for every URL of host, whatever its scheme,
// path or port: the sending rule is fetch's to enforce, not the
// Authorizer's. It records what it was asked.
type staticAuthorizer struct {
	host, value string

	mu    sync.Mutex
	asked []string // canonicalHost + " " + URL, in order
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
	t.Run("asked once per request, never for a redirect hop", func(t *testing.T) {
		e := newAuthEnv(t)
		a := &staticAuthorizer{host: "a.test", value: testAuth}
		c := e.client(t, Options{Authorizer: a})
		start := redirectTo("https://a.test", redirectTo("https://b.test", "https://a.test/final"))
		if _, err := c.Fetch(context.Background(), &Target{CanonicalHost: "a.test", URL: start}, &bufDst{}); err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if n := len(a.calls()); n != 1 {
			t.Errorf("Authorizer asked %d times (%q), want once", n, a.calls())
		}
		got := e.requests()
		if len(got) != 3 || got[0].auth != testAuth || got[1].auth != "" || got[2].auth != "" {
			t.Errorf("hops=%+v, want the header on the first only", got)
		}
	})
}
