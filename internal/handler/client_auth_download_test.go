package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/cache"
	"github.com/linsomniac/apt-cacher-ultra/internal/config"
	"github.com/linsomniac/apt-cacher-ultra/internal/metrics"
	"github.com/linsomniac/apt-cacher-ultra/internal/simtest"
)

// The request's own download in a client-only scope (a client_auth rule
// without credentials_file): the client's header goes on that download —
// a miss, a snapshot member's recovery, the conditional download of a
// cached copy — and nowhere else. Metadata of a suite without an adopted
// snapshot is asked about each time; package files stay cached; the
// by-hash pool fallback is closed to requests outside a checked scope.
// These tests reuse client_auth_test.go's TLS upstream rig.

// challenges are the WWW-Authenticate values refuse sends.
var challenges = []string{`Basic realm="a"`, `Bearer realm="b"`}

// refuse answers 401 with challenges.
func refuse(w http.ResponseWriter) {
	for _, c := range challenges {
		w.Header().Add("WWW-Authenticate", c)
	}
	w.WriteHeader(http.StatusUnauthorized)
}

// protectAll makes u protect every URL: a check (HEAD or Range GET) or a
// download without one of accepted is refused (401, challenges). A check
// that passes is answered 200; a download that passes is served by serve
// (nil: u.body).
func (u *authUpstream) protectAll(serve func(w http.ResponseWriter, r *http.Request), accepted ...string) {
	ok := func(r *http.Request) bool {
		vals := r.Header.Values("Authorization")
		return len(vals) == 1 && slices.Contains(accepted, vals[0])
	}
	u.setProbe(func(w http.ResponseWriter, r *http.Request) {
		if !ok(r) {
			refuse(w)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	u.setDownload(func(w http.ResponseWriter, r *http.Request) {
		if !ok(r) {
			refuse(w)
			return
		}
		if serve != nil {
			serve(w, r)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(u.body)))
		_, _ = w.Write(u.body)
	})
}

// versioned is upstream's copy of one file: a body and its ETag. A
// download whose If-None-Match names the ETag is answered 304.
type versioned struct {
	mu   sync.Mutex
	body []byte
	etag string
}

func (v *versioned) set(body, etag string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.body, v.etag = []byte(body), etag
}

func (v *versioned) serve(w http.ResponseWriter, r *http.Request) {
	v.mu.Lock()
	body, etag := v.body, v.etag
	v.mu.Unlock()
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	_, _ = w.Write(body)
}

// do serves r and returns the recorder.
func do(h *Handler, r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// waitSFWaiters waits until n requests wait on the singleflight call key.
func waitSFWaiters(t *testing.T, h *Handler, key string, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.sf.mu.Lock()
		got := 0
		if c := h.sf.calls[key]; c != nil {
			got = c.waiters
		}
		h.sf.mu.Unlock()
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d requests wait on %q, want %d", got, key, n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

const (
	noblePackages = "/dists/noble/main/binary-amd64/Packages"
	nobleInRel    = "/dists/noble/InRelease"
)

// TestClientAuth_MissUsesClientHeader: an accepted client's miss is
// downloaded with that client's header, and the file is cached.
func TestClientAuth_MissUsesClientHeader(t *testing.T) {
	up := newAuthUpstream(t)
	up.protectAll(nil, goodAuth)
	h, _ := newAuthHandler(t, up, authHandlerOpts{})

	rec := do(h, up.req(http.MethodGet, hitPath, goodAuth))
	if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != cacheMiss || rec.Body.String() != string(up.body) {
		t.Fatalf("miss: status=%d X-Cache=%q body=%q", rec.Code, rec.Header().Get(hdrXCache), rec.Body.String())
	}
	dl := up.downloads()
	if len(dl) != 1 || dl[0].auth != goodAuth {
		t.Fatalf("downloads=%+v, want one with the client's header", dl)
	}

	rec = do(h, up.req(http.MethodGet, hitPath, goodAuth))
	if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != cacheHit {
		t.Fatalf("again: status=%d X-Cache=%q, want a 200 hit", rec.Code, rec.Header().Get(hdrXCache))
	}
	if n := len(up.downloads()); n != 1 {
		t.Errorf("downloads=%d, want 1 (the file was cached)", n)
	}
}

// TestClientAuth_SnapshotMemberRecovery: a snapshot member whose pool blob
// is gone is downloaded again with the client's header.
func TestClientAuth_SnapshotMemberRecovery(t *testing.T) {
	up := newAuthUpstream(t)
	up.body = []byte("Package: hello\n")
	up.protectAll(nil, goodAuth)
	h, _ := newAuthHandler(t, up, authHandlerOpts{})

	inrel := writeBlob(t, h, simtest.ClearsignedFixture("InRelease"))
	pk := writeBlob(t, h, up.body)
	commitInlineSnapshot(t, h, "https", "127.0.0.1", "/dists/noble", inrel, []cache.SnapshotMember{
		{Path: "InRelease", BlobHash: inrel, DeclaredSHA256: inrel},
		{Path: "main/binary-amd64/Packages", BlobHash: pk, DeclaredSHA256: pk},
	}, nil)
	if err := os.Remove(h.cache.BlobPath(pk)); err != nil {
		t.Fatal(err)
	}

	rec := do(h, up.req(http.MethodGet, noblePackages, goodAuth))
	if rec.Code != http.StatusOK || rec.Body.String() != string(up.body) || rec.Header().Get(hdrXCache) != cacheMiss {
		t.Fatalf("status=%d X-Cache=%q body=%q, want the recovered member", rec.Code, rec.Header().Get(hdrXCache), rec.Body.String())
	}
	dl := up.downloads()
	if len(dl) != 1 || dl[0].auth != goodAuth || dl[0].path != noblePackages {
		t.Fatalf("downloads=%+v, want the recovery GET with the client's header", dl)
	}
}

// TestClientAuth_Coalesced: two accepted clients with different headers
// ask together while upstream holds the download: each is checked with its
// own header, one download is made (with the leader's), and both get the
// file.
func TestClientAuth_Coalesced(t *testing.T) {
	const authB = "Bearer second-good-token"
	up := newAuthUpstream(t)
	inGet := make(chan struct{}, 1)
	release := make(chan struct{})
	up.protectAll(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case inGet <- struct{}{}:
		default:
		}
		<-release
		w.Header().Set("Content-Length", fmt.Sprint(len(up.body)))
		_, _ = w.Write(up.body)
	}, goodAuth, authB)
	h, _ := newAuthHandler(t, up, authHandlerOpts{})

	var wg sync.WaitGroup
	recs := make([]*httptest.ResponseRecorder, 2)
	wg.Go(func() { recs[0] = do(h, up.req(http.MethodGet, hitPath, goodAuth)) })
	select {
	case <-inGet:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("A's download never reached upstream")
	}
	wg.Go(func() { recs[1] = do(h, up.req(http.MethodGet, hitPath, authB)) })
	waitSFWaiters(t, h, "https|127.0.0.1|"+hitPath, 1)
	close(release)
	wg.Wait()

	for i, rec := range recs {
		if rec.Code != http.StatusOK || rec.Body.String() != string(up.body) {
			t.Errorf("client %d: status=%d body=%q", i, rec.Code, rec.Body.String())
		}
	}
	heads := up.heads()
	if len(heads) != 2 || heads[0].auth != goodAuth || heads[1].auth != authB {
		t.Errorf("HEADs=%+v, want A's then B's, each with its own header", heads)
	}
	dl := up.downloads()
	if len(dl) != 1 || dl[0].auth != goodAuth {
		t.Errorf("downloads=%+v, want one with the leader's (A's) header", dl)
	}
}

// TestClientAuth_RevokedBetween (Review Focus 4): the check accepts the
// client, then the download is refused: the client gets upstream's 401
// with its WWW-Authenticate, nothing is cached, and a later accepted
// request downloads afresh.
func TestClientAuth_RevokedBetween(t *testing.T) {
	up := newAuthUpstream(t)
	var refuseNext atomic.Bool
	refuseNext.Store(true)
	up.protectAll(func(w http.ResponseWriter, _ *http.Request) {
		if refuseNext.CompareAndSwap(true, false) {
			refuse(w)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(up.body)))
		_, _ = w.Write(up.body)
	}, goodAuth)
	h, logs := newAuthHandler(t, up, authHandlerOpts{})

	rec := do(h, up.req(http.MethodGet, hitPath, goodAuth))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d, want 401", rec.Code)
	}
	if got := rec.Header().Values("WWW-Authenticate"); !slices.Equal(got, challenges) {
		t.Errorf("WWW-Authenticate=%q, want %q", got, challenges)
	}
	if strings.Contains(rec.Body.String(), string(up.body)) {
		t.Fatal("the refused download's client got the file")
	}
	if line := lastAuthLine(t, logs); line["outcome"] != "upstream_status" || line["auth_check"] != "allowed" || line["upstream_status"] != float64(401) {
		t.Errorf("line: outcome=%v auth_check=%v upstream_status=%v, want upstream_status allowed 401",
			line["outcome"], line["auth_check"], line["upstream_status"])
	}
	if _, err := h.cache.LookupURL(context.Background(), "https", "127.0.0.1", hitPath); !errors.Is(err, cache.ErrNotFound) {
		t.Fatalf("LookupURL after the refusal: %v, want not found", err)
	}

	rec = do(h, up.req(http.MethodGet, hitPath, goodAuth))
	if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != cacheMiss {
		t.Fatalf("later request: status=%d X-Cache=%q, want a 200 miss", rec.Code, rec.Header().Get(hdrXCache))
	}
	if n := len(up.downloads()); n != 2 {
		t.Errorf("downloads=%d, want 2 (a fresh GET)", n)
	}
}

// TestClientAuth_RevokedBetweenKeepsTheCachedMetadata: a refused
// conditional download of cached metadata is passed on and leaves the
// cached copy and its row as they were: a refusal in a scope means "this
// client may not", not "the file is gone". An accepted client then gets
// the cached copy after a 304.
func TestClientAuth_RevokedBetweenKeepsTheCachedMetadata(t *testing.T) {
	up := newAuthUpstream(t)
	v := &versioned{}
	v.set("Packages v1", `"v1"`)
	var refuseNext atomic.Bool
	up.protectAll(func(w http.ResponseWriter, r *http.Request) {
		if refuseNext.CompareAndSwap(true, false) {
			refuse(w)
			return
		}
		v.serve(w, r)
	}, goodAuth)
	h, _ := newAuthHandler(t, up, authHandlerOpts{})

	if rec := do(h, up.req(http.MethodGet, noblePackages, goodAuth)); rec.Code != http.StatusOK {
		t.Fatalf("prime: status=%d", rec.Code)
	}
	before, err := h.cache.LookupURL(context.Background(), "https", "127.0.0.1", noblePackages)
	if err != nil {
		t.Fatal(err)
	}

	refuseNext.Store(true)
	rec := do(h, up.req(http.MethodGet, noblePackages, goodAuth))
	if rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), "Packages v1") {
		t.Fatalf("refused: status=%d body=%q, want 401 without the cached copy", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Values("WWW-Authenticate"); !slices.Equal(got, challenges) {
		t.Errorf("WWW-Authenticate=%q, want %q", got, challenges)
	}
	after, err := h.cache.LookupURL(context.Background(), "https", "127.0.0.1", noblePackages)
	if err != nil {
		t.Fatalf("the row is gone after the refusal: %v", err)
	}
	if *after.BlobHash != *before.BlobHash || *after.UpstreamETag != *before.UpstreamETag || *after.LastFetchedAt != *before.LastFetchedAt {
		t.Errorf("row changed by the refusal: before %+v after %+v", before, after)
	}
	if ok, err := h.cache.BlobExists(*before.BlobHash); err != nil || !ok {
		t.Fatalf("cached blob gone after the refusal: %v %v", ok, err)
	}

	rec = do(h, up.req(http.MethodGet, noblePackages, goodAuth))
	if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != cacheHit || rec.Body.String() != "Packages v1" {
		t.Fatalf("accepted client: status=%d X-Cache=%q body=%q, want the cached copy", rec.Code, rec.Header().Get(hdrXCache), rec.Body.String())
	}
	dl := up.downloads()
	if last := dl[len(dl)-1]; last.inm != `"v1"` || last.auth != goodAuth {
		t.Errorf("last download %+v, want a conditional GET with the client's header", last)
	}
}

// TestClientAuth_OutOfScopeRefusalUnchanged: outside every client_auth
// scope a download's 401 is passed on as before, without upstream's
// WWW-Authenticate.
func TestClientAuth_OutOfScopeRefusalUnchanged(t *testing.T) {
	up := newAuthUpstream(t)
	up.setDownload(func(w http.ResponseWriter, _ *http.Request) { refuse(w) })
	h, logs := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{
		{Host: "127.0.0.1", PathPrefix: "/private/", ClientAuth: "upstream"},
	}})
	rec := do(h, up.req(http.MethodGet, "/public"+hitPath, goodAuth))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d, want upstream's 401", rec.Code)
	}
	if got := rec.Header().Values("WWW-Authenticate"); len(got) != 0 {
		t.Errorf("WWW-Authenticate=%q passed on outside a scope", got)
	}
	if line := lastAuthLine(t, logs); line["outcome"] != "upstream_status" {
		t.Errorf("outcome=%v, want upstream_status", line["outcome"])
	}
	if dl := up.downloads(); len(dl) != 1 || dl[0].hasAuth {
		t.Errorf("downloads=%+v, want one without the client's header", dl)
	}
}

// TestClientAuth_UnadoptedMetadataIsAskedEachTime: metadata of a suite
// without an adopted snapshot is answered from a conditional download sent
// with the client's header, every time: 304 serves the cached copy, a
// changed file is stored and served, and a client upstream refuses is
// refused by the check.
func TestClientAuth_UnadoptedMetadataIsAskedEachTime(t *testing.T) {
	for _, p := range []string{nobleInRel, noblePackages + ".gz"} {
		t.Run(p, func(t *testing.T) {
			up := newAuthUpstream(t)
			v := &versioned{}
			v.set("v1 of "+p, `"v1"`)
			up.protectAll(v.serve, goodAuth)
			h, logs := newAuthHandler(t, up, authHandlerOpts{})

			step := func(name, wantCache, wantBody, wantINM string) {
				t.Helper()
				before := len(up.downloads())
				rec := do(h, up.req(http.MethodGet, p, goodAuth))
				if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != wantCache || rec.Body.String() != wantBody {
					t.Fatalf("%s: status=%d X-Cache=%q body=%q, want 200 %s %q",
						name, rec.Code, rec.Header().Get(hdrXCache), rec.Body.String(), wantCache, wantBody)
				}
				dl := up.downloads()
				if len(dl) != before+1 {
					t.Fatalf("%s: downloads %d -> %d, want one", name, before, len(dl))
				}
				if last := dl[len(dl)-1]; last.auth != goodAuth || last.inm != wantINM {
					t.Errorf("%s: download %+v, want the client's header and If-None-Match %q", name, last, wantINM)
				}
			}
			step("miss", cacheMiss, "v1 of "+p, "")
			step("unchanged", cacheHit, "v1 of "+p, `"v1"`)
			v.set("v2 of "+p, `"v2"`)
			step("changed", cacheMiss, "v2 of "+p, `"v1"`)
			step("unchanged again", cacheHit, "v2 of "+p, `"v2"`)

			before := len(up.downloads())
			rec := do(h, up.req(http.MethodGet, p, badAuth))
			if rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), "v2 of") {
				t.Fatalf("refused client: status=%d body=%q, want 401", rec.Code, rec.Body.String())
			}
			if line := lastAuthLine(t, logs); line["outcome"] != "auth_denied" {
				t.Errorf("refused client: outcome=%v, want auth_denied (the check)", line["outcome"])
			}
			if n := len(up.downloads()); n != before {
				t.Errorf("refused client: downloads %d -> %d, want none", before, n)
			}
		})
	}
}

// TestClientAuth_AdoptedMetadataFromSnapshot: metadata of a suite with an
// adopted snapshot is served from the snapshot after the check: a HEAD,
// no GET.
func TestClientAuth_AdoptedMetadataFromSnapshot(t *testing.T) {
	up := newAuthUpstream(t)
	up.protectAll(nil, goodAuth)
	h, _ := newAuthHandler(t, up, authHandlerOpts{})
	inrelBody := simtest.ClearsignedFixture("InRelease")
	pkBody := []byte("Packages.gz bytes")
	inrel := writeBlob(t, h, inrelBody)
	pk := writeBlob(t, h, pkBody)
	id := commitInlineSnapshot(t, h, "https", "127.0.0.1", "/dists/noble", inrel, []cache.SnapshotMember{
		{Path: "InRelease", BlobHash: inrel, DeclaredSHA256: inrel},
		{Path: "main/binary-amd64/Packages.gz", BlobHash: pk, DeclaredSHA256: pk},
	}, nil)

	for p, body := range map[string][]byte{nobleInRel: inrelBody, noblePackages + ".gz": pkBody} {
		rec := do(h, up.req(http.MethodGet, p, goodAuth))
		if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != cacheHit || !bytes.Equal(rec.Body.Bytes(), body) ||
			rec.Header().Get(hdrXCacheSnapshot) != fmt.Sprint(id) {
			t.Errorf("%s: status=%d X-Cache=%q X-Cache-Snapshot=%q, want a 200 snapshot hit",
				p, rec.Code, rec.Header().Get(hdrXCache), rec.Header().Get(hdrXCacheSnapshot))
		}
	}
	if n := len(up.heads()); n != 2 {
		t.Errorf("HEADs=%d, want 2 (each request checked)", n)
	}
	if n := len(up.downloads()); n != 0 {
		t.Errorf("downloads=%d, want 0", n)
	}
}

// TestClientAuth_PackagesStayCached: a cached package file is served after
// the check: a HEAD, no GET.
func TestClientAuth_PackagesStayCached(t *testing.T) {
	up := newAuthUpstream(t)
	up.protectAll(nil, goodAuth)
	h, _ := newAuthHandler(t, up, authHandlerOpts{})
	if rec := do(h, up.req(http.MethodGet, hitPath, goodAuth)); rec.Code != http.StatusOK {
		t.Fatalf("prime: status=%d", rec.Code)
	}
	headsBefore, dlBefore := len(up.heads()), len(up.downloads())

	rec := do(h, up.req(http.MethodGet, hitPath, goodAuth))
	if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != cacheHit {
		t.Fatalf("hit: status=%d X-Cache=%q", rec.Code, rec.Header().Get(hdrXCache))
	}
	if n := len(up.heads()); n != headsBefore+1 {
		t.Errorf("HEADs %d -> %d, want one more", headsBefore, n)
	}
	if n := len(up.downloads()); n != dlBefore {
		t.Errorf("downloads %d -> %d, want none", dlBefore, n)
	}
}

// TestClientAuth_ByHashOutsideScope: on a host with a client_auth rule, a
// by-hash request outside every such scope does not get the pool
// fallback, so a checked scope's file cannot be fetched through an
// unchecked path by its hash. A checked by-hash request in the scope
// still does.
func TestClientAuth_ByHashOutsideScope(t *testing.T) {
	up := newAuthUpstream(t)
	secret := []byte("private Packages.gz bytes")
	// Upstream serves /private/ downloads to anyone (the check protects
	// them) and has nothing elsewhere.
	up.setDownload(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/private/") {
			w.Header().Set("Content-Length", fmt.Sprint(len(secret)))
			_, _ = w.Write(secret)
			return
		}
		http.NotFound(w, r)
	})
	h, _ := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{
		{Host: "127.0.0.1", PathPrefix: "/private/", ClientAuth: "upstream"},
	}})
	if rec := do(h, up.req(http.MethodGet, "/private"+noblePackages+".gz", goodAuth)); rec.Code != http.StatusOK {
		t.Fatalf("prime: status=%d", rec.Code)
	}
	hash := sha256Hex(secret)
	ctx := context.Background()
	for _, s := range []string{"/public/dists/noble", "/private/dists/noble"} {
		if err := h.cache.EnsureSuiteForTest(ctx, "https", "127.0.0.1", s); err != nil {
			t.Fatal(err)
		}
	}

	byHash := "/public/dists/noble/main/binary-amd64/by-hash/SHA256/" + hash
	dlBefore := len(up.downloads())
	rec := do(h, up.req(http.MethodGet, byHash))
	if bytes.Contains(rec.Body.Bytes(), secret) || rec.Header().Get(hdrXCache) == cacheHit {
		t.Fatalf("out of scope: status=%d X-Cache=%q: the protected file was served from the pool",
			rec.Code, rec.Header().Get(hdrXCache))
	}
	if rec.Code != http.StatusNotFound {
		t.Errorf("out of scope: status=%d, want upstream's 404 (the miss path)", rec.Code)
	}
	dl := up.downloads()
	if len(dl) != dlBefore+1 || dl[len(dl)-1].path != byHash {
		t.Errorf("out of scope: downloads=%+v, want one miss download of %s", dl[dlBefore:], byHash)
	}

	// In the scope the request is checked first, and then served from the
	// pool as before.
	inScope := "/private/dists/noble/main/binary-amd64/by-hash/SHA256/" + hash
	headsBefore, dlBefore := len(up.heads()), len(up.downloads())
	rec = do(h, up.req(http.MethodGet, inScope, goodAuth))
	if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != cacheHit || !bytes.Equal(rec.Body.Bytes(), secret) {
		t.Fatalf("in scope: status=%d X-Cache=%q, want a 200 pool hit", rec.Code, rec.Header().Get(hdrXCache))
	}
	if n := len(up.heads()); n != headsBefore+1 {
		t.Errorf("in scope: HEADs %d -> %d, want the check", headsBefore, n)
	}
	if n := len(up.downloads()); n != dlBefore {
		t.Errorf("in scope: downloads %d -> %d, want none", dlBefore, n)
	}
}

// TestNoRule_CopyToCheckUnchanged: without a rule set, metadata of an
// unadopted suite is served from the cache with no upstream request, as
// before.
func TestNoRule_CopyToCheckUnchanged(t *testing.T) {
	up := newAuthUpstream(t)
	up.setDownload(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte("bytes of " + r.URL.Path))
	})
	h, _ := newAuthHandler(t, up, authHandlerOpts{noSet: true})
	paths := []string{nobleInRel, noblePackages + ".gz"}
	for _, p := range paths {
		for i, want := range []string{cacheMiss, cacheHit} {
			rec := do(h, up.req(http.MethodGet, p, goodAuth))
			if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != want || rec.Body.String() != "bytes of "+p {
				t.Fatalf("%s request %d: status=%d X-Cache=%q body=%q, want 200 %s", p, i, rec.Code, rec.Header().Get(hdrXCache), rec.Body.String(), want)
			}
		}
	}
	reqs := up.requests()
	if len(reqs) != len(paths) {
		t.Fatalf("upstream saw %+v, want one GET per path", reqs)
	}
	for _, s := range reqs {
		if s.method != http.MethodGet || s.hasAuth || s.inm != "" {
			t.Errorf("upstream request %+v, want a plain GET without a header", s)
		}
	}
}

// TestClientAuth_DownloadNeverLogged extends TestClientCheck_NeverLogged to
// the request's own download: the credential appears in no log line (at
// debug level) and no metric, after a miss and after a refused download.
func TestClientAuth_DownloadNeverLogged(t *testing.T) {
	const secret = "s3cr3t-download-T0KEN"
	auth := "Bearer " + secret
	up := newAuthUpstream(t)
	up.protectAll(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "refused") {
			refuse(w)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(up.body)))
		_, _ = w.Write(up.body)
	}, auth)
	h, logs := newAuthHandler(t, up, authHandlerOpts{logLevel: slog.LevelDebug})

	if rec := do(h, up.req(http.MethodGet, hitPath, auth)); rec.Code != http.StatusOK {
		t.Fatalf("miss: status=%d", rec.Code)
	}
	if rec := do(h, up.req(http.MethodGet, "/pool/main/r/refused/refused_1_amd64.deb", auth)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("refused download: status=%d, want 401", rec.Code)
	}
	dl := up.downloads()
	if len(dl) != 2 || dl[0].auth != auth || dl[1].auth != auth {
		t.Fatalf("downloads=%+v, want two carrying the client's header", dl)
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
	var m bytes.Buffer
	metrics.Default.Render(&m)
	if strings.Contains(m.String(), secret) {
		t.Fatal("the credential is in a metric")
	}
}
