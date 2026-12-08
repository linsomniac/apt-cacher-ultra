package handler

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/linsomniac/apt-cacher-ultra/internal/config"
	"github.com/linsomniac/apt-cacher-ultra/internal/metrics"
)

// The cache's own credentials ([[upstream_auth]] credentials_file, Task 12)
// in the handler. With credentials alone the cache serves every client:
// each download carries the cache's credentials, a client's own header is
// neither checked nor forwarded. With both switches each client is still
// checked with its own header — never with the cache's — while downloads
// carry the cache's credentials, never the client's. These tests reuse
// client_auth_test.go's TLS upstream rig; newAuthHandler hands the rule set
// to the fetch client as its Authorizer, as main.go does.

// cacheUser and cachePass are the cache's credentials in the test
// credentials file; cacheAuth is the header they make.
const (
	cacheUser = "cache-user"
	cachePass = "cache-pass-s3cr3t"
)

var cacheAuth = "Basic " + base64.StdEncoding.EncodeToString([]byte(cacheUser+":"+cachePass))

// cacheCredentials writes an apt auth.conf for the test upstream's host
// (127.0.0.1, any port) and returns its path.
func cacheCredentials(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "auth.conf")
	if err := os.WriteFile(p, []byte("machine 127.0.0.1 login "+cacheUser+" password "+cachePass+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// credsOnlyRule is a rule with credentials_file and no client check.
func credsOnlyRule(t *testing.T) config.UpstreamAuthRule {
	return config.UpstreamAuthRule{Host: "127.0.0.1", PathPrefix: "/", ClientAuth: "none", CredentialsFile: cacheCredentials(t)}
}

// bothRule is a rule with both switches.
func bothRule(t *testing.T) config.UpstreamAuthRule {
	return config.UpstreamAuthRule{Host: "127.0.0.1", PathPrefix: "/", ClientAuth: "upstream", CredentialsFile: cacheCredentials(t)}
}

const otherDeb = "/pool/main/o/other/other_1.0_amd64.deb"

// TestCredentialsOnly_ServesEveryone: a rule with a credentials file and no
// client check. A client without any header gets a protected .deb (its GET
// carried the cache's credentials), then a hit with no upstream request at
// all. A client's own Authorization header is neither forwarded nor
// checked: its miss goes out with the cache's credentials, without a HEAD.
func TestCredentialsOnly_ServesEveryone(t *testing.T) {
	up := newAuthUpstream(t)
	up.protectAll(nil, cacheAuth)
	h, logs := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{credsOnlyRule(t)}})

	rec := authDo(h, up.req(http.MethodGet, hitPath))
	if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != cacheMiss || rec.Body.String() != string(up.body) {
		t.Fatalf("miss: status=%d X-Cache=%q body=%q, want the protected file", rec.Code, rec.Header().Get(hdrXCache), rec.Body.String())
	}
	if dl := up.downloads(); len(dl) != 1 || dl[0].auth != cacheAuth {
		t.Fatalf("downloads=%+v, want one carrying the cache's credentials", dl)
	}
	rec = authDo(h, up.req(http.MethodGet, hitPath))
	if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != cacheHit {
		t.Fatalf("again: status=%d X-Cache=%q, want a 200 hit", rec.Code, rec.Header().Get(hdrXCache))
	}
	if n := len(up.requests()); n != 1 {
		t.Fatalf("upstream saw %d requests, want 1 (the hit asks nothing)", n)
	}
	if _, ok := lastAuthLine(t, logs)["auth_check"]; ok {
		t.Error("auth_check logged in a scope without a client check")
	}

	// A client's own header: not checked, not forwarded.
	rec = authDo(h, up.req(http.MethodGet, otherDeb, goodAuth))
	if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != cacheMiss {
		t.Fatalf("miss with a client header: status=%d X-Cache=%q, want a 200 miss", rec.Code, rec.Header().Get(hdrXCache))
	}
	if rec := authDo(h, up.req(http.MethodGet, hitPath, badAuth)); rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != cacheHit {
		t.Fatalf("hit with a client header: status=%d X-Cache=%q, want a 200 hit", rec.Code, rec.Header().Get(hdrXCache))
	}
	if heads := up.heads(); len(heads) != 0 {
		t.Errorf("HEADs=%+v, want none (no client check)", heads)
	}
	dl := up.downloads()
	if len(dl) != 2 || dl[1].path != otherDeb || dl[1].auth != cacheAuth {
		t.Errorf("downloads=%+v, want the second with the cache's credentials, not the client's", dl)
	}
	for _, s := range up.requests() {
		if s.auth == goodAuth || s.auth == badAuth {
			t.Errorf("a client's header reached upstream: %+v", s)
		}
	}
}

// bothUpstream makes up answer a check (HEAD or Range GET) 200 to goodAuth
// and to the cache's credentials alike — so a check that carried the
// cache's credentials would pass — and 401 with challenges to anything
// else; a download is served only to the cache's credentials.
func bothUpstream(up *authUpstream) {
	up.setProbe(func(w http.ResponseWriter, r *http.Request) {
		if a := r.Header.Get("Authorization"); a != goodAuth && a != cacheAuth {
			authRefuse(w)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	up.setDownload(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != cacheAuth {
			authRefuse(w)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(up.body)))
		_, _ = w.Write(up.body)
	})
}

// TestBothSwitches: the check's HEAD carries the client's header, never the
// cache's; the download's GET carries the cache's, never the client's; a
// client upstream refuses gets 401 though the file is cached; a client
// without a header is checked with no header (and refused).
func TestBothSwitches(t *testing.T) {
	up := newAuthUpstream(t)
	bothUpstream(up)
	h, _ := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{bothRule(t)}})

	rec := authDo(h, up.req(http.MethodGet, hitPath, goodAuth))
	if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != cacheMiss || rec.Body.String() != string(up.body) {
		t.Fatalf("accepted miss: status=%d X-Cache=%q body=%q", rec.Code, rec.Header().Get(hdrXCache), rec.Body.String())
	}
	if heads := up.heads(); len(heads) != 1 || heads[0].auth != goodAuth {
		t.Fatalf("HEADs=%+v, want one carrying the client's header", heads)
	}
	if dl := up.downloads(); len(dl) != 1 || dl[0].auth != cacheAuth {
		t.Fatalf("downloads=%+v, want one carrying the cache's credentials", dl)
	}

	// Refused by upstream: 401 with its challenges, though the file is cached.
	rec = authDo(h, up.req(http.MethodGet, hitPath, badAuth))
	if rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), string(up.body)) {
		t.Fatalf("refused client: status=%d body=%q, want 401 without the file", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Values("WWW-Authenticate"); !slices.Equal(got, authChallenges) {
		t.Errorf("WWW-Authenticate=%q, want %q", got, authChallenges)
	}

	// No header: checked with no header, never with the cache's credentials.
	rec = authDo(h, up.req(http.MethodGet, hitPath))
	if rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), string(up.body)) {
		t.Fatalf("client without a header: status=%d body=%q, want 401 without the file", rec.Code, rec.Body.String())
	}
	heads := up.heads()
	if len(heads) != 3 || heads[1].auth != badAuth || heads[2].hasAuth {
		t.Fatalf("HEADs=%+v, want the refused client's header, then none at all", heads)
	}

	// The accepted client again: a hit after its check, no new download.
	rec = authDo(h, up.req(http.MethodGet, hitPath, goodAuth))
	if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != cacheHit {
		t.Fatalf("accepted hit: status=%d X-Cache=%q", rec.Code, rec.Header().Get(hdrXCache))
	}
	if n := len(up.downloads()); n != 1 {
		t.Errorf("downloads=%d, want 1", n)
	}
	for _, s := range up.heads() {
		if s.auth == cacheAuth {
			t.Errorf("a check carried the cache's credentials: %+v", s)
		}
	}
	for _, s := range up.downloads() {
		if s.auth != cacheAuth {
			t.Errorf("a download carried %q, want the cache's credentials", s.auth)
		}
	}
}

// TestBothSwitches_RefusedDownloadPassesChallenges (carried from the Task 6
// review): in a scope with both switches a download upstream refuses after
// an accepted check — its GET carried the cache's credentials — reaches the
// client as upstream's 401 with upstream's WWW-Authenticate values, and
// nothing is cached.
func TestBothSwitches_RefusedDownloadPassesChallenges(t *testing.T) {
	up := newAuthUpstream(t)
	up.setDownload(func(w http.ResponseWriter, _ *http.Request) { authRefuse(w) })
	h, logs := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{bothRule(t)}})

	rec := authDo(h, up.req(http.MethodGet, hitPath, goodAuth))
	if rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), string(up.body)) {
		t.Fatalf("status=%d body=%q, want upstream's 401", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Values("WWW-Authenticate"); !slices.Equal(got, authChallenges) {
		t.Errorf("WWW-Authenticate=%q, want %q", got, authChallenges)
	}
	if line := lastAuthLine(t, logs); line["outcome"] != "upstream_status" || line["auth_check"] != "allowed" || line["upstream_status"] != float64(401) {
		t.Errorf("line: outcome=%v auth_check=%v upstream_status=%v, want upstream_status allowed 401",
			line["outcome"], line["auth_check"], line["upstream_status"])
	}
	if heads := up.heads(); len(heads) != 1 || heads[0].auth != goodAuth {
		t.Errorf("HEADs=%+v, want one with the client's header", heads)
	}
	if dl := up.downloads(); len(dl) != 1 || dl[0].auth != cacheAuth {
		t.Errorf("downloads=%+v, want one with the cache's credentials", dl)
	}
}

// TestCredentials_RedirectOutOfScope (Fix round 1, ruling R2): a
// credentials-only rule for /public/; upstream answers /public/r with a 302
// to /private/y on the same host, which wants the credential. The hop is
// outside every scope, so it goes without the cache's credentials and the
// client does not get /private/y's bytes.
func TestCredentials_RedirectOutOfScope(t *testing.T) {
	up := newAuthUpstream(t)
	private := []byte("private bytes behind the cache's credentials")
	up.setDownload(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/public/r":
			http.Redirect(w, r, up.srv.URL+"/private/y", http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/private/") && r.Header.Get("Authorization") == cacheAuth:
			w.Header().Set("Content-Length", fmt.Sprint(len(private)))
			_, _ = w.Write(private)
		default:
			authRefuse(w)
		}
	})
	cred := credsOnlyRule(t)
	cred.PathPrefix = "/public/"
	h, _ := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{cred}})

	rec := authDo(h, up.req(http.MethodGet, "/public/r"))
	if bytes.Contains(rec.Body.Bytes(), private) || rec.Code == http.StatusOK {
		t.Fatalf("status=%d body=%q: the client got /private/y through the redirect", rec.Code, rec.Body.String())
	}
	dl := up.downloads()
	if len(dl) != 2 || dl[0].path != "/public/r" || dl[0].auth != cacheAuth || dl[1].path != "/private/y" || dl[1].hasAuth {
		t.Errorf("downloads=%+v, want /public/r with the cache's credentials, then /private/y without any", dl)
	}
}

// TestBothSwitches_RedirectIntoScopeBypass (Fix round 1, amendment R2'):
// a rule for /private/ with both switches. A client with no header asks
// for /open/r, outside every rule (no check runs); upstream redirects it,
// same origin, to /private/y, which wants the cache's credential. The hop
// must not gain the /private/ rule's credential: the unchecked client does
// not get /private/y's bytes, and upstream never sees the cache's
// credential on that chain.
func TestBothSwitches_RedirectIntoScopeBypass(t *testing.T) {
	up := newAuthUpstream(t)
	private := []byte("private bytes a client must pass the check for")
	up.setDownload(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open/r":
			http.Redirect(w, r, up.srv.URL+"/private/y", http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/private/") && r.Header.Get("Authorization") == cacheAuth:
			w.Header().Set("Content-Length", fmt.Sprint(len(private)))
			_, _ = w.Write(private)
		default:
			authRefuse(w)
		}
	})
	rule := bothRule(t)
	rule.PathPrefix = "/private/"
	h, _ := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{rule}})

	rec := authDo(h, up.req(http.MethodGet, "/open/r"))
	if bytes.Contains(rec.Body.Bytes(), private) || rec.Code == http.StatusOK {
		t.Fatalf("status=%d body=%q: an unchecked client got /private/y through the redirect", rec.Code, rec.Body.String())
	}
	for _, s := range up.requests() {
		if s.auth == cacheAuth {
			t.Errorf("upstream saw the cache's credential: %+v", s)
		}
	}
	if heads := up.heads(); len(heads) != 0 {
		t.Errorf("HEADs=%+v, want no check (/open/r is outside every rule)", heads)
	}
	dl := up.downloads()
	if len(dl) != 2 || dl[0].path != "/open/r" || dl[0].hasAuth || dl[1].path != "/private/y" || dl[1].hasAuth {
		t.Errorf("downloads=%+v, want /open/r then /private/y, neither with a header", dl)
	}
}

// TestCredentials_NeverLogged extends the never-logged tests to the cache's
// own credentials: after a success, a refusal and a failure, in a scope with
// credentials alone and in one with both switches, neither the header nor
// the password appears in a log line (debug level), a metric or a response
// to the client.
func TestCredentials_NeverLogged(t *testing.T) {
	token := strings.TrimPrefix(cacheAuth, "Basic ")
	for name, rule := range map[string]func(*testing.T) config.UpstreamAuthRule{
		"credentials only": credsOnlyRule,
		"both switches":    bothRule,
	} {
		t.Run(name, func(t *testing.T) {
			up := newAuthUpstream(t)
			up.setDownload(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.Contains(r.URL.Path, "refused"):
					authRefuse(w)
				case strings.Contains(r.URL.Path, "failed"):
					conn, _, err := w.(http.Hijacker).Hijack()
					if err == nil {
						_ = conn.Close()
					}
				default:
					w.Header().Set("Content-Length", fmt.Sprint(len(up.body)))
					_, _ = w.Write(up.body)
				}
			})
			h, logs := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{rule(t)}, logLevel: slog.LevelDebug})

			var responses bytes.Buffer
			for _, c := range []struct {
				path string
				code int
			}{
				{hitPath, http.StatusOK},
				{"/pool/main/r/refused/refused_1_amd64.deb", http.StatusUnauthorized},
				{"/pool/main/f/failed/failed_1_amd64.deb", http.StatusBadGateway},
			} {
				rec := authDo(h, up.req(http.MethodGet, c.path, goodAuth))
				if rec.Code != c.code {
					t.Fatalf("%s: status=%d, want %d", c.path, rec.Code, c.code)
				}
				_ = rec.Header().Write(&responses)
				responses.Write(rec.Body.Bytes())
			}
			for _, s := range up.downloads() {
				if s.auth != cacheAuth {
					t.Fatalf("download %+v did not carry the cache's credentials: the test proves nothing", s)
				}
			}
			logs.mu.Lock()
			text := logs.buf.String()
			logs.mu.Unlock()
			if text == "" {
				t.Fatal("nothing was logged")
			}
			var m bytes.Buffer
			metrics.Default.Render(&m)
			for _, secret := range []string{token, cachePass} {
				if strings.Contains(text, secret) {
					t.Errorf("%q was logged", secret)
				}
				if strings.Contains(m.String(), secret) {
					t.Errorf("%q is in a metric", secret)
				}
				if strings.Contains(responses.String(), secret) {
					t.Errorf("%q reached the client", secret)
				}
			}
		})
	}
}
