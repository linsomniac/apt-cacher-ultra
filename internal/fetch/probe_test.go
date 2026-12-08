package fetch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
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

func TestProbe_DoesNotFollowRedirects(t *testing.T) {
	e := newAuthEnv(t)
	c := e.client(t, Options{})
	res, err := c.Probe(context.Background(), &Target{
		CanonicalHost: "a.test", URL: redirectTo("https://a.test", "https://b.test/other"),
	})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if res.Status != http.StatusFound {
		t.Errorf("Status=%d, want 302", res.Status)
	}
	for _, r := range e.requests() {
		if r.host == "b.test" {
			t.Errorf("redirect target was asked: %+v", r)
		}
	}
	if n := len(e.requests()); n != 1 {
		t.Errorf("requests=%d, want 1", n)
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
