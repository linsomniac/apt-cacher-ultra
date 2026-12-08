package fetch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type probeSeen struct {
	method, rng, auth string
}

// probeRecorder records method, Range and Authorization of each request.
type probeRecorder struct {
	mu   sync.Mutex
	seen []probeSeen
}

func (p *probeRecorder) add(r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seen = append(p.seen, probeSeen{r.Method, r.Header.Get("Range"), r.Header.Get("Authorization")})
}

func (p *probeRecorder) all() []probeSeen {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]probeSeen(nil), p.seen...)
}

func TestProbe_HEADStatus(t *testing.T) {
	for _, code := range []int{200, 304, 302, 401, 403, 404, 500} {
		e := newAuthEnv(t)
		rec := &probeRecorder{}
		e.extra = func(w http.ResponseWriter, r *http.Request) bool {
			rec.add(r)
			if code == 401 {
				w.Header().Add("WWW-Authenticate", `Basic realm="APT mirror"`)
			}
			if code == 302 {
				w.Header().Set("Location", "https://b.test/elsewhere")
			}
			w.WriteHeader(code)
			return true
		}
		c := e.client(t, Options{})
		res, err := c.Probe(context.Background(), &Target{CanonicalHost: "a.test", URL: "https://a.test/x"})
		if err != nil {
			t.Fatalf("%d: Probe: %v", code, err)
		}
		if res.Status != code || res.RangeFallback {
			t.Errorf("%d: result=%+v", code, res)
		}
		var want []string
		if code == 401 {
			want = []string{`Basic realm="APT mirror"`}
		}
		if !reflect.DeepEqual(res.WWWAuthenticate, want) {
			t.Errorf("%d: WWWAuthenticate=%v, want %v", code, res.WWWAuthenticate, want)
		}
		if got := rec.all(); len(got) != 1 || got[0].method != http.MethodHead {
			t.Errorf("%d: upstream saw %v, want one HEAD", code, got)
		}
	}
}

// A redirect to another host is upstream's answer: Probe returns the 3xx
// and never asks its target.
func TestProbe_OtherHostRedirectIsTheAnswer(t *testing.T) {
	for _, tc := range []struct{ name, start string }{
		{"other host", redirectTo("https://a.test", "https://b.test/other")},
		{"subdomain", redirectTo("https://a.test", "https://sub.a.test/other")},
		{"other host over http", redirectTo("https://a.test", "http://b.test/other")},
		{"other host, 307", redirectTo("https://a.test", "https://b.test/other") + "&code=307"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthEnv(t)
			c := e.client(t, Options{})
			res, err := c.Probe(context.Background(), &Target{CanonicalHost: "a.test", URL: tc.start, Authorization: testAuth})
			if err != nil {
				t.Fatalf("Probe: %v", err)
			}
			if res.Status != http.StatusFound && res.Status != http.StatusTemporaryRedirect {
				t.Errorf("Status=%d, want the redirect's own", res.Status)
			}
			if got := e.requests(); len(got) != 1 || got[0].path != "/r" {
				t.Errorf("requests=%+v, want the first one only", got)
			}
		})
	}
}

// A redirect to the first URL's own host on another scheme or port is
// neither followed (the header must not go there) nor an answer (it is no
// hand-off to another host): the probe fails, and the target is not asked.
func TestProbe_SameHostOtherSchemeOrPortFails(t *testing.T) {
	for _, tc := range []struct{ name, start string }{
		{"other port", redirectTo("https://a.test", "https://a.test:8443/other")},
		{"https to http", redirectTo("https://a.test", "http://a.test/other")},
		{"https to http on another port", redirectTo("https://a.test", "http://a.test:8080/other")},
		{"host in another case, other port", redirectTo("https://a.test", "https://A.TEST:8443/other")},
		{"host with a trailing dot, other port", redirectTo("https://a.test", "https://a.test.:8443/other")},
		{"an http first URL has no origin to stay on", redirectTo("http://a.test", "http://a.test/other")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthEnv(t)
			c := e.client(t, Options{})
			res, err := c.Probe(context.Background(), &Target{CanonicalHost: "a.test", URL: tc.start, Authorization: testAuth})
			if !errors.Is(err, ErrProbeRedirect) {
				t.Fatalf("result=%+v err=%v, want ErrProbeRedirect", res, err)
			}
			if got := e.requests(); len(got) != 1 || got[0].path != "/r" {
				t.Errorf("requests=%+v, want the first one only", got)
			}
		})
	}
}

// probe3xxIsAnAnswer alone, on built responses: the one function that says
// which 3xx a probe may return. The same-origin rows cannot be produced
// through Probe (its client follows those).
func TestProbe3xxIsAnAnswer(t *testing.T) {
	first, err := url.Parse("https://a.test/x")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		code     int
		location string // "": no Location header
		ok       bool
	}{
		{"200", 200, "", true},
		{"401", 401, "", true},
		{"500", 500, "", true},
		{"304", 304, "", true},
		{"304 with a same-host Location", 304, "https://a.test/y", true},
		{"302 to another host", 302, "https://b.test/y", true},
		{"301 to another host", 301, "https://b.test/y", true},
		{"303 to another host", 303, "https://b.test/y", true},
		{"307 to another host", 307, "https://b.test/y", true},
		{"308 to another host", 308, "https://b.test/y", true},
		{"302 to a subdomain", 302, "https://sub.a.test/y", true},
		{"302 to the same origin", 302, "https://a.test/y", false},
		{"302 to a relative path", 302, "/y", false},
		{"302 to the same origin, explicit port", 302, "https://a.test:443/y", false},
		{"302 to the same host, other port", 302, "https://a.test:8443/y", false},
		{"302 to the same host over http", 302, "http://a.test/y", false},
		{"302 to the same host in another case", 302, "https://A.Test/y", false},
		{"302 to the same host with a trailing dot", 302, "https://a.test./y", false},
		{"302 without a Location", 302, "", false},
		{"300 to another host", 300, "https://b.test/y", false},
		{"305 to another host", 305, "https://b.test/y", false},
		{"306", 306, "", false},
		{"399", 399, "https://b.test/y", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: tc.code, Header: http.Header{}, Request: &http.Request{URL: first}}
			if tc.location != "" {
				resp.Header.Set("Location", tc.location)
			}
			err := probe3xxIsAnAnswer(first, resp)
			if tc.ok && err != nil {
				t.Errorf("err=%v, want an answer", err)
			}
			if !tc.ok && !errors.Is(err, ErrProbeRedirect) {
				t.Errorf("err=%v, want ErrProbeRedirect", err)
			}
			if err != nil && tc.location != "" && strings.Contains(err.Error(), tc.location) {
				t.Errorf("the error quotes the Location: %v", err)
			}
		})
	}
}

// A user and password in a same-origin Location never become the probe's
// credential: the hop carries the Target's header, or none.
func TestProbe_LocationUserinfoIsDropped(t *testing.T) {
	for _, auth := range []string{"", testAuth} {
		e := newAuthEnv(t)
		c := e.client(t, Options{})
		res, err := c.Probe(context.Background(), &Target{
			CanonicalHost: "a.test", URL: redirectTo("https://a.test", "https://upstream:secret@a.test/final"), Authorization: auth,
		})
		if err != nil || res.Status != http.StatusOK {
			t.Fatalf("auth=%q: res=%+v err=%v, want 200", auth, res, err)
		}
		got := e.requests()
		if len(got) != 2 || got[1].path != "/final" {
			t.Fatalf("auth=%q: requests=%+v, want the redirect and its target", auth, got)
		}
		if got[1].auth != auth {
			t.Errorf("auth=%q: the hop carried %q", auth, got[1].auth)
		}
	}
}

// A redirect that stays on the first URL's origin is followed, with the
// same method and the Target's header, and the last answer is the result:
// a server that redirects before it authenticates cannot answer "yes" with
// the redirect.
func TestProbe_FollowsSameOriginRedirect(t *testing.T) {
	for _, tc := range []struct {
		name       string
		start      string
		wantStatus int
		wantPaths  []string
	}{
		{"absolute", redirectTo("https://a.test", "https://a.test/final"), 200, []string{"/r", "/final"}},
		{"relative", redirectTo("https://a.test", "/final"), 200, []string{"/r", "/final"}},
		{"301", redirectTo("https://a.test", "https://a.test/final") + "&code=301", 200, []string{"/r", "/final"}},
		{"303", redirectTo("https://a.test", "https://a.test/final") + "&code=303", 200, []string{"/r", "/final"}},
		{"307", redirectTo("https://a.test", "https://a.test/final") + "&code=307", 200, []string{"/r", "/final"}},
		{"308", redirectTo("https://a.test", "https://a.test/final") + "&code=308", 200, []string{"/r", "/final"}},
		{"explicit default port", redirectTo("https://a.test", "https://a.test:443/final"), 200, []string{"/r", "/final"}},
		{"two hops", redirectTo("https://a.test", redirectTo("https://a.test/d", "https://a.test/final")), 200, []string{"/r", "/d/r", "/final"}},
		{"refused at the end", redirectTo("https://a.test", "https://a.test/denied"), 401, []string{"/r", "/denied"}},
		{"then to another origin", redirectTo("https://a.test", redirectTo("https://a.test/d", "https://b.test/final")), 302, []string{"/r", "/d/r"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthEnv(t)
			rec := &probeRecorder{}
			e.extra = func(w http.ResponseWriter, r *http.Request) bool {
				rec.add(r)
				if r.URL.Path != "/denied" {
					return false
				}
				w.Header().Add("WWW-Authenticate", `Basic realm="APT mirror"`)
				w.WriteHeader(http.StatusUnauthorized)
				return true
			}
			c := e.client(t, Options{})
			res, err := c.Probe(context.Background(), &Target{CanonicalHost: "a.test", URL: tc.start, Authorization: testAuth})
			if err != nil {
				t.Fatalf("Probe: %v", err)
			}
			if res.Status != tc.wantStatus || res.RangeFallback {
				t.Errorf("result=%+v, want Status %d", res, tc.wantStatus)
			}
			if tc.wantStatus == 401 && !reflect.DeepEqual(res.WWWAuthenticate, []string{`Basic realm="APT mirror"`}) {
				t.Errorf("WWWAuthenticate=%v, want the last answer's", res.WWWAuthenticate)
			}
			got := e.requests()
			if len(got) != len(tc.wantPaths) {
				t.Fatalf("requests=%+v, want paths %v", got, tc.wantPaths)
			}
			for i, r := range got {
				if r.path != tc.wantPaths[i] || r.scheme != "https" || r.auth != testAuth {
					t.Errorf("request %d: %+v, want https %s with the header", i, r, tc.wantPaths[i])
				}
			}
			for i, s := range rec.all() {
				if s.method != http.MethodHead {
					t.Errorf("request %d: method %s, want HEAD", i, s.method)
				}
			}
		})
	}
}

// More than maxProbeRedirects same-origin redirects in a row fail the probe
// (ErrProbeRedirect): a loop is not an answer.
func TestProbe_RedirectLimit(t *testing.T) {
	e := newAuthEnv(t)
	e.extra = func(w http.ResponseWriter, r *http.Request) bool {
		http.Redirect(w, r, "/loop", http.StatusFound)
		return true
	}
	c := e.client(t, Options{})
	_, err := c.Probe(context.Background(), &Target{CanonicalHost: "a.test", URL: "https://a.test/x", Authorization: testAuth})
	if !errors.Is(err, ErrProbeRedirect) {
		t.Fatalf("err=%v, want ErrProbeRedirect", err)
	}
	if n := len(e.requests()); n != maxProbeRedirects+1 {
		t.Errorf("requests=%d, want %d (the first and %d redirects)", n, maxProbeRedirects+1, maxProbeRedirects)
	}
}

// A 3xx that is neither 304 nor a redirect to another origin is no answer:
// one without a Location, one whose Location does not parse, and a status
// that is not a redirect (300, 305) all fail the probe.
func TestProbe_UnfollowableRedirectFails(t *testing.T) {
	for _, tc := range []struct {
		name     string
		code     int
		location string
	}{
		{"301 without Location", 301, ""},
		{"302 without Location", 302, ""},
		{"303 without Location", 303, ""},
		{"307 without Location", 307, ""},
		{"308 without Location", 308, ""},
		{"302 with a Location that does not parse", 302, "https://a.test/%zz"},
		{"300 without Location", 300, ""},
		{"300 with a Location on another origin", 300, "https://b.test/other"},
		{"305", 305, "https://b.test/other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthEnv(t)
			e.extra = func(w http.ResponseWriter, r *http.Request) bool {
				if tc.location != "" {
					w.Header().Set("Location", tc.location)
				}
				w.WriteHeader(tc.code)
				return true
			}
			c := e.client(t, Options{})
			res, err := c.Probe(context.Background(), &Target{CanonicalHost: "a.test", URL: "https://a.test/x"})
			if err == nil {
				t.Fatalf("result=%+v, want an error", res)
			}
			if tc.location != "https://a.test/%zz" && !errors.Is(err, ErrProbeRedirect) {
				t.Errorf("err=%v, want ErrProbeRedirect", err)
			}
			if n := len(e.requests()); n != 1 {
				t.Errorf("requests=%d, want 1", n)
			}
		})
	}
}

// The Range GET fallback follows the same redirects as the HEAD did: the
// HEAD chain ends in 405, the GET chain's last answer is the result.
func TestProbe_RedirectedHEADFallsBackToRangeGET(t *testing.T) {
	e := newAuthEnv(t)
	rec := &probeRecorder{}
	e.extra = func(w http.ResponseWriter, r *http.Request) bool {
		rec.add(r)
		if r.URL.Path != "/final" {
			return false
		}
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
		} else {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		}
		return true
	}
	c := e.client(t, Options{})
	res, err := c.Probe(context.Background(), &Target{
		CanonicalHost: "a.test", URL: redirectTo("https://a.test", "https://a.test/final"), Authorization: testAuth,
	})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if res.Status != http.StatusRequestedRangeNotSatisfiable || !res.RangeFallback {
		t.Errorf("result=%+v, want 416 from the Range GET", res)
	}
	want := []probeSeen{
		{"HEAD", "", testAuth}, {"HEAD", "", testAuth},
		{"GET", "bytes=0-0", testAuth}, {"GET", "bytes=0-0", testAuth},
	}
	if got := rec.all(); !reflect.DeepEqual(got, want) {
		t.Errorf("upstream saw %v, want %v", got, want)
	}
}

func TestProbe_FallsBackToRangeGET(t *testing.T) {
	for _, headCode := range []int{405, 501} {
		e := newAuthEnv(t)
		rec := &probeRecorder{}
		e.extra = func(w http.ResponseWriter, r *http.Request) bool {
			rec.add(r)
			if r.Method == http.MethodHead {
				w.WriteHeader(headCode)
				return true
			}
			w.WriteHeader(http.StatusPartialContent)
			return true
		}
		c := e.client(t, Options{})
		res, err := c.Probe(context.Background(), &Target{CanonicalHost: "a.test", URL: "https://a.test/x"})
		if err != nil {
			t.Fatalf("%d: Probe: %v", headCode, err)
		}
		if res.Status != 206 || !res.RangeFallback {
			t.Errorf("%d: result=%+v", headCode, res)
		}
		got := rec.all()
		if len(got) != 2 || got[0].method != "HEAD" || got[1].method != "GET" || got[1].rng != "bytes=0-0" {
			t.Errorf("%d: upstream saw %v", headCode, got)
		}
	}
}

func TestProbe_RangeGETBodyIsNotRead(t *testing.T) {
	e := newAuthEnv(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	e.extra = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return true
		}
		w.Header().Set("Content-Length", "10485760")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(make([]byte, 64<<10))
		w.(http.Flusher).Flush()
		select { // the rest of the 10 MiB never comes
		case <-release:
		case <-r.Context().Done():
		}
		return true
	}
	c := e.client(t, Options{})
	done := make(chan struct{})
	var res *ProbeResult
	var err error
	go func() {
		defer close(done)
		res, err = c.Probe(context.Background(), &Target{CanonicalHost: "a.test", URL: "https://a.test/x"})
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Probe waited for the body")
	}
	if err != nil || res.Status != 200 || !res.RangeFallback {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestProbe_SendsAuthorization(t *testing.T) {
	for _, tc := range []struct {
		url  string
		want string
	}{{"https://a.test/x", testAuth}, {"http://a.test/x", ""}} {
		e := newAuthEnv(t)
		rec := &probeRecorder{}
		e.extra = func(w http.ResponseWriter, r *http.Request) bool {
			rec.add(r)
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusMethodNotAllowed)
			} else {
				w.WriteHeader(http.StatusPartialContent)
			}
			return true
		}
		c := e.client(t, Options{})
		if _, err := c.Probe(context.Background(), &Target{
			CanonicalHost: "a.test", URL: tc.url, Authorization: testAuth,
		}); err != nil {
			t.Fatalf("%s: Probe: %v", tc.url, err)
		}
		got := rec.all()
		if len(got) != 2 {
			t.Fatalf("%s: saw %v, want HEAD and GET", tc.url, got)
		}
		for _, s := range got {
			if s.auth != tc.want {
				t.Errorf("%s: %s Authorization=%q, want %q", tc.url, s.method, s.auth, tc.want)
			}
		}
	}
}

func TestProbe_HostNotAllowed(t *testing.T) {
	e := newAuthEnv(t)
	c := e.client(t, Options{AllowedHostRegex: []string{`^b\.test$`}})
	_, err := c.Probe(context.Background(), &Target{CanonicalHost: "a.test", URL: "https://a.test/x"})
	if !errors.Is(err, ErrHostNotAllowed) {
		t.Fatalf("err=%v, want ErrHostNotAllowed", err)
	}
	if n := len(e.requests()); n != 0 {
		t.Errorf("upstream was asked %d times", n)
	}
	_, err = c.Probe(context.Background(), &Target{CanonicalHost: "b.test", URL: "https://a.test/x"})
	if !errors.Is(err, ErrInvalidURL) {
		t.Errorf("host mismatch err=%v, want ErrInvalidURL", err)
	}
}

func TestProbe_ContextDeadline(t *testing.T) {
	e := newAuthEnv(t)
	e.extra = func(w http.ResponseWriter, r *http.Request) bool {
		<-r.Context().Done()
		return true
	}
	c := e.client(t, Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.Probe(ctx, &Target{CanonicalHost: "a.test", URL: "https://a.test/x"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v, want DeadlineExceeded", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("took %v", d)
	}
}

func TestProbe_TargetDenied(t *testing.T) {
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked.Add(1) }))
	defer srv.Close()
	c, err := New(Options{
		AllowedHostRegex: []string{`^127\.0\.0\.1$`},
		DenyTargetRanges: []string{"127.0.0.0/8"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Probe(context.Background(), &Target{CanonicalHost: "127.0.0.1", URL: srv.URL})
	if !errors.Is(err, ErrTargetDenied) {
		t.Fatalf("err=%v, want ErrTargetDenied", err)
	}
	if asked.Load() != 0 {
		t.Error("denied target was asked")
	}
}

func TestProbe_ProxyAuthRequired(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Proxy-Authenticate", `Basic realm="proxy"`)
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer proxy.Close()
	c := newUpstreamProxyClient(t, Options{Proxy: proxy.URL})
	_, err := c.Probe(context.Background(), &Target{
		CanonicalHost: "archive.example.com", URL: "http://archive.example.com/x",
	})
	if !errors.Is(err, ErrProxyAuthRequired) {
		t.Fatalf("err=%v, want ErrProxyAuthRequired", err)
	}
}

func TestProbe_407WithoutProxyIsAStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer srv.Close()
	c := newUpstreamProxyClient(t, Options{AllowedHostRegex: []string{`^127\.0\.0\.1$`}})
	res, err := c.Probe(context.Background(), &Target{CanonicalHost: "127.0.0.1", URL: srv.URL})
	if err != nil || res.Status != http.StatusProxyAuthRequired {
		t.Fatalf("res=%+v err=%v, want Status 407", res, err)
	}
}

func TestProbe_Purpose(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	for _, tc := range []struct{ name, set, want string }{
		{"default", "", "client_auth_check"},
		{"caller", "hot_prefetch", "hot_prefetch"},
	} {
		var logs bytes.Buffer
		c := newUpstreamProxyClient(t, Options{
			AllowedHostRegex: []string{`^127\.0\.0\.1$`},
			Logger:           slog.New(slog.NewJSONHandler(&logs, nil)),
		})
		ctx := context.Background()
		if tc.set != "" {
			ctx = WithPurpose(ctx, tc.set)
		}
		if _, err := c.Probe(ctx, &Target{CanonicalHost: "127.0.0.1", URL: srv.URL}); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		found := false
		for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
			var ev struct {
				Msg     string `json:"msg"`
				Purpose string `json:"purpose"`
			}
			if json.Unmarshal([]byte(line), &ev) != nil || ev.Msg != "upstream_response" {
				continue
			}
			found = true
			if ev.Purpose != tc.want {
				t.Errorf("%s: purpose=%q, want %q", tc.name, ev.Purpose, tc.want)
			}
		}
		if !found {
			t.Errorf("%s: no upstream_response log line:\n%s", tc.name, logs.String())
		}
	}
}
