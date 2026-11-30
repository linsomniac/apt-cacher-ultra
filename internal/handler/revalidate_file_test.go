package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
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
	"github.com/linsomniac/apt-cacher-ultra/internal/simtest"
)

// A cached file that is neither apt metadata nor a file whose name fixes
// its bytes is checked with upstream before it is served (revalidate_file.go).
// The report behind it: Ubuntu publishes the release upgrader under
// dists/<suite>-updates/main/dist-upgrader-all/current/, and "current"
// moves to a new directory at each upgrader update; a cache that had
// served one release upgrade kept serving that upgrader. These tests drive
// the real handler against a real upstream server.

const (
	// upgraderTarball and upgraderSignature are the release upgrader's
	// other two files; announcementPath (query_string_test.go) is the third.
	upgraderTarball   = "/ubuntu/dists/resolute-updates/main/dist-upgrader-all/current/resolute.tar.gz"
	upgraderSignature = upgraderTarball + ".gpg"
	// metaReleasePath is the file that tells a client a new release exists
	// (https://changelogs.ubuntu.com/meta-release-lts).
	metaReleasePath = "/meta-release-lts"
)

// upstreamAsk is one request a changingUpstream received.
type upstreamAsk struct {
	method          string
	path            string
	ifNoneMatch     string
	ifModifiedSince string
	rng             string
	status          int // what it answered
}

// changingUpstream is a file server whose one body the test replaces. It
// answers conditional requests as a file server does, from the validators
// it is configured to send, and records what it was asked.
type changingUpstream struct {
	mu       sync.Mutex
	body     []byte
	etag     string    // "" sends no ETag
	modified time.Time // zero sends no Last-Modified
	fail     int       // non-zero: answer every request with this status
	asks     []upstreamAsk
}

// statusRecorder notes the status a handler answered with.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(p)
}

func (u *changingUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	defer u.mu.Unlock()
	sw := &statusRecorder{ResponseWriter: w}
	defer func() {
		u.asks = append(u.asks, upstreamAsk{
			method:          r.Method,
			path:            r.URL.Path,
			ifNoneMatch:     r.Header.Get("If-None-Match"),
			ifModifiedSince: r.Header.Get("If-Modified-Since"),
			rng:             r.Header.Get("Range"),
			status:          sw.status,
		})
	}()
	if u.fail != 0 {
		http.Error(sw, "upstream says no", u.fail)
		return
	}
	if u.etag != "" {
		sw.Header().Set("ETag", u.etag)
	}
	http.ServeContent(sw, r, "", u.modified, bytes.NewReader(u.body))
}

// publish replaces the file, as an upstream update does.
func (u *changingUpstream) publish(body []byte, etag string, modified time.Time) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.body, u.etag, u.modified = body, etag, modified
}

// failWith makes every later request answer status (0: serve the file again).
func (u *changingUpstream) failWith(status int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.fail = status
}

// asked returns the requests received so far.
func (u *changingUpstream) asked() []upstreamAsk {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]upstreamAsk(nil), u.asks...)
}

// newChangingUpstream starts an upstream that serves body with an ETag and
// a Last-Modified date.
func newChangingUpstream(t *testing.T, body []byte) (*changingUpstream, *httptest.Server) {
	t.Helper()
	u := &changingUpstream{body: body, etag: `"v1"`, modified: time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)}
	srv := httptest.NewServer(u)
	t.Cleanup(srv.Close)
	return u, srv
}

// get sends one proxy-mode GET through h and returns its response.
func get(t *testing.T, h *Handler, srvURL, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, proxyReq("GET", srvURL, path))
	return rec
}

// revalOpts shapes newRevalHandler's handler.
type revalOpts struct {
	// stale is serve.serve_stale_when_upstream_down (production's default
	// is true; a zero handler Config has it off).
	stale bool
	// logs, when set, receives the handler's log as JSON lines.
	logs *bytes.Buffer
	// wrap, when set, replaces the real fetch client with what it returns.
	wrap func(Fetcher) Fetcher
}

// newRevalHandler wires a handler with a real cache and a real fetch
// client that may reach the httptest upstream.
func newRevalHandler(t *testing.T, o revalOpts) *Handler {
	t.Helper()
	parser, err := proxy.New(nil, nil)
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	c, err := cache.Open(context.Background(), t.TempDir(), silentLogger())
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	fc, err := fetch.New(fetch.Options{
		ConnectTimeout:   2 * time.Second,
		TotalTimeout:     5 * time.Second,
		MaxRetries:       1,
		AllowedHostRegex: []string{`^127\.0\.0\.1$`},
		Logger:           silentLogger(),
	})
	if err != nil {
		t.Fatalf("fetch.New: %v", err)
	}
	var f Fetcher = fc
	if o.wrap != nil {
		f = o.wrap(fc)
	}
	logger := silentLogger()
	if o.logs != nil {
		logger = slog.New(slog.NewJSONHandler(o.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	h, err := New(Config{
		Parser:      parser,
		Cache:       c,
		Fetch:       f,
		HostLimiter: hostsem.New(4),
		Logger:      logger,
		Serve:       config.ServeConfig{ServeStaleWhenUpstreamDown: o.stale},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(h.Close)
	return h
}

// lastRequestLine returns the fields of the newest "request" line in logs.
func lastRequestLine(t *testing.T, logs *bytes.Buffer) map[string]any {
	t.Helper()
	var last map[string]any
	for _, line := range strings.Split(logs.String(), "\n") {
		if !strings.Contains(line, `"msg":"request"`) {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("request line %q: %v", line, err)
		}
		last = m
	}
	if last == nil {
		t.Fatalf("no request line in:\n%s", logs.String())
	}
	return last
}

// wantAsks compares what upstream was asked with want, field by field.
func wantAsks(t *testing.T, got []upstreamAsk, want ...upstreamAsk) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("upstream was asked %d times (%+v), want %d", len(got), got, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("upstream request %d = %+v, want %+v", i+1, got[i], want[i])
		}
	}
}

// v1Date is the Last-Modified newChangingUpstream's first body carries.
const v1Date = "Sun, 01 Nov 2026 08:00:00 GMT"

// TestServeHTTP_UpgraderFileFollowsUpstream is the report: the release
// upgrader's tarball is cached, Ubuntu replaces it, and the next client
// must get the new one. The request that finds the change is the one
// download of the new file: upstream is asked with the cached copy's
// validators and answers with the new body.
func TestServeHTTP_UpgraderFileFollowsUpstream(t *testing.T) {
	oldTar, newTar := []byte("upgrader of October"), []byte("upgrader of November, longer")
	up, srv := newChangingUpstream(t, oldTar)
	h := newTestHandler(t, nil, nil)

	if rec := get(t, h, srv.URL, upgraderTarball); rec.Code != http.StatusOK || rec.Body.String() != string(oldTar) {
		t.Fatalf("first request: status %d body %q, want 200 and the October upgrader", rec.Code, rec.Body.String())
	}

	up.publish(newTar, `"v2"`, time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC))

	rec := get(t, h, srv.URL, upgraderTarball)
	if rec.Code != http.StatusOK {
		t.Fatalf("after the upstream update: status %d body %q, want 200", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != string(newTar) {
		t.Errorf("after the upstream update: body %q, want the November upgrader %q", rec.Body.String(), newTar)
	}
	if got := rec.Header().Get("X-Cache"); got != "MISS" {
		t.Errorf("after the upstream update: X-Cache = %q, want MISS (the new file was downloaded)", got)
	}
	if got := rec.Header().Get("Last-Modified"); got != "Sat, 28 Nov 2026 08:00:00 GMT" {
		t.Errorf("after the upstream update: Last-Modified = %q, want the new file's", got)
	}

	// The new copy is what the cache now holds and checks.
	rec = get(t, h, srv.URL, upgraderTarball)
	if rec.Body.String() != string(newTar) || rec.Header().Get("X-Cache") != "HIT" {
		t.Errorf("third request: body %q X-Cache %q, want the November upgrader from the cache", rec.Body.String(), rec.Header().Get("X-Cache"))
	}
	wantAsks(t, up.asked(),
		upstreamAsk{method: "GET", path: upgraderTarball, status: 200},
		upstreamAsk{method: "GET", path: upgraderTarball, ifNoneMatch: `"v1"`, ifModifiedSince: v1Date, status: 200},
		upstreamAsk{method: "GET", path: upgraderTarball, ifNoneMatch: `"v2"`, ifModifiedSince: "Sat, 28 Nov 2026 08:00:00 GMT", status: 304},
	)
}

// TestServeHTTP_UnchangedFileIsServedFromTheCacheAfterA304: every hit asks
// upstream with the cached copy's validators; a 304 costs no body, and the
// client is served from the cache. The request line says so: a hit that
// carries upstream's 304.
func TestServeHTTP_UnchangedFileIsServedFromTheCacheAfterA304(t *testing.T) {
	for _, path := range []string{upgraderTarball, upgraderSignature, announcementPath, metaReleasePath} {
		t.Run(path, func(t *testing.T) {
			body := []byte("bytes of " + path)
			up, srv := newChangingUpstream(t, body)
			logs := &bytes.Buffer{}
			h := newRevalHandler(t, revalOpts{logs: logs})

			if rec := get(t, h, srv.URL, path); rec.Code != http.StatusOK || rec.Header().Get("X-Cache") != "MISS" {
				t.Fatalf("first request: status %d X-Cache %q, want 200 MISS", rec.Code, rec.Header().Get("X-Cache"))
			}
			for i := 2; i <= 3; i++ {
				rec := get(t, h, srv.URL, path)
				if rec.Code != http.StatusOK || rec.Body.String() != string(body) {
					t.Fatalf("request %d: status %d body %q, want 200 and the file", i, rec.Code, rec.Body.String())
				}
				if got := rec.Header().Get("X-Cache"); got != "HIT" {
					t.Errorf("request %d: X-Cache = %q, want HIT", i, got)
				}
				if got := rec.Header().Get("X-Upstream-Status"); got != "304" {
					t.Errorf("request %d: X-Upstream-Status = %q, want 304", i, got)
				}
				if got := rec.Header().Get("Last-Modified"); got != v1Date {
					t.Errorf("request %d: Last-Modified = %q, want the cached copy's %q", i, got, v1Date)
				}
				line := lastRequestLine(t, logs)
				if line["outcome"] != "hit" || line["status"] != float64(200) || line["upstream_status"] != float64(304) {
					t.Errorf("request %d: line outcome=%v status=%v upstream_status=%v, want hit, 200, 304",
						i, line["outcome"], line["status"], line["upstream_status"])
				}
			}
			cond := upstreamAsk{method: "GET", path: path, ifNoneMatch: `"v1"`, ifModifiedSince: v1Date, status: 304}
			wantAsks(t, up.asked(), upstreamAsk{method: "GET", path: path, status: 200}, cond, cond)
		})
	}
}

// TestServeHTTP_RevalidatedHitCountsAsARequestOfTheRow: a hit served after
// a 304 records the request on its url_path row as any hit does, so GC's
// url_path_ttl does not reap a file that clients keep asking for.
func TestServeHTTP_RevalidatedHitCountsAsARequestOfTheRow(t *testing.T) {
	_, srv := newChangingUpstream(t, []byte("release list"))
	h := newRevalHandler(t, revalOpts{})
	get(t, h, srv.URL, metaReleasePath)
	if rec := get(t, h, srv.URL, metaReleasePath); rec.Header().Get("X-Cache") != "HIT" {
		t.Fatalf("second request: X-Cache = %q, want HIT", rec.Header().Get("X-Cache"))
	}
	waitRequestCount(t, h, metaReleasePath, 2)
}

// TestServeHTTP_FileIsServedStaleWhenUpstreamCannotBeAsked: the check can
// make a response fresher, never fail one the cache could have served. An
// upstream that is down or answers 5xx gets the cached copy (HIT-STALE),
// under the same switch as stale metadata.
func TestServeHTTP_FileIsServedStaleWhenUpstreamCannotBeAsked(t *testing.T) {
	body := []byte("upgrader of October")
	cases := []struct {
		name string
		down func(*changingUpstream, *httptest.Server)
		// upstreamStatus is the request line's upstream_status.
		upstreamStatus float64
	}{
		{"answers 503", func(u *changingUpstream, _ *httptest.Server) { u.failWith(http.StatusServiceUnavailable) }, 503},
		{"refuses connections", func(_ *changingUpstream, s *httptest.Server) { s.Close() }, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up, srv := newChangingUpstream(t, body)
			logs := &bytes.Buffer{}
			h := newRevalHandler(t, revalOpts{stale: true, logs: logs})
			get(t, h, srv.URL, upgraderTarball)
			tc.down(up, srv)

			rec := get(t, h, srv.URL, upgraderTarball)
			if rec.Code != http.StatusOK || rec.Body.String() != string(body) {
				t.Fatalf("status %d body %q, want 200 and the cached upgrader", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("X-Cache"); got != "HIT-STALE" {
				t.Errorf("X-Cache = %q, want HIT-STALE", got)
			}
			line := lastRequestLine(t, logs)
			if line["outcome"] != "hit_stale" || line["upstream_status"] != tc.upstreamStatus {
				t.Errorf("line outcome=%v upstream_status=%v, want hit_stale and %v", line["outcome"], line["upstream_status"], tc.upstreamStatus)
			}
		})
	}
}

// waitRequestCount waits for the url_path row of path to show want
// requests (the touch after a response is asynchronous).
func waitRequestCount(t *testing.T, h *Handler, path string, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		row, err := h.cache.LookupURL(context.Background(), "http", "127.0.0.1", path)
		if err != nil {
			t.Fatalf("LookupURL: %v", err)
		}
		if row.RequestCount == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("request_count = %d, want %d", row.RequestCount, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestServeHTTP_StaleFileServeCountsAsARequestOfTheRow: a copy served stale
// was requested, and its row says so. Otherwise an upstream outage longer
// than gc.url_path_ttl would end with GC reaping a file clients still ask
// for, which a hit never allowed before the check existed.
func TestServeHTTP_StaleFileServeCountsAsARequestOfTheRow(t *testing.T) {
	up, srv := newChangingUpstream(t, []byte("upgrader of October"))
	h := newRevalHandler(t, revalOpts{stale: true})
	get(t, h, srv.URL, upgraderTarball)
	up.failWith(http.StatusServiceUnavailable)
	if rec := get(t, h, srv.URL, upgraderTarball); rec.Header().Get("X-Cache") != "HIT-STALE" {
		t.Fatalf("X-Cache = %q, want HIT-STALE", rec.Header().Get("X-Cache"))
	}
	waitRequestCount(t, h, upgraderTarball, 2)
}

// TestServeHTTP_NoStaleFileWhenThePolicyIsOff: with
// serve.serve_stale_when_upstream_down off, a file whose check cannot be
// made is answered as stale metadata is: 502.
func TestServeHTTP_NoStaleFileWhenThePolicyIsOff(t *testing.T) {
	up, srv := newChangingUpstream(t, []byte("upgrader of October"))
	h := newRevalHandler(t, revalOpts{stale: false})
	get(t, h, srv.URL, upgraderTarball)
	up.failWith(http.StatusServiceUnavailable)

	rec := get(t, h, srv.URL, upgraderTarball)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status %d (X-Cache %q), want 502", rec.Code, rec.Header().Get("X-Cache"))
	}
}

// TestServeHTTP_FileGoneUpstreamIsUpstreamsAnswer: a 4xx is upstream's
// answer about the file, and the client gets it, as on a miss; the cached
// copy is not served in its place. When the file is back, so is the cache.
func TestServeHTTP_FileGoneUpstreamIsUpstreamsAnswer(t *testing.T) {
	body := []byte("upgrader of October")
	up, srv := newChangingUpstream(t, body)
	logs := &bytes.Buffer{}
	h := newRevalHandler(t, revalOpts{stale: true, logs: logs})
	get(t, h, srv.URL, upgraderTarball)

	up.failWith(http.StatusNotFound)
	rec := get(t, h, srv.URL, upgraderTarball)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d body %q, want upstream's 404", rec.Code, rec.Body.String())
	}
	if line := lastRequestLine(t, logs); line["outcome"] != "upstream_status" || line["upstream_status"] != float64(404) {
		t.Errorf("line outcome=%v upstream_status=%v, want upstream_status and 404", line["outcome"], line["upstream_status"])
	}

	up.failWith(0)
	rec = get(t, h, srv.URL, upgraderTarball)
	if rec.Code != http.StatusOK || rec.Body.String() != string(body) || rec.Header().Get("X-Cache") != "HIT" {
		t.Errorf("once the file is back: status %d body %q X-Cache %q, want 200, the file, HIT",
			rec.Code, rec.Body.String(), rec.Header().Get("X-Cache"))
	}
}

// TestServeHTTP_FileWithoutValidatorsIsDownloadedAgain: an upstream that
// sends neither an ETag nor a Last-Modified leaves nothing to ask with, so
// each request downloads the file: slower, never stale.
func TestServeHTTP_FileWithoutValidatorsIsDownloadedAgain(t *testing.T) {
	up, srv := newChangingUpstream(t, []byte("first"))
	up.publish([]byte("first"), "", time.Time{})
	h := newRevalHandler(t, revalOpts{})
	get(t, h, srv.URL, upgraderTarball)

	up.publish([]byte("second"), "", time.Time{})
	rec := get(t, h, srv.URL, upgraderTarball)
	if rec.Code != http.StatusOK || rec.Body.String() != "second" {
		t.Fatalf("status %d body %q, want 200 and the second body", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Cache"); got != "MISS" {
		t.Errorf("X-Cache = %q, want MISS", got)
	}
	plain := upstreamAsk{method: "GET", path: upgraderTarball, status: 200}
	wantAsks(t, up.asked(), plain, plain)
}

// TestServeHTTP_ImmutableFilesAreNeverAskedAbout: a package, and a pdiff
// patch, are served from the cache with no upstream request, as before.
func TestServeHTTP_ImmutableFilesAreNeverAskedAbout(t *testing.T) {
	for _, path := range []string{
		"/ubuntu/pool/main/h/hello/hello_2.10-2_amd64.deb",
		"/ubuntu/pool/main/h/hello/hello_2.10.orig.tar.gz",
		"/debian/dists/sid/main/binary-amd64/Packages.diff/2026-11-28-0804.24.gz",
	} {
		t.Run(path, func(t *testing.T) {
			up, srv := newChangingUpstream(t, []byte("immutable bytes"))
			h := newRevalHandler(t, revalOpts{})
			get(t, h, srv.URL, path)
			up.publish([]byte("upstream must not be asked"), `"v2"`, time.Now())

			rec := get(t, h, srv.URL, path)
			if rec.Code != http.StatusOK || rec.Body.String() != "immutable bytes" || rec.Header().Get("X-Cache") != "HIT" {
				t.Errorf("status %d body %q X-Cache %q, want 200, the cached bytes, HIT", rec.Code, rec.Body.String(), rec.Header().Get("X-Cache"))
			}
			if rec.Header().Get("X-Upstream-Status") != "" {
				t.Errorf("X-Upstream-Status = %q, want none", rec.Header().Get("X-Upstream-Status"))
			}
			wantAsks(t, up.asked(), upstreamAsk{method: "GET", path: path, status: 200})
		})
	}
}

// TestServeHTTP_ClientValidatorIsAnsweredAfterTheCheck: a client that
// holds the file (the release upgrader keeps meta-release) sends the
// cache's ETag. Upstream is asked first; unchanged, the client gets 304,
// and changed, it gets the new file.
func TestServeHTTP_ClientValidatorIsAnsweredAfterTheCheck(t *testing.T) {
	up, srv := newChangingUpstream(t, []byte("release list of October"))
	h := newRevalHandler(t, revalOpts{})
	etag := get(t, h, srv.URL, metaReleasePath).Header().Get("ETag")
	if etag == "" {
		t.Fatal("the first response carries no ETag")
	}
	ask := func() *httptest.ResponseRecorder {
		t.Helper()
		r := proxyReq("GET", srv.URL, metaReleasePath)
		r.Header.Set("If-None-Match", etag)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	if rec := ask(); rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
		t.Errorf("unchanged upstream: status %d, %d body bytes; want 304 and none", rec.Code, rec.Body.Len())
	}
	if n := len(up.asked()); n != 2 {
		t.Errorf("unchanged upstream: %d upstream requests, want 2 (the client's 304 comes after the check)", n)
	}

	up.publish([]byte("release list of November"), `"v2"`, time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC))
	if rec := ask(); rec.Code != http.StatusOK || rec.Body.String() != "release list of November" {
		t.Errorf("changed upstream: status %d body %q, want 200 and the new list", rec.Code, rec.Body.String())
	}
}

// TestServeHTTP_HeadOfARevalidatedFile: a HEAD is checked like a GET (the
// release upgrader sends one for its announcement) and describes the file
// upstream has now.
func TestServeHTTP_HeadOfARevalidatedFile(t *testing.T) {
	up, srv := newChangingUpstream(t, []byte("short"))
	h := newRevalHandler(t, revalOpts{})
	get(t, h, srv.URL, announcementPath)
	up.publish([]byte("a longer announcement"), `"v2"`, time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, proxyReq("HEAD", srv.URL, announcementPath))
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("status %d, %d body bytes; want 200 and none", rec.Code, rec.Body.Len())
	}
	if got := rec.Header().Get("Content-Length"); got != "21" {
		t.Errorf("Content-Length = %q, want 21 (the new announcement's)", got)
	}
}

// gatedFetcher is a Fetcher whose allowlist the test closes.
type gatedFetcher struct {
	Fetcher
	closed atomic.Bool
}

func (g *gatedFetcher) HostAllowed(host string) bool {
	return !g.closed.Load() && g.Fetcher.HostAllowed(host)
}

// TestServeHTTP_FileOfAHostNoLongerAllowedIsServedAsBefore: a hit never
// consulted the allowlist, and a host that has left it cannot be asked.
// Its cached files are served unchecked, as every hit was before the
// check existed, instead of becoming a 403.
func TestServeHTTP_FileOfAHostNoLongerAllowedIsServedAsBefore(t *testing.T) {
	body := []byte("upgrader of October")
	up, srv := newChangingUpstream(t, body)
	gate := &gatedFetcher{}
	h := newRevalHandler(t, revalOpts{wrap: func(f Fetcher) Fetcher { gate.Fetcher = f; return gate }})
	get(t, h, srv.URL, upgraderTarball)
	gate.closed.Store(true)

	rec := get(t, h, srv.URL, upgraderTarball)
	if rec.Code != http.StatusOK || rec.Body.String() != string(body) || rec.Header().Get("X-Cache") != "HIT" {
		t.Errorf("status %d body %q X-Cache %q, want 200, the cached upgrader, HIT", rec.Code, rec.Body.String(), rec.Header().Get("X-Cache"))
	}
	wantAsks(t, up.asked(), upstreamAsk{method: "GET", path: upgraderTarball, status: 200})
}

// TestServeHTTP_FileWhoseBlobIsGoneIsDownloadedWhole: a row whose pool
// file is missing has nothing a 304 could be served from, so its
// validators are not sent and the file is downloaded as on a miss.
func TestServeHTTP_FileWhoseBlobIsGoneIsDownloadedWhole(t *testing.T) {
	body := []byte("upgrader of October")
	up, srv := newChangingUpstream(t, body)
	h := newRevalHandler(t, revalOpts{})
	get(t, h, srv.URL, upgraderTarball)
	row, err := h.cache.LookupURL(context.Background(), "http", "127.0.0.1", upgraderTarball)
	if err != nil || row.BlobHash == nil {
		t.Fatalf("LookupURL: %+v, %v", row, err)
	}
	if err := os.Remove(h.cache.BlobPath(*row.BlobHash)); err != nil {
		t.Fatalf("remove the pool file: %v", err)
	}

	rec := get(t, h, srv.URL, upgraderTarball)
	if rec.Code != http.StatusOK || rec.Body.String() != string(body) {
		t.Fatalf("status %d body %q, want 200 and the file", rec.Code, rec.Body.String())
	}
	plain := upstreamAsk{method: "GET", path: upgraderTarball, status: 200}
	wantAsks(t, up.asked(), plain, plain)
}

// TestServeHTTP_FileASnapshotVouchesIsNotAskedAbout: a file whose bytes a
// current snapshot declares (a Packages index names it and its hash) is
// held to that hash, which is stronger than asking upstream, whatever its
// name looks like. It is served as the validated hit it is.
func TestServeHTTP_FileASnapshotVouchesIsNotAskedAbout(t *testing.T) {
	body := []byte("a package under a name that carries no version")
	up, srv := newChangingUpstream(t, body)
	h, logs := newPhase6_5Handler(t, srv)
	scheme, host, port := splitURL(t, srv.URL)
	canonHost := hostKey(host, port)

	const oddPath = "/pool/main/o/odd/odd-package.bin"
	if req, err := h.parser.Parse(srv.URL+oddPath, ""); err != nil || !req.Revalidate {
		t.Fatalf("test premise: %s must be a file that is checked on a hit (%+v, %v)", oddPath, req, err)
	}
	releaseBlob := writeBlob(t, h, simtest.ClearsignedFixture("InRelease for noble"))
	commitInlineSnapshot(t, h, scheme, canonHost, "/dists/noble", releaseBlob,
		[]cache.SnapshotMember{{Path: "InRelease", BlobHash: releaseBlob, DeclaredSHA256: releaseBlob}},
		[]cache.PackageHash{{
			CanonicalScheme: scheme, CanonicalHost: canonHost, Path: oddPath,
			DeclaredSHA256: shaHex(body), PackageName: "odd", Architecture: "amd64",
		}},
	)
	get(t, h, srv.URL, oddPath)

	rec := get(t, h, srv.URL, oddPath)
	if rec.Code != http.StatusOK || rec.Body.String() != string(body) || rec.Header().Get("X-Cache") != "HIT" {
		t.Fatalf("status %d body %q X-Cache %q, want 200, the file, HIT", rec.Code, rec.Body.String(), rec.Header().Get("X-Cache"))
	}
	if line := lastRequestLine(t, logs); line["validated_hash"] != true || line["upstream_status"] != nil {
		t.Errorf("line validated_hash=%v upstream_status=%v, want true and none", line["validated_hash"], line["upstream_status"])
	}
	wantAsks(t, up.asked(), upstreamAsk{method: "GET", path: oddPath, status: 200})
}
