package handler

import (
	"context"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/cache"
	"github.com/linsomniac/apt-cacher-ultra/internal/config"
	"github.com/linsomniac/apt-cacher-ultra/internal/fetch"
	"github.com/linsomniac/apt-cacher-ultra/internal/hostsem"
	"github.com/linsomniac/apt-cacher-ultra/internal/proxy"
	"github.com/linsomniac/apt-cacher-ultra/internal/upstreamauth"
)

// The client check (client_auth.go): for a request in a client_auth scope
// the cache asks upstream, with one HEAD carrying the client's own
// Authorization, whether this client may have this URL, before anything is
// served. These tests drive the handler against a TLS upstream, because a
// header is only ever sent to https.

const (
	goodAuth = "Bearer good-token"
	badAuth  = "Bearer bad-token"
)

// seenReq is one request the test upstream received (inm: its
// If-None-Match).
type seenReq struct {
	method, path, auth, rng, inm string
	hasAuth                      bool
}

// authUpstream is a TLS upstream. A HEAD, or a GET with a Range header (the
// probe's fallback), is answered by probe; nil answers 200 to goodAuth and
// 401 with two WWW-Authenticate values otherwise. A GET without Range is a
// download and is served whatever it carries, unless download is set (in a
// client-only scope the request's own download carries the client's header;
// protectAll in client_auth_download_test.go makes upstream demand it).
type authUpstream struct {
	srv      *httptest.Server
	body     []byte
	probe    func(w http.ResponseWriter, r *http.Request)
	download func(w http.ResponseWriter, r *http.Request)

	mu   sync.Mutex
	seen []seenReq
}

func newAuthUpstream(t *testing.T) *authUpstream {
	t.Helper()
	up := &authUpstream{body: []byte("protected package bytes")}
	up.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vals := r.Header.Values("Authorization")
		s := seenReq{method: r.Method, path: r.URL.Path, rng: r.Header.Get("Range"), inm: r.Header.Get("If-None-Match"), hasAuth: len(vals) > 0}
		if len(vals) > 0 {
			s.auth = vals[0]
		}
		up.mu.Lock()
		up.seen = append(up.seen, s)
		probe, download := up.probe, up.download
		up.mu.Unlock()
		if r.Method == http.MethodHead || s.rng != "" {
			if probe != nil {
				probe(w, r)
				return
			}
			if s.auth == goodAuth {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Add("WWW-Authenticate", `Basic realm="a"`)
			w.Header().Add("WWW-Authenticate", `Bearer realm="b"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if download != nil {
			download(w, r)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(up.body)))
		_, _ = w.Write(up.body)
	}))
	t.Cleanup(up.srv.Close)
	return up
}

// port is the upstream's TCP port.
func (u *authUpstream) port(t *testing.T) int {
	t.Helper()
	return u.srv.Listener.Addr().(*net.TCPAddr).Port
}

func (u *authUpstream) setProbe(f func(w http.ResponseWriter, r *http.Request)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.probe = f
}

func (u *authUpstream) setDownload(f func(w http.ResponseWriter, r *http.Request)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.download = f
}

func (u *authUpstream) requests() []seenReq {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.seen)
}

// heads returns the HEADs upstream saw; downloads the GETs without Range.
func (u *authUpstream) heads() []seenReq {
	var out []seenReq
	for _, s := range u.requests() {
		if s.method == http.MethodHead {
			out = append(out, s)
		}
	}
	return out
}

func (u *authUpstream) downloads() []seenReq {
	var out []seenReq
	for _, s := range u.requests() {
		if s.method == http.MethodGet && s.rng == "" {
			out = append(out, s)
		}
	}
	return out
}

// req builds a proxy-form request for p at the upstream, with the client's
// Authorization values (none when auth is empty).
func (u *authUpstream) req(method, p string, auth ...string) *http.Request {
	r := httptest.NewRequest(method, u.srv.URL+p, nil)
	for _, a := range auth {
		r.Header.Add("Authorization", a)
	}
	return r
}

// clientRule is the default test rule: the whole test upstream, client_auth.
var clientRule = config.UpstreamAuthRule{Host: "127.0.0.1", PathPrefix: "/", ClientAuth: "upstream"}

type authHandlerOpts struct {
	rules        []config.UpstreamAuthRule // nil: clientRule; noSet: no set at all
	noSet        bool
	fetch        fetch.Options
	mirror       []config.MirrorRule
	serve        config.ServeConfig
	checkLimit   int // 0: 4
	hostLimit    int // 0: 4
	checkTimeout time.Duration
	logLevel     slog.Level
}

// newAuthHandler builds a handler the way newTestHandlerWithFetchOpts does,
// with a fetch client that trusts up's certificate, the rule set and the
// check's dependencies. Its own and the fetch client's log lines go to the
// returned buffer.
func newAuthHandler(t *testing.T, up *authUpstream, o authHandlerOpts) (*Handler, *strictLogBuf) {
	t.Helper()
	logs := &strictLogBuf{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: o.logLevel}))
	parser, err := proxy.New(nil, o.mirror)
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	c, err := cache.Open(context.Background(), t.TempDir(), silentLogger())
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	fo := o.fetch
	if fo.AllowedHostRegex == nil {
		fo.AllowedHostRegex = []string{`^127\.0\.0\.1$`}
	}
	if fo.ConnectTimeout == 0 {
		fo.ConnectTimeout = 2 * time.Second
	}
	if fo.TotalTimeout == 0 {
		fo.TotalTimeout = 5 * time.Second
	}
	fo.Logger = logger
	// The set is the fetch client's Authorizer, as in main.go: a rule with
	// credentials_file puts the cache's own credentials on its requests.
	var set *upstreamauth.Set
	if !o.noSet {
		rules := slices.Clone(o.rules)
		if rules == nil {
			rules = []config.UpstreamAuthRule{clientRule}
		}
		// A rule applies to one port (443 by default); the test upstream is
		// on httptest's random port, so a rule that names none gets up's.
		for i := range rules {
			if rules[i].Port == 0 {
				rules[i].Port = up.port(t)
			}
		}
		if set, err = upstreamauth.NewWithOptions(rules, upstreamauth.Options{Logger: logger}); err != nil {
			t.Fatalf("upstreamauth.New: %v", err)
		}
		fo.Authorizer = set
	}
	pool := x509.NewCertPool()
	pool.AddCert(up.srv.Certificate())
	restore := fetch.SetRootCAsForTest(pool)
	fc, err := fetch.New(fo)
	restore() // the seam is read at construction
	if err != nil {
		t.Fatalf("fetch.New: %v", err)
	}
	checkLimit, hostLimit, timeout := o.checkLimit, o.hostLimit, o.checkTimeout
	if checkLimit == 0 {
		checkLimit = 4
	}
	if hostLimit == 0 {
		hostLimit = 4
	}
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	h, err := New(Config{
		Parser:       parser,
		Cache:        c,
		Fetch:        fc,
		HostLimiter:  hostsem.New(hostLimit),
		Logger:       logger,
		Serve:        o.serve,
		UpstreamAuth: set,
		Prober:       fc,
		CheckLimiter: hostsem.New(checkLimit),
		CheckTimeout: timeout,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(h.Close)
	return h, logs
}

// lastAuthLine is the last "request" log line in logs.
func lastAuthLine(t *testing.T, logs *strictLogBuf) map[string]any {
	t.Helper()
	lines := logs.find("request")
	if len(lines) == 0 {
		t.Fatal("no request line logged")
	}
	return lines[len(lines)-1]
}

// TestClientCheck_NoRuleNoProbe is the zero-rule guarantee: without a set
// nothing changes — a miss then a hit is one GET and no HEAD, and a
// client's Authorization header is not forwarded.
func TestClientCheck_NoRuleNoProbe(t *testing.T) {
	up := newAuthUpstream(t)
	h, logs := newAuthHandler(t, up, authHandlerOpts{noSet: true})
	for i, want := range []string{cacheMiss, cacheHit} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, up.req(http.MethodGet, hitPath, goodAuth))
		if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != want {
			t.Fatalf("request %d: status=%d X-Cache=%q, want 200 %s", i, rec.Code, rec.Header().Get(hdrXCache), want)
		}
		if _, ok := lastAuthLine(t, logs)["auth_check"]; ok {
			t.Errorf("request %d: auth_check logged without a rule", i)
		}
	}
	reqs := up.requests()
	if len(reqs) != 1 || reqs[0].method != http.MethodGet {
		t.Fatalf("upstream saw %+v, want one GET", reqs)
	}
	if reqs[0].hasAuth {
		t.Errorf("the client's Authorization reached upstream: %q", reqs[0].auth)
	}
}

// TestClientCheck_OutOfScopeNoProbe: a request outside every rule's prefix
// is not checked.
func TestClientCheck_OutOfScopeNoProbe(t *testing.T) {
	up := newAuthUpstream(t)
	h, logs := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{
		{Host: "127.0.0.1", PathPrefix: "/private/", ClientAuth: "upstream"},
	}})
	for range 2 {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, up.req(http.MethodGet, "/public"+hitPath))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d, want 200", rec.Code)
		}
	}
	if n := len(up.heads()); n != 0 {
		t.Fatalf("upstream saw %d HEADs, want 0", n)
	}
	if _, ok := lastAuthLine(t, logs)["auth_check"]; ok {
		t.Error("auth_check logged out of scope")
	}
}

// TestClientCheck_NoneRuleNoProbe: a rule with client_auth = "none" is a
// scope without a client check.
func TestClientCheck_NoneRuleNoProbe(t *testing.T) {
	up := newAuthUpstream(t)
	h, _ := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{
		{Host: "127.0.0.1", PathPrefix: "/", ClientAuth: "none"},
	}})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, up.req(http.MethodGet, hitPath))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200", rec.Code)
	}
	if n := len(up.heads()); n != 0 {
		t.Fatalf("upstream saw %d HEADs, want 0", n)
	}
}

// status answers a probe with code.
func status(code int) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		if code >= 300 && code < 400 {
			w.Header().Set("Location", "https://elsewhere.example/x")
		}
		w.WriteHeader(code)
	}
}

// TestClientCheck_AnswerTable pins every row of the check's answer table,
// with and without a client header.
func TestClientCheck_AnswerTable(t *testing.T) {
	type row struct {
		name  string
		probe func(http.ResponseWriter, *http.Request) // nil: hold until the probe gives up
		// setup adjusts the handler options; after runs once the handler
		// exists (closing the upstream, say).
		setup    func(o *authHandlerOpts)
		after    func(up *authUpstream)
		canceled bool // the client's context is cancelled before the request

		wantStatus     int
		wantWWW        []string
		wantXUp        string
		wantRetryAfter string
		wantOutcome    string
		wantCheck      string
		wantUpStatus   float64 // the line's upstream_status; -1: absent
		wantDownload   bool
	}
	rangeFallback := func(code int) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.WriteHeader(code)
		}
	}
	twoChallenges := func(code int) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Add("WWW-Authenticate", `Basic realm="a"`)
			w.Header().Add("WWW-Authenticate", `Bearer realm="b"`)
			w.WriteHeader(code)
		}
	}
	// movedThen answers the URL asked about with a redirect to another path
	// of the same origin, and that path with final.
	movedThen := func(final func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, "/moved/") {
				http.Redirect(w, r, "/moved/target", http.StatusFound)
				return
			}
			final(w, r)
		}
	}
	allowed := func(name string, probe func(http.ResponseWriter, *http.Request)) row {
		// The request goes on as a miss: its own download's status.
		return row{name: name, probe: probe, wantStatus: http.StatusOK, wantXUp: "200", wantOutcome: "miss",
			wantCheck: "allowed", wantUpStatus: 200, wantDownload: true}
	}
	rows := []row{
		allowed("200", status(http.StatusOK)),
		allowed("204", status(http.StatusNoContent)),
		allowed("304", status(http.StatusNotModified)),
		// A redirect to another origin is the answer (never followed); one
		// that stays on the origin is followed and its target answers.
		allowed("302 to another origin", status(http.StatusFound)),
		allowed("302 on the same origin, then 200", movedThen(status(http.StatusOK))),
		{name: "302 on the same origin, then 401", probe: movedThen(twoChallenges(http.StatusUnauthorized)), wantStatus: 401,
			wantWWW: []string{`Basic realm="a"`, `Bearer realm="b"`}, wantXUp: "401",
			wantOutcome: "auth_denied", wantCheck: "denied", wantUpStatus: 401},
		{name: "302 on the same origin, then 404", probe: movedThen(status(http.StatusNotFound)), wantStatus: 404,
			wantXUp: "404", wantOutcome: "upstream_status", wantCheck: "denied", wantUpStatus: 404},
		{name: "302 without a Location", probe: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusFound) },
			wantStatus: 502, wantRetryAfter: "60", wantOutcome: "auth_check_failed", wantCheck: "failed"},
		{name: "302 to another port of the same host", probe: func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://127.0.0.1:1/x", http.StatusFound)
		}, wantStatus: 502, wantRetryAfter: "60", wantOutcome: "auth_check_failed", wantCheck: "failed"},
		{name: "300", probe: status(http.StatusMultipleChoices),
			wantStatus: 502, wantRetryAfter: "60", wantOutcome: "auth_check_failed", wantCheck: "failed"},
		{name: "redirect loop on the same origin", probe: func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/moved/again", http.StatusFound)
		}, wantStatus: 502, wantRetryAfter: "60", wantOutcome: "auth_check_failed", wantCheck: "failed"},
		allowed("416 after range fallback", rangeFallback(http.StatusRequestedRangeNotSatisfiable)),
		allowed("206 after range fallback", rangeFallback(http.StatusPartialContent)),
		{name: "401", probe: twoChallenges(http.StatusUnauthorized), wantStatus: 401,
			wantWWW: []string{`Basic realm="a"`, `Bearer realm="b"`}, wantXUp: "401",
			wantOutcome: "auth_denied", wantCheck: "denied", wantUpStatus: 401},
		{name: "403", probe: twoChallenges(http.StatusForbidden), wantStatus: 403,
			wantWWW: []string{`Basic realm="a"`, `Bearer realm="b"`}, wantXUp: "403",
			wantOutcome: "auth_denied", wantCheck: "denied", wantUpStatus: 403},
		{name: "401 after range fallback", probe: rangeFallback(http.StatusUnauthorized), wantStatus: 401,
			wantXUp: "401", wantOutcome: "auth_denied", wantCheck: "denied", wantUpStatus: 401},
		{name: "404", probe: twoChallenges(http.StatusNotFound), wantStatus: 404, wantXUp: "404",
			wantOutcome: "upstream_status", wantCheck: "denied", wantUpStatus: 404},
		{name: "416 to a HEAD", probe: status(http.StatusRequestedRangeNotSatisfiable), wantStatus: 416,
			wantXUp: "416", wantOutcome: "upstream_status", wantCheck: "denied", wantUpStatus: 416},
		{name: "500", probe: status(http.StatusInternalServerError), wantStatus: 502, wantXUp: "500",
			wantRetryAfter: "60", wantOutcome: "auth_check_failed", wantCheck: "failed", wantUpStatus: 500},
		{name: "503", probe: status(http.StatusServiceUnavailable), wantStatus: 502, wantXUp: "503",
			wantRetryAfter: "60", wantOutcome: "auth_check_failed", wantCheck: "failed", wantUpStatus: 503},
		{name: "transport error", probe: status(http.StatusOK), after: func(up *authUpstream) { up.srv.Close() },
			wantStatus: 502, wantRetryAfter: "60", wantOutcome: "auth_check_failed", wantCheck: "failed"},
		{name: "deadline", setup: func(o *authHandlerOpts) { o.checkTimeout = 200 * time.Millisecond },
			wantStatus: 502, wantRetryAfter: "60", wantOutcome: "auth_check_failed", wantCheck: "failed"},
		{name: "proxy 407", probe: status(http.StatusOK), setup: func(o *authHandlerOpts) {
			px := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Proxy-Authenticate", `Basic realm="proxy"`)
				w.WriteHeader(http.StatusProxyAuthRequired)
			}))
			t.Cleanup(px.Close)
			o.fetch.Proxy = px.URL
		}, wantStatus: 502, wantRetryAfter: "60", wantOutcome: "auth_check_failed", wantCheck: "failed"},
		{name: "target denied", probe: status(http.StatusOK), setup: func(o *authHandlerOpts) {
			o.fetch.DenyTargetRanges = []string{"127.0.0.0/8"}
		}, wantStatus: 403, wantOutcome: "forbidden", wantCheck: "failed"},
		{name: "client canceled", probe: status(http.StatusOK), canceled: true,
			wantOutcome: "client_canceled", wantCheck: "failed"},
	}
	for _, tc := range rows {
		for _, auth := range []string{"", "Bearer abc"} {
			t.Run(fmt.Sprintf("%s/auth=%q", tc.name, auth), func(t *testing.T) {
				up := newAuthUpstream(t)
				probe := tc.probe
				if probe == nil {
					probe = func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
				}
				up.setProbe(probe)
				var o authHandlerOpts
				if tc.setup != nil {
					tc.setup(&o)
				}
				h, logs := newAuthHandler(t, up, o)
				if tc.after != nil {
					tc.after(up)
				}
				var hdrs []string
				if auth != "" {
					hdrs = []string{auth}
				}
				r := up.req(http.MethodGet, hitPath, hdrs...)
				if tc.canceled {
					ctx, cancel := context.WithCancel(r.Context())
					cancel()
					r = r.WithContext(ctx)
				}
				labels := fmt.Sprintf(`{result=%q,host="127.0.0.1"}`, tc.wantCheck)
				countBefore := metricValue(t, "acu_upstream_auth_check_total"+labels)
				durBefore := metricValue(t, "acu_upstream_auth_check_duration_seconds_count"+labels)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, r)

				if d := metricValue(t, "acu_upstream_auth_check_total"+labels) - countBefore; d != 1 {
					t.Errorf("acu_upstream_auth_check_total%s grew by %v, want 1", labels, d)
				}
				if d := metricValue(t, "acu_upstream_auth_check_duration_seconds_count"+labels) - durBefore; d != 1 {
					t.Errorf("acu_upstream_auth_check_duration_seconds%s observed %v times, want 1", labels, d)
				}
				if tc.wantStatus != 0 && rec.Code != tc.wantStatus {
					t.Fatalf("status=%d, want %d (body %q)", rec.Code, tc.wantStatus, rec.Body.String())
				}
				if got := rec.Header().Values("WWW-Authenticate"); !slices.Equal(got, tc.wantWWW) {
					t.Errorf("WWW-Authenticate=%q, want %q", got, tc.wantWWW)
				}
				if got := rec.Header().Get(hdrXUpstreamStat); got != tc.wantXUp {
					t.Errorf("X-Upstream-Status=%q, want %q", got, tc.wantXUp)
				}
				if got := rec.Header().Get("Retry-After"); tc.wantRetryAfter != "" && got != tc.wantRetryAfter {
					t.Errorf("Retry-After=%q, want %q", got, tc.wantRetryAfter)
				}
				line := lastAuthLine(t, logs)
				if line["outcome"] != tc.wantOutcome || line["auth_check"] != tc.wantCheck {
					t.Errorf("outcome=%v auth_check=%v, want %s %s", line["outcome"], line["auth_check"], tc.wantOutcome, tc.wantCheck)
				}
				if got, ok := line["upstream_status"]; !ok || got != tc.wantUpStatus {
					t.Errorf("upstream_status=%v (present %v), want %v", got, ok, tc.wantUpStatus)
				}
				if n := len(up.downloads()); (n == 1) != tc.wantDownload || n > 1 {
					t.Errorf("upstream saw %d downloads, want download=%v", n, tc.wantDownload)
				}
				// The probe carried exactly the client's header, or none.
				for _, s := range up.requests() {
					if s.method == http.MethodGet && s.rng == "" {
						continue
					}
					if s.hasAuth != (auth != "") || s.auth != auth {
						t.Errorf("probe %s saw Authorization %q (present %v), want %q", s.method, s.auth, s.hasAuth, auth)
					}
				}
			})
		}
	}
}

// TestClientCheck_HitIsCheckedToo: a cached file is served only to a
// client upstream accepts.
func TestClientCheck_HitIsCheckedToo(t *testing.T) {
	up := newAuthUpstream(t)
	h, _ := newAuthHandler(t, up, authHandlerOpts{})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, up.req(http.MethodGet, hitPath, goodAuth))
	if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != cacheMiss {
		t.Fatalf("A's miss: status=%d X-Cache=%q", rec.Code, rec.Header().Get(hdrXCache))
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, up.req(http.MethodGet, hitPath, badAuth))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("B: status=%d, want 401", rec.Code)
	}
	if strings.Contains(rec.Body.String(), string(up.body)) {
		t.Fatal("B got the cached bytes")
	}
	heads := up.heads()
	if len(heads) != 2 || heads[1].auth != badAuth {
		t.Fatalf("HEADs=%+v, want A's then B's", heads)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, up.req(http.MethodGet, hitPath, goodAuth))
	if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != cacheHit || rec.Body.String() != string(up.body) {
		t.Fatalf("A again: status=%d X-Cache=%q body=%q", rec.Code, rec.Header().Get(hdrXCache), rec.Body.String())
	}
	if n := len(up.heads()); n != 3 {
		t.Errorf("HEADs=%d, want 3", n)
	}
	if n := len(up.downloads()); n != 1 {
		t.Errorf("downloads=%d, want 1", n)
	}
}

// TestClientCheck_NotStale: a check that cannot be made never serves the
// cached copy, even with serve_stale_when_upstream_down on.
func TestClientCheck_NotStale(t *testing.T) {
	up := newAuthUpstream(t)
	h, logs := newAuthHandler(t, up, authHandlerOpts{serve: config.ServeConfig{ServeStaleWhenUpstreamDown: true}})
	const p = "/ubuntu/dists/noble/main/binary-amd64/Packages"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, up.req(http.MethodGet, p, goodAuth))
	if rec.Code != http.StatusOK {
		t.Fatalf("prime: status=%d", rec.Code)
	}
	up.srv.Close()

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, up.req(http.MethodGet, p, goodAuth))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d, want 502", rec.Code)
	}
	if rec.Header().Get(hdrXCache) != "" || strings.Contains(rec.Body.String(), string(up.body)) {
		t.Fatalf("served the cached copy: X-Cache=%q body=%q", rec.Header().Get(hdrXCache), rec.Body.String())
	}
	if got := rec.Header().Get("Retry-After"); got != "30" {
		t.Errorf("Retry-After=%q, want 30 (metadata)", got)
	}
	if line := lastAuthLine(t, logs); line["outcome"] != "auth_check_failed" {
		t.Errorf("outcome=%v, want auth_check_failed", line["outcome"])
	}
}

// TestClientCheck_HeaderByteForByte (Review Focus 1): the probe carries the
// client's header exactly as it came.
func TestClientCheck_HeaderByteForByte(t *testing.T) {
	for _, auth := range []string{"Bearer abc.def", "Basic  dXNlcjpwYXNz", "basic dXNlcjpwYXNz"} {
		up := newAuthUpstream(t)
		up.setProbe(status(http.StatusOK))
		h, _ := newAuthHandler(t, up, authHandlerOpts{})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, up.req(http.MethodHead, hitPath, auth))
		heads := up.heads()
		if len(heads) == 0 || heads[0].auth != auth {
			t.Errorf("%q: upstream's HEADs %+v", auth, heads)
		}
	}
}

// TestClientCheck_BadHeaders: two Authorization headers, or one longer
// than 8192 bytes, are refused before any upstream request.
func TestClientCheck_BadHeaders(t *testing.T) {
	for name, hdrs := range map[string][]string{
		"two":  {goodAuth, badAuth},
		"long": {"Bearer " + strings.Repeat("x", 9000)},
	} {
		up := newAuthUpstream(t)
		h, logs := newAuthHandler(t, up, authHandlerOpts{})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, up.req(http.MethodGet, hitPath, hdrs...))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status=%d, want 400", name, rec.Code)
		}
		if line := lastAuthLine(t, logs); line["outcome"] != "bad_request" {
			t.Errorf("%s: outcome=%v, want bad_request", name, line["outcome"])
		}
		if n := len(up.requests()); n != 0 {
			t.Errorf("%s: upstream saw %d requests, want 0", name, n)
		}
	}
	// 8192 bytes exactly is allowed.
	up := newAuthUpstream(t)
	up.setProbe(status(http.StatusOK))
	h, _ := newAuthHandler(t, up, authHandlerOpts{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, up.req(http.MethodGet, hitPath, "Bearer "+strings.Repeat("x", 8192-len("Bearer "))))
	if rec.Code != http.StatusOK {
		t.Errorf("8192 bytes: status=%d, want 200", rec.Code)
	}
}

// TestClientCheck_ClientLeaves (Review Focus 3): a client that leaves
// while upstream holds its check ends the request at once, and its check
// slot is free for the next request.
func TestClientCheck_ClientLeaves(t *testing.T) {
	up := newAuthUpstream(t)
	arrived := make(chan struct{}, 1)
	var n atomic.Int32
	up.setProbe(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			arrived <- struct{}{}
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	})
	h, logs := newAuthHandler(t, up, authHandlerOpts{checkLimit: 1})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(httptest.NewRecorder(), up.req(http.MethodGet, hitPath, goodAuth).WithContext(ctx))
	}()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("the check never reached upstream")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the handler did not return within 1 s of the client leaving")
	}
	if line := lastAuthLine(t, logs); line["outcome"] != "client_canceled" || line["auth_check"] != "failed" {
		t.Fatalf("line: outcome=%v auth_check=%v, want client_canceled failed", line["outcome"], line["auth_check"])
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, up.req(http.MethodGet, hitPath, badAuth).WithContext(ctx2))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("next request: status=%d, want 401 (a check slot at once)", rec.Code)
	}
}

// TestClientCheck_SlotWaitHasTheBudget (final review F2): one budget,
// CheckTimeout, covers the wait for a check slot and the probe. With the
// host's only check slot held (as by a check hung on upstream), a request
// is answered 502 auth_check_failed, with Retry-After, once its budget runs
// out, without an upstream request of its own; its line says the budget ran
// out while waiting. A request whose own context ends first is still
// client_canceled.
func TestClientCheck_SlotWaitHasTheBudget(t *testing.T) {
	const budget = 300 * time.Millisecond
	up := newAuthUpstream(t)
	h, logs := newAuthHandler(t, up, authHandlerOpts{checkLimit: 1, checkTimeout: budget})
	release, err := h.checkLimiter.Acquire(context.Background(), "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	free := func() { once.Do(release) }
	t.Cleanup(free)

	start := time.Now()
	recc := make(chan *httptest.ResponseRecorder, 1)
	go func() { recc <- authDo(h, up.req(http.MethodGet, hitPath, goodAuth)) }()
	var rec *httptest.ResponseRecorder
	select {
	case rec = <-recc:
	case <-time.After(budget + 5*time.Second):
		free() // let the request go, so the test can end
		<-recc
		t.Fatalf("no answer %v after the request: the wait for a check slot is not bounded by CheckTimeout (%v)", time.Since(start), budget)
	}
	if took := time.Since(start); took < budget {
		t.Errorf("answered after %v, before the budget (%v) ran out", took, budget)
	}
	if rec.Code != http.StatusBadGateway || rec.Header().Get("Retry-After") == "" {
		t.Errorf("status=%d Retry-After=%q, want 502 with Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}
	line := lastAuthLine(t, logs)
	if line["outcome"] != "auth_check_failed" || line["auth_check"] != "failed" || line["auth_check_slot_timeout"] != true {
		t.Errorf("line: outcome=%v auth_check=%v auth_check_slot_timeout=%v, want auth_check_failed failed true",
			line["outcome"], line["auth_check"], line["auth_check_slot_timeout"])
	}
	if got := up.requests(); len(got) != 0 {
		t.Errorf("upstream saw %+v, want no request", got)
	}

	// The client's own context ends first: today's client_canceled.
	ctx, cancel := context.WithTimeout(context.Background(), budget/3)
	defer cancel()
	rec = authDo(h, up.req(http.MethodGet, hitPath, goodAuth).WithContext(ctx))
	line = lastAuthLine(t, logs)
	if line["outcome"] != "client_canceled" || line["auth_check"] != "failed" {
		t.Errorf("client left: line outcome=%v auth_check=%v, want client_canceled failed", line["outcome"], line["auth_check"])
	}
	if _, ok := line["auth_check_slot_timeout"]; ok {
		t.Errorf("client left: auth_check_slot_timeout logged")
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("client left: status=%d, want 503", rec.Code)
	}

	// With the slot free again the check is made as usual.
	free()
	if rec := authDo(h, up.req(http.MethodGet, hitPath, goodAuth)); rec.Code != http.StatusOK {
		t.Errorf("slot free: status=%d, want 200", rec.Code)
	}
	if _, ok := lastAuthLine(t, logs)["auth_check_slot_timeout"]; ok {
		t.Errorf("slot free: auth_check_slot_timeout logged")
	}

	// The budget running out in the probe, not in the wait: a failed check
	// without the field.
	up.setProbe(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	rec = authDo(h, up.req(http.MethodGet, hitPath, goodAuth))
	line = lastAuthLine(t, logs)
	if rec.Code != http.StatusBadGateway || line["outcome"] != "auth_check_failed" {
		t.Errorf("hung probe: status=%d outcome=%v, want 502 auth_check_failed", rec.Code, line["outcome"])
	}
	if _, ok := line["auth_check_slot_timeout"]; ok {
		t.Errorf("hung probe: auth_check_slot_timeout logged")
	}
}

// TestClientCheck_OwnLimiter: the check has its own per-host limit, so a
// download holding the host's only slot does not stall another file's
// check.
func TestClientCheck_OwnLimiter(t *testing.T) {
	up := newAuthUpstream(t)
	up.setProbe(status(http.StatusOK))
	inDownload := make(chan struct{}, 1)
	release := make(chan struct{})
	up.setDownload(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "one_1_amd64.deb") {
			inDownload <- struct{}{}
			<-release
		}
		w.Header().Set("Content-Length", "1")
		_, _ = w.Write([]byte("x"))
	})
	h, _ := newAuthHandler(t, up, authHandlerOpts{hostLimit: 1, checkLimit: 1})

	var wg sync.WaitGroup
	defer wg.Wait()
	defer close(release)
	wg.Go(func() {
		h.ServeHTTP(httptest.NewRecorder(), up.req(http.MethodGet, "/pool/main/o/one/one_1_amd64.deb", goodAuth))
	})
	select {
	case <-inDownload:
	case <-time.After(5 * time.Second):
		t.Fatal("the first download never started")
	}
	wg.Go(func() {
		h.ServeHTTP(httptest.NewRecorder(), up.req(http.MethodGet, "/pool/main/t/two/two_1_amd64.deb", goodAuth))
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		var seen bool
		for _, s := range up.heads() {
			if strings.HasSuffix(s.path, "two_1_amd64.deb") {
				seen = true
			}
		}
		if seen {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the second file's check did not run while the host slot was held")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestClientCheck_MirrorMode: a [[mirror]] request is checked too, and its
// canonical host is its upstream URL's host, so the header is sent.
func TestClientCheck_MirrorMode(t *testing.T) {
	up := newAuthUpstream(t)
	h, logs := newAuthHandler(t, up, authHandlerOpts{mirror: []config.MirrorRule{
		{Prefix: "/m", Upstream: up.srv.URL + "/base"},
	}})
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/m"+hitPath, nil)
	r.Header.Set("Authorization", goodAuth)
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200", rec.Code)
	}
	heads := up.heads()
	if len(heads) != 1 || heads[0].auth != goodAuth || heads[0].path != "/base"+hitPath {
		t.Fatalf("HEADs=%+v, want one at /base%s with the client's header", heads, hitPath)
	}
	if line := lastAuthLine(t, logs); line["auth_check"] != "allowed" {
		t.Errorf("auth_check=%v, want allowed", line["auth_check"])
	}

	rec = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodGet, "/m"+hitPath, nil)
	r.Header.Set("Authorization", badAuth)
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("refused client: status=%d, want 401", rec.Code)
	}
}

// TestClientCheck_HEADRequest: a client's HEAD for an in-scope hit is
// checked and answered without a body.
func TestClientCheck_HEADRequest(t *testing.T) {
	up := newAuthUpstream(t)
	h, _ := newAuthHandler(t, up, authHandlerOpts{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, up.req(http.MethodGet, hitPath, goodAuth))
	if rec.Code != http.StatusOK {
		t.Fatalf("prime: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, up.req(http.MethodHead, hitPath, goodAuth))
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Header().Get(hdrXCache) != cacheHit {
		t.Fatalf("HEAD: status=%d body=%d X-Cache=%q", rec.Code, rec.Body.Len(), rec.Header().Get(hdrXCache))
	}
	if n := len(up.heads()); n != 2 {
		t.Errorf("HEADs=%d, want 2 (the hit was checked)", n)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, up.req(http.MethodHead, hitPath))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("HEAD without credentials: status=%d, want 401", rec.Code)
	}
}

// TestClientCheck_NeverLogged: the credential appears in no log line, at
// debug level, after allowed, denied and failed checks.
func TestClientCheck_NeverLogged(t *testing.T) {
	const secret = "s3cr3t-T0KEN-never-logged"
	up := newAuthUpstream(t)
	var n atomic.Int32
	up.setProbe(func(w http.ResponseWriter, _ *http.Request) {
		switch n.Add(1) {
		case 1:
			w.WriteHeader(http.StatusOK)
		case 2:
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	h, logs := newAuthHandler(t, up, authHandlerOpts{logLevel: slog.LevelDebug})
	want := []string{"allowed", "denied", "failed"}
	for i := range 3 {
		h.ServeHTTP(httptest.NewRecorder(), up.req(http.MethodGet, hitPath, "Bearer "+secret))
		if got := lastAuthLine(t, logs)["auth_check"]; got != want[i] {
			t.Fatalf("request %d: auth_check=%v, want %s", i, got, want[i])
		}
	}
	logs.mu.Lock()
	text := logs.buf.String()
	logs.mu.Unlock()
	if text == "" {
		t.Fatal("nothing was logged")
	}
	if strings.Contains(text, secret) {
		t.Fatal("the credential was logged")
	}
}

// TestClientCheck_DotSegmentsDoNotDodge: the request parser keeps dot
// segments, so /public/../private/x.deb is its own cache key, outside a
// /private/ rule. It must never get /private/x.deb's cached bytes.
//
// Fix round 1 (ruling R1) changed what happens on purpose: the host has a
// rule, so a dot-dot path is now refused 400 bad_request before the check
// and any cache lookup, with no upstream request at all (it used to be a
// miss downloaded with the literal path and upstream's 401 passed on). The
// intent is unchanged: the cached file is not served to that request.
func TestClientCheck_DotSegmentsDoNotDodge(t *testing.T) {
	up := newAuthUpstream(t)
	h, logs := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{
		{Host: "127.0.0.1", PathPrefix: "/private/", ClientAuth: "upstream"},
	}})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, up.req(http.MethodGet, "/private/x.deb", goodAuth))
	if rec.Code != http.StatusOK {
		t.Fatalf("accepted client: status=%d", rec.Code)
	}
	// From now on upstream behaves like a real server: it resolves dot
	// segments and wants the header for anything under /private/, on every
	// method.
	up.setDownload(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(path.Clean(r.URL.Path), "/private/") && r.Header.Get("Authorization") != goodAuth {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("public bytes"))
	})
	headsBefore, downloadsBefore := len(up.heads()), len(up.downloads())
	for _, p := range []string{"/public/../private/x.deb", "/public/%2e%2e/private/x.deb"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, up.req(http.MethodGet, p))
		// What happens: the host has a rule, so the dot-dot path is
		// refused before anything else (R1).
		line := lastAuthLine(t, logs)
		if rec.Code != http.StatusBadRequest || line["outcome"] != "bad_request" || line["path"] != "/public/../private/x.deb" {
			t.Errorf("%s: status=%d outcome=%v path=%v, want 400 bad_request for the literal path",
				p, rec.Code, line["outcome"], line["path"])
		}
		if _, ok := line["auth_check"]; ok {
			t.Errorf("%s: auth_check=%v, want no check", p, line["auth_check"])
		}
		if strings.Contains(rec.Body.String(), string(up.body)) {
			t.Fatalf("%s: served /private/x.deb's cached bytes (status %d)", p, rec.Code)
		}
		if rec.Code == http.StatusOK {
			t.Fatalf("%s: unauthenticated success for a protected file", p)
		}
		if rec.Header().Get(hdrXCache) == cacheHit {
			t.Fatalf("%s: answered from the cache", p)
		}
	}
	// Refused locally: no check and no download reached upstream.
	if n := len(up.heads()); n != headsBefore {
		t.Errorf("HEADs %d -> %d, want none for a refused path", headsBefore, n)
	}
	if n := len(up.downloads()); n != downloadsBefore {
		t.Errorf("downloads %d -> %d, want none for a refused path", downloadsBefore, n)
	}
	// The accepted client still gets the cached file.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, up.req(http.MethodGet, "/private/x.deb", goodAuth))
	if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != cacheHit {
		t.Errorf("accepted client again: status=%d X-Cache=%q, want a 200 hit", rec.Code, rec.Header().Get(hdrXCache))
	}
}

// TestNew_ClientAuthNeedsProber: a set with a client_auth rule needs a
// Prober, a CheckLimiter and a positive CheckTimeout.
func TestNew_ClientAuthNeedsProber(t *testing.T) {
	c, err := cache.Open(context.Background(), t.TempDir(), silentLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	parser, _ := proxy.New(nil, nil)
	fc, _ := fetch.New(fetch.Options{AllowedHostRegex: []string{`.`}, Logger: silentLogger()})
	set, err := upstreamauth.New([]config.UpstreamAuthRule{clientRule})
	if err != nil {
		t.Fatal(err)
	}
	noneSet, err := upstreamauth.New([]config.UpstreamAuthRule{{Host: "127.0.0.1", PathPrefix: "/", ClientAuth: "none"}})
	if err != nil {
		t.Fatal(err)
	}
	base := func() Config {
		return Config{Parser: parser, Cache: c, Fetch: fc, HostLimiter: hostsem.New(4), Logger: silentLogger(),
			UpstreamAuth: set, Prober: fc, CheckLimiter: hostsem.New(4), CheckTimeout: time.Second}
	}
	for name, mut := range map[string]func(*Config){
		"no prober":    func(c *Config) { c.Prober = nil },
		"no limiter":   func(c *Config) { c.CheckLimiter = nil },
		"no timeout":   func(c *Config) { c.CheckTimeout = 0 },
		"neg. timeout": func(c *Config) { c.CheckTimeout = -time.Second },
	} {
		cfg := base()
		mut(&cfg)
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: New accepted it", name)
		}
	}
	h, err := New(base())
	if err != nil {
		t.Fatalf("complete config: %v", err)
	}
	h.Close()
	// Without a client_auth rule none of them is needed.
	for _, s := range []*upstreamauth.Set{nil, noneSet} {
		h, err := New(Config{Parser: parser, Cache: c, Fetch: fc, HostLimiter: hostsem.New(4), Logger: silentLogger(), UpstreamAuth: s})
		if err != nil {
			t.Fatalf("no client_auth rule: %v", err)
		}
		h.Close()
	}
}
