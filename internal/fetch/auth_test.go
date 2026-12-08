package fetch

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testAuth      = "Basic dXNlcjpwYXNz"
	testAuthToken = "dXNlcjpwYXNz"
)

// authSeenRequest is what an upstream recorded about one request.
type authSeenRequest struct {
	scheme, host, path, auth string
}

// authEnv is a set of virtual upstream hosts (a.test, sub.a.test, b.test,
// each on any port) that all dial the same local TLS server, plus a plain
// http server for "<host>:80". r.Host tells the handler which virtual origin
// the client meant. A request to /r?to=<url>, or to <dir>/r?to=<url>,
// answers 302 to <url>, or the status &code=<n> names.
type authEnv struct {
	t        *testing.T
	mu       sync.Mutex
	seen     []authSeenRequest
	tlsSrv   *httptest.Server
	plainSrv *httptest.Server
	extra    func(w http.ResponseWriter, r *http.Request) bool // optional hook, true = handled
}

func newAuthCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "a.test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"a.test", "sub.a.test", "b.test"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

func newAuthEnv(t *testing.T) *authEnv {
	t.Helper()
	e := &authEnv{t: t}
	cert := newAuthCert(t)
	h := http.HandlerFunc(e.handle)
	e.tlsSrv = httptest.NewUnstartedServer(h)
	e.tlsSrv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	e.tlsSrv.StartTLS()
	e.plainSrv = httptest.NewServer(h)
	t.Cleanup(e.tlsSrv.Close)
	t.Cleanup(e.plainSrv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(cert.Leaf)
	t.Cleanup(SetRootCAsForTest(pool))
	return e
}

func (e *authEnv) handle(w http.ResponseWriter, r *http.Request) {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	e.mu.Lock()
	e.seen = append(e.seen, authSeenRequest{scheme, r.Host, r.URL.Path, r.Header.Get("Authorization")})
	e.mu.Unlock()
	if e.extra != nil && e.extra(w, r) {
		return
	}
	if (r.URL.Path == "/r" || strings.HasSuffix(r.URL.Path, "/r")) && r.URL.Query().Has("to") {
		code := http.StatusFound
		if c, err := strconv.Atoi(r.URL.Query().Get("code")); err == nil {
			code = c
		}
		http.Redirect(w, r, r.URL.Query().Get("to"), code)
		return
	}
	_, _ = io.WriteString(w, "payload")
}

func (e *authEnv) requests() []authSeenRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]authSeenRequest(nil), e.seen...)
}

func (e *authEnv) reset() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seen = nil
}

func (e *authEnv) client(t *testing.T, opts Options) *Client {
	t.Helper()
	if opts.ConnectTimeout == 0 {
		opts.ConnectTimeout = 2 * time.Second
	}
	if opts.TotalTimeout == 0 {
		opts.TotalTimeout = 5 * time.Second
	}
	if opts.AllowedHostRegex == nil {
		opts.AllowedHostRegex = []string{`^(a|b|sub\.a)\.test$`}
	}
	opts.dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		real := e.tlsSrv.Listener.Addr().String()
		if strings.HasSuffix(addr, ":80") {
			real = e.plainSrv.Listener.Addr().String()
		}
		return (&net.Dialer{}).DialContext(ctx, network, real)
	}
	c, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(c.httpClient.CloseIdleConnections)
	return c
}

func redirectTo(from, to string) string {
	return from + "/r?to=" + url.QueryEscape(to)
}

func TestFetch_SendsTargetAuthorization(t *testing.T) {
	e := newAuthEnv(t)
	c := e.client(t, Options{})
	tg := &Target{CanonicalHost: "a.test", URL: "https://a.test/x", Authorization: testAuth}
	if _, err := c.Fetch(context.Background(), tg, &bufDst{}); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if _, err := c.Conditional(context.Background(), tg, "", "", 1024); err != nil {
		t.Fatalf("Conditional: %v", err)
	}
	got := e.requests()
	if len(got) != 2 {
		t.Fatalf("requests=%v, want 2", got)
	}
	for i, r := range got {
		if r.auth != testAuth {
			t.Errorf("request %d (%v): Authorization=%q, want %q", i, r, r.auth, testAuth)
		}
	}
}

func TestFetch_NoAuthorizationByDefault(t *testing.T) {
	e := newAuthEnv(t)
	c := e.client(t, Options{})
	tg := &Target{CanonicalHost: "a.test", URL: "https://a.test/x"}
	if _, err := c.Fetch(context.Background(), tg, &bufDst{}); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if _, err := c.Conditional(context.Background(), tg, "", "", 1024); err != nil {
		t.Fatalf("Conditional: %v", err)
	}
	got := e.requests()
	if len(got) != 2 {
		t.Fatalf("requests=%v, want 2", got)
	}
	for i, r := range got {
		if r.auth != "" {
			t.Errorf("request %d: Authorization=%q, want none", i, r.auth)
		}
	}
}

func TestFetch_NoAuthorizationOverHTTP(t *testing.T) {
	e := newAuthEnv(t)
	c := e.client(t, Options{})
	tg := &Target{CanonicalHost: "a.test", URL: "http://a.test/x", Authorization: testAuth}
	if _, err := c.Fetch(context.Background(), tg, &bufDst{}); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if _, err := c.Conditional(context.Background(), tg, "", "", 1024); err != nil {
		t.Fatalf("Conditional: %v", err)
	}
	got := e.requests()
	if len(got) != 2 {
		t.Fatalf("requests=%v, want 2", got)
	}
	for i, r := range got {
		if r.scheme != "http" || r.auth != "" {
			t.Errorf("request %d: %+v, want plain http with no Authorization", i, r)
		}
	}
}

func TestFetch_NoAuthorizationWhenHostDiffers(t *testing.T) {
	// authorize is the sending rule's last line of defence: Fetch and
	// Conditional reject a URL host that is not CanonicalHost before it runs
	// (ErrInvalidURL), so the rule is exercised on the request directly too.
	c := &Client{}
	for _, tc := range []struct {
		name, url, canon, auth string
		want                   string
	}{
		{"same host", "https://a.test/x", "a.test", testAuth, testAuth},
		{"case blind", "https://A.TEST./x", "a.test", testAuth, testAuth},
		{"host differs", "https://b.test/x", "a.test", testAuth, ""},
		{"subdomain differs", "https://sub.a.test/x", "a.test", testAuth, ""},
		{"http", "http://a.test/x", "a.test", testAuth, ""},
		{"empty value", "https://a.test/x", "a.test", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, tc.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			c.authorize(req, &Target{CanonicalHost: tc.canon, Authorization: tc.auth})
			if got := req.Header.Get("Authorization"); got != tc.want {
				t.Errorf("Authorization=%q, want %q", got, tc.want)
			}
		})
	}
	// And through Fetch/Conditional: the mismatch is an error, nothing is sent.
	e := newAuthEnv(t)
	cl := e.client(t, Options{})
	tg := &Target{CanonicalHost: "b.test", URL: "https://a.test/x", Authorization: testAuth}
	if _, err := cl.Fetch(context.Background(), tg, &bufDst{}); err == nil {
		t.Errorf("Fetch with mismatched host: want error")
	}
	if _, err := cl.Conditional(context.Background(), tg, "", "", 1024); err == nil {
		t.Errorf("Conditional with mismatched host: want error")
	}
	if n := len(e.requests()); n != 0 {
		t.Errorf("upstream saw %d requests, want 0", n)
	}
}

func TestFetch_ResumeKeepsAuthorization(t *testing.T) {
	e := newAuthEnv(t)
	full := []byte("hello world")
	const half = 6
	var n int
	e.extra = func(w http.ResponseWriter, r *http.Request) bool {
		e.mu.Lock()
		n++
		attempt := n
		e.mu.Unlock()
		if attempt == 1 {
			conn, bw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("Hijack: %v", err)
				return true
			}
			_, _ = fmt.Fprintf(bw, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nETag: \"v1\"\r\n\r\n", len(full))
			_, _ = bw.Write(full[:half])
			_ = bw.Flush()
			_ = conn.Close()
			return true
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", half, len(full)-1, len(full)))
		w.Header().Set("Content-Length", fmt.Sprint(len(full)-half))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(full[half:])
		return true
	}
	c := e.client(t, Options{MaxRetries: 2})
	dst := &bufDst{}
	_, err := c.Fetch(context.Background(), &Target{CanonicalHost: "a.test", URL: "https://a.test/x", Authorization: testAuth}, dst)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if dst.String() != string(full) {
		t.Fatalf("body=%q", dst.String())
	}
	got := e.requests()
	if len(got) != 2 {
		t.Fatalf("requests=%v, want 2 (initial + resume)", got)
	}
	for i, r := range got {
		if r.auth != testAuth {
			t.Errorf("request %d: Authorization=%q, want %q", i, r.auth, testAuth)
		}
	}
}

func TestFetch_RedirectRule(t *testing.T) {
	type hop struct {
		host, path string
		wantAuth   bool
	}
	for _, tc := range []struct {
		name  string
		start func() string
		hops  []hop
	}{
		{"same origin", func() string { return redirectTo("https://a.test", "https://a.test/final") },
			[]hop{{"a.test", "/r", true}, {"a.test", "/final", true}}},
		{"other path same origin", func() string { return redirectTo("https://a.test", "https://a.test/deep/other") },
			[]hop{{"a.test", "/r", true}, {"a.test", "/deep/other", true}}},
		{"explicit default port is the same origin", func() string { return redirectTo("https://a.test", "https://a.test:443/final") },
			[]hop{{"a.test", "/r", true}, {"a.test:443", "/final", true}}},
		{"subdomain", func() string { return redirectTo("https://a.test", "https://sub.a.test/final") },
			[]hop{{"a.test", "/r", true}, {"sub.a.test", "/final", false}}},
		{"other host", func() string { return redirectTo("https://a.test", "https://b.test/final") },
			[]hop{{"a.test", "/r", true}, {"b.test", "/final", false}}},
		{"same host other port", func() string { return redirectTo("https://a.test", "https://a.test:8443/final") },
			[]hop{{"a.test", "/r", true}, {"a.test:8443", "/final", false}}},
		{"https to http same host", func() string { return redirectTo("https://a.test", "http://a.test/final") },
			[]hop{{"a.test", "/r", true}, {"a.test", "/final", false}}},
		{"A to B to A", func() string {
			return redirectTo("https://a.test", redirectTo("https://b.test", "https://a.test/final"))
		}, []hop{{"a.test", "/r", true}, {"b.test", "/r", false}, {"a.test", "/final", false}}},
		// The away-and-back cases net/http itself keeps the header for on
		// both hops; only sameOriginChain's via[1:] loop stops the return.
		{"away to a subdomain and back", func() string {
			return redirectTo("https://a.test", redirectTo("https://sub.a.test", "https://a.test/final"))
		}, []hop{{"a.test", "/r", true}, {"sub.a.test", "/r", false}, {"a.test", "/final", false}}},
		{"away to another port and back", func() string {
			return redirectTo("https://a.test", redirectTo("https://a.test:8443", "https://a.test/final"))
		}, []hop{{"a.test", "/r", true}, {"a.test:8443", "/r", false}, {"a.test", "/final", false}}},
		{"away to http and back", func() string {
			return redirectTo("https://a.test", redirectTo("http://a.test", "https://a.test/final"))
		}, []hop{{"a.test", "/r", true}, {"a.test", "/r", false}, {"a.test", "/final", false}}},
	} {
		// Once per source of the credential: a Target's own and the
		// client's Authorizer (authorizer_test.go) obey the same rule.
		for _, src := range authSources {
			t.Run(src.name+"/"+tc.name, func(t *testing.T) {
				e := newAuthEnv(t)
				tg := &Target{CanonicalHost: "a.test", URL: tc.start()}
				c := e.client(t, src.apply(Options{AllowHTTPSToHTTPRedirect: true}, tg))
				check := func(call string) {
					got := e.requests()
					if len(got) != len(tc.hops) {
						t.Fatalf("%s: requests=%+v, want %d hops", call, got, len(tc.hops))
					}
					for i, h := range tc.hops {
						want := ""
						if h.wantAuth {
							want = testAuth
						}
						if got[i].host != h.host || got[i].path != h.path || got[i].auth != want {
							t.Errorf("%s hop %d: %+v, want host=%s path=%s auth=%q", call, i, got[i], h.host, h.path, want)
						}
					}
				}
				if _, err := c.Fetch(context.Background(), tg, &bufDst{}); err != nil {
					t.Fatalf("Fetch: %v", err)
				}
				check("Fetch")
				e.reset()
				// Conditional shares the client's redirect policy.
				if _, err := c.Conditional(context.Background(), tg, "", "", 1024); err != nil {
					t.Fatalf("Conditional: %v", err)
				}
				check("Conditional")
			})
		}
	}
}

func TestFetch_AuthorizationNotSentToUpstreamProxy(t *testing.T) {
	for _, src := range authSources {
		t.Run(src.name, func(t *testing.T) { testAuthorizationNotSentToUpstreamProxy(t, src) })
	}
}

func testAuthorizationNotSentToUpstreamProxy(t *testing.T, src authSource) {
	var originAuth atomic.Value
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originAuth.Store(r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, "payload")
	}))
	t.Cleanup(origin.Close)
	pool := x509.NewCertPool()
	pool.AddCert(origin.Certificate())
	t.Cleanup(SetRootCAsForTest(pool))

	var mu sync.Mutex
	var proxySaw []http.Header
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		proxySaw = append(proxySaw, r.Header.Clone())
		mu.Unlock()
		if r.Method != http.MethodConnect {
			http.Error(w, "only CONNECT", http.StatusBadRequest)
			return
		}
		up, err := net.Dial("tcp", origin.Listener.Addr().String())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			_ = up.Close()
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		_ = buf.Flush()
		go func() { _, _ = io.Copy(up, buf); _ = up.Close() }()
		_, _ = io.Copy(conn, up)
		_ = conn.Close()
	}))
	t.Cleanup(proxy.Close)

	tg := &Target{CanonicalHost: "example.com", URL: "https://example.com/x"}
	c, err := New(src.apply(Options{
		ConnectTimeout:   2 * time.Second,
		TotalTimeout:     5 * time.Second,
		AllowedHostRegex: []string{`^example\.com$`},
		Proxy:            proxy.URL,
	}, tg))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(c.httpClient.CloseIdleConnections)
	_, err = c.Fetch(context.Background(), tg, &bufDst{})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(proxySaw) == 0 {
		t.Fatalf("proxy saw no CONNECT")
	}
	for _, h := range proxySaw {
		if h.Get("Authorization") != "" {
			t.Errorf("proxy request carried Authorization %q", h.Get("Authorization"))
		}
	}
	if got, _ := originAuth.Load().(string); got != testAuth {
		t.Errorf("tunnelled request Authorization=%q, want %q", got, testAuth)
	}
}

func TestFetch_AuthorizationNeverLogged(t *testing.T) {
	for _, src := range authSources {
		t.Run(src.name, func(t *testing.T) { testAuthorizationNeverLogged(t, src) })
	}
}

func testAuthorizationNeverLogged(t *testing.T, src authSource) {
	e := newAuthEnv(t)
	e.extra = func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/denied":
			http.Error(w, "no", http.StatusUnauthorized)
			return true
		case "/boom":
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return true
		}
		return false
	}
	var logs bytes.Buffer
	lg := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	prev := slog.Default()
	slog.SetDefault(lg)
	t.Cleanup(func() { slog.SetDefault(prev) })
	// One client for every URL: a source's Options do not depend on the URL.
	opts := src.apply(Options{Logger: lg, MaxRetries: 1}, &Target{CanonicalHost: "a.test"})
	c := e.client(t, opts)

	var errs []error
	for _, u := range []string{
		"https://a.test/ok",
		"https://a.test/denied",
		redirectTo("https://a.test", "https://c.test/blocked"),
		"https://a.test/boom",
	} {
		tg := &Target{CanonicalHost: "a.test", URL: u}
		src.apply(Options{}, tg) // the "target" source sets tg.Authorization; the Options are c's already
		_, err := c.Fetch(context.Background(), tg, &bufDst{})
		errs = append(errs, err)
		_, err = c.Conditional(context.Background(), tg, "", "", 1024)
		errs = append(errs, err)
	}
	failures := 0
	for _, err := range errs {
		if err != nil {
			failures++
			if strings.Contains(err.Error(), testAuthToken) {
				t.Errorf("error leaks the credential: %v", err)
			}
		}
	}
	if failures != 6 {
		t.Errorf("%d of 8 calls failed, want 6 (401, blocked redirect and transport error, each twice)", failures)
	}
	// The credential was in play: the success and the refusal carried it.
	for _, r := range e.requests() {
		if (r.path == "/ok" || r.path == "/denied") && r.auth != testAuth {
			t.Errorf("request %+v: Authorization=%q, want %q", r, r.auth, testAuth)
		}
	}
	if logs.Len() == 0 {
		t.Fatal("no log output captured")
	}
	if strings.Contains(logs.String(), testAuthToken) {
		t.Errorf("log output leaks the credential:\n%s", logs.String())
	}
}
