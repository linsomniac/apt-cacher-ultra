package handler

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"

	"github.com/linsomniac/apt-cacher-ultra/internal/config"
)

// Task 12 review, ruling R1: on a host that has any [[upstream_auth]] rule
// (https), a client request whose decoded path has a dot-dot segment is
// answered 400 bad_request before the client check, before any cache
// lookup and with no upstream request. Scope is decided on the literal
// path while upstream resolves the dots, so such a path could get the
// cache's credentials, or a pooled blob, outside the scope the operator
// configured. Hosts without rules, and http, are unchanged.

// wantDotDotRefused checks that rec is the refusal and that upstream saw
// nothing since before (its request count then).
func wantDotDotRefused(t *testing.T, up *authUpstream, logs *strictLogBuf, rec *httptest.ResponseRecorder, before int, p string) {
	t.Helper()
	if rec.Code != http.StatusBadRequest {
		t.Errorf("%s: status=%d, want 400", p, rec.Code)
	}
	if line := lastAuthLine(t, logs); line["outcome"] != "bad_request" {
		t.Errorf("%s: outcome=%v, want bad_request", p, line["outcome"])
	} else if _, ok := line["auth_check"]; ok {
		t.Errorf("%s: auth_check=%v, want no check", p, line["auth_check"])
	}
	if got := up.requests(); len(got) != before {
		t.Errorf("%s: upstream saw %+v, want no request", p, got[before:])
	}
}

// (a) A credentials-only rule for /public/: /public/../private/x.deb is
// refused with no upstream request.
func TestDotDot_CredentialsScopeRefused(t *testing.T) {
	up := newAuthUpstream(t)
	cred := credsOnlyRule(t)
	cred.PathPrefix = "/public/"
	h, logs := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{cred}})
	for _, p := range []string{"/public/../private/x.deb", "/public/%2e%2e/private/x.deb", "/public/..;/private/x.deb"} {
		before := len(up.requests())
		rec := authDo(h, up.req(http.MethodGet, p))
		wantDotDotRefused(t, up, logs, rec, before, p)
	}
}

// (b) The review's example: a /private/ client_auth rule, a protected
// package in the pool, and a by-hash request whose literal path is in the
// scope but resolves to /open/, which upstream answers 200 for anyone.
// Gate 5 of the pool fallback trusts the rule matched on the literal path,
// so without the refusal the check passes on /open/ and the pool serves
// the protected bytes by their hash.
//
// A plain ".." suite never reaches the pool: aptpath.SuitePath gives a path
// with a ".." segment no suite, and gate 1 wants one. "..;" does reach it:
// SuitePath sees an ordinary segment, and a Tomcat-family upstream
// (tomcatPath) resolves it as "..". Both are refused now; the "..;" case is
// the one that served the blob before.
func TestDotDot_ByHashPoolDodgeRefused(t *testing.T) {
	for _, dots := range []string{"..;", ".."} {
		t.Run(dots, func(t *testing.T) {
			up := newAuthUpstream(t)
			secret := []byte("protected package bytes behind /private/")
			// Downloads, path resolved as the upstream does: /private/ for
			// anyone (the check protects them), nothing elsewhere.
			up.setDownload(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(tomcatPath(r.URL.Path), "/private/") {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Length", fmt.Sprint(len(secret)))
				_, _ = w.Write(secret)
			})
			// Checks, path resolved first: /open/ is open to anyone, the
			// rest wants goodAuth.
			up.setProbe(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(tomcatPath(r.URL.Path), "/open/") || r.Header.Get("Authorization") == goodAuth {
					w.WriteHeader(http.StatusOK)
					return
				}
				authRefuse(w)
			})
			h, logs := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{
				{Host: "127.0.0.1", PathPrefix: "/private/", ClientAuth: "upstream"},
			}})
			if rec := authDo(h, up.req(http.MethodGet, "/private/pool/main/s/secret/secret_1_amd64.deb", goodAuth)); rec.Code != http.StatusOK {
				t.Fatalf("prime: status=%d", rec.Code)
			}
			suite := "/private/" + dots + "/open/dists/x"
			if dots == ".." {
				suite = "/private/open/dists/x" // a ".." path has no suite; any known one will do
			}
			if err := h.cache.EnsureSuiteForTest(context.Background(), "https", "127.0.0.1", suite); err != nil {
				t.Fatal(err)
			}
			p := "/private/" + dots + "/open/dists/x/main/binary-amd64/by-hash/SHA256/" + sha256Hex(secret)
			before := len(up.requests())
			rec := authDo(h, up.req(http.MethodGet, p))
			if bytes.Contains(rec.Body.Bytes(), secret) {
				t.Fatalf("%s: status=%d X-Cache=%q: the protected blob was served without a credential",
					p, rec.Code, rec.Header().Get(hdrXCache))
			}
			wantDotDotRefused(t, up, logs, rec, before, p)
		})
	}
}

// tomcatPath resolves p as a Tomcat-family server does: ";params" are cut
// from each segment, then the dots are resolved.
func tomcatPath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		if j := strings.IndexByte(s, ';'); j >= 0 {
			segs[i] = s[:j]
		}
	}
	return path.Clean(strings.Join(segs, "/"))
}

// (c) A host with a rule for /private/ only: a dot-dot path outside every
// prefix is refused too (the host has a rule).
func TestDotDot_OutsideEveryPrefixRefused(t *testing.T) {
	up := newAuthUpstream(t)
	h, logs := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{
		{Host: "127.0.0.1", PathPrefix: "/private/", ClientAuth: "upstream"},
	}})
	before := len(up.requests())
	rec := authDo(h, up.req(http.MethodGet, "/other/../x.deb"))
	wantDotDotRefused(t, up, logs, rec, before, "/other/../x.deb")
}

// (d) A host without a rule: the same path is served as before — a miss,
// downloaded with its literal path — with no rule set at all and with a
// rule for another host.
func TestDotDot_HostWithoutRuleUnchanged(t *testing.T) {
	for name, o := range map[string]authHandlerOpts{
		"no rule set":             {noSet: true},
		"a rule for another host": {rules: []config.UpstreamAuthRule{{Host: "other.example", PathPrefix: "/", ClientAuth: "upstream"}}},
	} {
		t.Run(name, func(t *testing.T) {
			up := newAuthUpstream(t)
			h, logs := newAuthHandler(t, up, o)
			rec := authDo(h, up.req(http.MethodGet, "/public/../private/x.deb"))
			if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != cacheMiss || rec.Body.String() != string(up.body) {
				t.Fatalf("status=%d X-Cache=%q body=%q, want a 200 miss", rec.Code, rec.Header().Get(hdrXCache), rec.Body.String())
			}
			if line := lastAuthLine(t, logs); line["outcome"] != "miss" {
				t.Errorf("outcome=%v, want miss", line["outcome"])
			}
			if dl := up.downloads(); len(dl) != 1 || dl[0].path != "/public/../private/x.deb" || dl[0].hasAuth {
				t.Errorf("downloads=%+v, want the literal path without a header", dl)
			}
		})
	}
}

// (e) "." and empty segments escape nothing and are not refused.
func TestDotDot_DotAndEmptySegmentsServed(t *testing.T) {
	up := newAuthUpstream(t)
	cred := credsOnlyRule(t)
	cred.PathPrefix = "/public/"
	up.protectAll(nil, cacheAuth)
	h, _ := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{cred}})
	for _, p := range []string{"/public/./x.deb", "/public//y.deb"} {
		before := len(up.downloads())
		rec := authDo(h, up.req(http.MethodGet, p))
		if rec.Code == http.StatusBadRequest {
			t.Errorf("%s: refused with 400", p)
		}
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status=%d, want 200", p, rec.Code)
		}
		if n := len(up.downloads()); n != before+1 {
			t.Errorf("%s: downloads %d -> %d, want one", p, before, n)
		}
	}
}

// (f) http on a host whose rules are https: not refused (rules are
// https-only, so the host has no rule for http).
func TestDotDot_HTTPOnRuleHostUnchanged(t *testing.T) {
	up := newAuthUpstream(t)
	var seen []string
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path)
		_, _ = w.Write([]byte("plain bytes"))
	}))
	t.Cleanup(plain.Close)
	h, _ := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{credsOnlyRule(t)}})
	rec := authDo(h, httptest.NewRequest(http.MethodGet, plain.URL+"/public/../x.deb", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "plain bytes" {
		t.Fatalf("status=%d body=%q, want the plain server's 200", rec.Code, rec.Body.String())
	}
	if len(seen) != 1 || seen[0] != "/public/../x.deb" {
		t.Errorf("plain upstream saw %v, want the literal path once", seen)
	}
}
