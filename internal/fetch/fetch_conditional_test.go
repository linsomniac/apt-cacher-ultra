package fetch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

// A Fetch whose Target carries validators (IfNoneMatch, IfModifiedSince)
// is a conditional download: upstream answers 304 when the caller's copy
// is current and no body is read, or 200 with the new body, streamed as
// any download is. The handler uses it to check a cached file that is
// neither apt metadata nor a package before serving it.

const fetchTestDate = "Mon, 01 Jan 2024 00:00:00 GMT"

// TestFetch_ValidatorsAreSentAndA304IsNotModified: the validators go out as
// If-None-Match and If-Modified-Since, and a 304 is a success with no
// body: NotModified, upstream status 304, counted as cond_unchanged.
func TestFetch_ValidatorsAreSentAndA304IsNotModified(t *testing.T) {
	var inm, ims atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inm.Store(r.Header.Get("If-None-Match"))
		ims.Store(r.Header.Get("If-Modified-Since"))
		w.Header().Set("ETag", `"v1"`)
		w.WriteHeader(http.StatusNotModified)
	}))
	defer srv.Close()

	client := newTestClient(t, []string{`^127\.0\.0\.1$`})
	dst := &bufDst{}
	before := fetchOutcomes(t, "cond_unchanged", "success")
	res, err := client.Fetch(context.Background(), &Target{
		CanonicalHost:   "127.0.0.1",
		URL:             srv.URL,
		IfNoneMatch:     `"v1"`,
		IfModifiedSince: fetchTestDate,
	}, dst)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got := inm.Load(); got != `"v1"` {
		t.Errorf("If-None-Match sent = %q, want %q", got, `"v1"`)
	}
	if got := ims.Load(); got != fetchTestDate {
		t.Errorf("If-Modified-Since sent = %q, want %q", got, fetchTestDate)
	}
	if !res.NotModified || res.UpstreamStatus() != http.StatusNotModified {
		t.Errorf("NotModified=%t UpstreamStatus=%d, want true and 304", res.NotModified, res.UpstreamStatus())
	}
	if dst.Written() != 0 {
		t.Errorf("a 304 wrote %d bytes, want none", dst.Written())
	}
	after := fetchOutcomes(t, "cond_unchanged", "success")
	if after["cond_unchanged"]-before["cond_unchanged"] != 1 || after["success"] != before["success"] {
		t.Errorf("acu_fetch_total cond_unchanged %v -> %v, success %v -> %v; want one cond_unchanged, no success",
			before["cond_unchanged"], after["cond_unchanged"], before["success"], after["success"])
	}
}

// TestFetch_ValidatorsThatNoLongerMatchGetTheNewBody: upstream's 200 is an
// ordinary download, with the new validators.
func TestFetch_ValidatorsThatNoLongerMatchGetTheNewBody(t *testing.T) {
	body := []byte("the new bytes")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", `"v2"`)
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	client := newTestClient(t, []string{`^127\.0\.0\.1$`})
	dst := &bufDst{}
	res, err := client.Fetch(context.Background(), &Target{
		CanonicalHost: "127.0.0.1", URL: srv.URL, IfNoneMatch: `"v1"`,
	}, dst)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if res.NotModified || res.Status != http.StatusOK || res.UpstreamStatus() != http.StatusOK {
		t.Errorf("NotModified=%t Status=%d UpstreamStatus=%d, want false, 200, 200", res.NotModified, res.Status, res.UpstreamStatus())
	}
	if dst.String() != string(body) || res.ETag != `"v2"` {
		t.Errorf("body %q ETag %q, want %q and %q", dst.String(), res.ETag, body, `"v2"`)
	}
}

// TestFetch_WithoutValidatorsIsUnconditional: a Target without validators
// sends neither header, and a 304 to it is upstream's error, as before.
func TestFetch_WithoutValidatorsIsUnconditional(t *testing.T) {
	var sawConditional atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" || r.Header.Get("If-Modified-Since") != "" {
			sawConditional.Store(true)
		}
		w.WriteHeader(http.StatusNotModified)
	}))
	defer srv.Close()

	client := newTestClient(t, []string{`^127\.0\.0\.1$`})
	res, err := client.Fetch(context.Background(), &Target{CanonicalHost: "127.0.0.1", URL: srv.URL}, &bufDst{})
	if sawConditional.Load() {
		t.Error("a Target without validators sent a conditional header")
	}
	var se *StatusError
	if err == nil || !errors.As(err, &se) || se.Code != http.StatusNotModified {
		t.Fatalf("Fetch = %+v, %v; want a StatusError carrying 304", res, err)
	}
}

// TestFetch_ResumeOfAConditionalDownloadIsNotConditional: the conditional
// headers belong to the request that starts at byte 0. When the 200 they
// drew is cut off, the retry resumes it with Range and If-Range of the
// new body's validator, and without the caller's (old) validators: with
// them a Range request could be answered 304 for bytes the caller does
// not have.
func TestFetch_ResumeOfAConditionalDownloadIsNotConditional(t *testing.T) {
	full := []byte("hello world") // 11 bytes
	const half = 6
	type seen struct{ inm, ims, rng, ifRange string }
	var (
		mu   sync.Mutex
		asks []seen
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asks = append(asks, seen{r.Header.Get("If-None-Match"), r.Header.Get("If-Modified-Since"), r.Header.Get("Range"), r.Header.Get("If-Range")})
		n := len(asks)
		mu.Unlock()
		if n == 1 {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("not a Hijacker")
				return
			}
			conn, bw, err := hj.Hijack()
			if err != nil {
				t.Errorf("Hijack: %v", err)
				return
			}
			_, _ = fmt.Fprintf(bw, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nETag: \"v2\"\r\n\r\n", len(full))
			_, _ = bw.Write(full[:half])
			_ = bw.Flush()
			_ = conn.Close()
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", half, len(full)-1, len(full)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(full[half:])
	}))
	defer srv.Close()

	client := newTestClient(t, []string{`^127\.0\.0\.1$`})
	dst := &bufDst{}
	res, err := client.Fetch(context.Background(), &Target{
		CanonicalHost: "127.0.0.1", URL: srv.URL, IfNoneMatch: `"v1"`, IfModifiedSince: fetchTestDate,
	}, dst)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if res.NotModified || dst.String() != string(full) {
		t.Errorf("NotModified=%t body %q, want false and %q", res.NotModified, dst.String(), full)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asks) != 2 {
		t.Fatalf("upstream requests = %d, want 2", len(asks))
	}
	if asks[0] != (seen{inm: `"v1"`, ims: fetchTestDate}) {
		t.Errorf("first request = %+v, want the caller's validators and no Range", asks[0])
	}
	if asks[1] != (seen{rng: fmt.Sprintf("bytes=%d-", half), ifRange: `"v2"`}) {
		t.Errorf("resumed request = %+v, want Range and If-Range of the new body only", asks[1])
	}
}
