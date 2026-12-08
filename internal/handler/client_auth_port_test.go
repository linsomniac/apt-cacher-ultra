package handler

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/config"
)

// Final review F1: an [[upstream_auth]] rule applies to one upstream port
// (443 unless configured). The cache key has no port, so on a host with any
// rule (https) a client request whose upstream URL reaches another port is
// answered 400 bad_request, at the dot-dot refusal's place: before the
// client check, before any cache lookup, with no upstream request.
// Otherwise the check (and the cache's credential) would go to a port the
// client chose, and the hit path would serve what was cached through the
// rule's port. Hosts without rules, and http, are unchanged.

// otherPortUpstream is a second TLS server on the same host (127.0.0.1) and
// another port, which answers every probe 200 and every download with its
// own bytes. httptest's servers share one certificate, so the rig's fetch
// client trusts it too.
func otherPortUpstream(t *testing.T) *authUpstream {
	t.Helper()
	b := newAuthUpstream(t)
	b.body = []byte("bytes of the other port")
	b.setProbe(status(http.StatusOK))
	return b
}

// The reviewer's bypass: a protected file cached through the rule's port A;
// a client without credentials asks for it through port B, whose server
// answers every HEAD 200. Before the fix the check went to B, passed, and
// the hit path served the protected blob.
func TestPort_OtherPortRefused(t *testing.T) {
	up := newAuthUpstream(t)
	other := otherPortUpstream(t)
	h, logs := newAuthHandler(t, up, authHandlerOpts{})
	if rec := authDo(h, up.req(http.MethodGet, hitPath, goodAuth)); rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != cacheMiss {
		t.Fatalf("prime through the rule's port: status=%d X-Cache=%q", rec.Code, rec.Header().Get(hdrXCache))
	}
	for name, target := range map[string]string{
		"absolute form":    other.srv.URL + hitPath,
		"HTTPS/// form":    "http://HTTPS///" + strings.TrimPrefix(other.srv.URL, "https://") + hitPath,
		"absolute, header": other.srv.URL + hitPath,
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, target, nil)
			if name == "absolute, header" {
				r.Header.Set("Authorization", badAuth)
			}
			before := len(up.requests())
			rec := authDo(h, r)
			if bytes.Contains(rec.Body.Bytes(), up.body) {
				t.Fatalf("status=%d X-Cache=%q: the protected blob was served through another port",
					rec.Code, rec.Header().Get(hdrXCache))
			}
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status=%d, want 400", rec.Code)
			}
			if line := lastAuthLine(t, logs); line["outcome"] != "bad_request" {
				t.Errorf("outcome=%v, want bad_request", line["outcome"])
			} else if _, ok := line["auth_check"]; ok {
				t.Errorf("auth_check=%v, want no check", line["auth_check"])
			}
			if got := other.requests(); len(got) != 0 {
				t.Errorf("the other port saw %+v, want no request", got)
			}
			if got := up.requests(); len(got) != before {
				t.Errorf("the rule's port saw %+v, want no request", got[before:])
			}
		})
	}
}

// The cache's own credential (a path-less stanza, which apt lets cover any
// port) never goes to another port: the request is refused before a
// download, and the other port sees nothing.
func TestPort_CredentialsScopeOtherPortRefused(t *testing.T) {
	up := newAuthUpstream(t)
	other := otherPortUpstream(t)
	h, logs := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{credsOnlyRule(t)}})
	rec := authDo(h, httptest.NewRequest(http.MethodGet, other.srv.URL+"/pool/x.deb", nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status=%d, want 400", rec.Code)
	}
	if line := lastAuthLine(t, logs); line["outcome"] != "bad_request" {
		t.Errorf("outcome=%v, want bad_request", line["outcome"])
	}
	if got := other.requests(); len(got) != 0 {
		t.Errorf("the other port saw %+v, want no request", got)
	}
}

// The rule's port written out is accepted: every rig request names it (the
// test upstream's port), and the refusal does not fire for it.
// Port 443 written out and left out are the same port: with a rule for 443
// both forms reach the check (nothing listens on 127.0.0.1:443 for the rig,
// so both end the same way, a failed check), neither is a 400.
func TestPort_RulePortAccepted(t *testing.T) {
	up := newAuthUpstream(t)
	h, _ := newAuthHandler(t, up, authHandlerOpts{})
	if rec := authDo(h, up.req(http.MethodGet, hitPath, goodAuth)); rec.Code != http.StatusOK {
		t.Fatalf("the rule's port written out: status=%d, want 200", rec.Code)
	}

	rule443 := clientRule
	rule443.Port = 443
	h, logs := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{rule443}, checkTimeout: 2 * time.Second})
	var outcomes []any
	var codes []int
	for _, target := range []string{"https://127.0.0.1" + hitPath, "https://127.0.0.1:443" + hitPath} {
		rec := authDo(h, httptest.NewRequest(http.MethodGet, target, nil))
		line := lastAuthLine(t, logs)
		if rec.Code == http.StatusBadRequest || line["outcome"] == "bad_request" {
			t.Errorf("%s: refused (status=%d outcome=%v)", target, rec.Code, line["outcome"])
		}
		if line["auth_check"] == nil {
			t.Errorf("%s: no client check (line %v)", target, line)
		}
		outcomes, codes = append(outcomes, line["outcome"]), append(codes, rec.Code)
	}
	if outcomes[0] != outcomes[1] || codes[0] != codes[1] {
		t.Errorf("port-less %v/%d and :443 %v/%d differ", outcomes[0], codes[0], outcomes[1], codes[1])
	}
}

// A host without rules: requests on any port behave as before (no rule set
// at all, and a rule for another host). And http on a host whose rules are
// https: not refused on another port.
func TestPort_HostWithoutRuleUnchanged(t *testing.T) {
	for name, o := range map[string]authHandlerOpts{
		"no rule set":             {noSet: true},
		"a rule for another host": {rules: []config.UpstreamAuthRule{{Host: "other.example", PathPrefix: "/", ClientAuth: "upstream"}}},
	} {
		t.Run(name, func(t *testing.T) {
			up := newAuthUpstream(t)
			other := otherPortUpstream(t)
			h, logs := newAuthHandler(t, up, o)
			for _, u := range []*authUpstream{up, other} {
				rec := authDo(h, u.req(http.MethodGet, hitPath))
				if rec.Code != http.StatusOK || rec.Body.String() != string(up.body) {
					t.Fatalf("%s: status=%d body=%q, want 200 with the first bytes cached", u.srv.URL, rec.Code, rec.Body.String())
				}
				if line := lastAuthLine(t, logs); line["outcome"] == "bad_request" {
					t.Errorf("%s: outcome=bad_request", u.srv.URL)
				}
			}
		})
	}
	t.Run("http on a rule host", func(t *testing.T) {
		up := newAuthUpstream(t)
		plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("plain bytes"))
		}))
		t.Cleanup(plain.Close)
		h, _ := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{credsOnlyRule(t)}})
		rec := authDo(h, httptest.NewRequest(http.MethodGet, plain.URL+"/pool/x.deb", nil))
		if rec.Code != http.StatusOK || rec.Body.String() != "plain bytes" {
			t.Fatalf("status=%d body=%q, want the plain server's 200", rec.Code, rec.Body.String())
		}
	})
}
