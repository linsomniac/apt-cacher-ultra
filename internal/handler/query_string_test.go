package handler

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// Issue #19: a request's query string is dropped. Ubuntu's release
// upgrader fetches ".../ReleaseAnnouncement?lang=<locale>" through the apt
// proxy and aborts the upgrade on any HTTP error; the cache used to answer
// 400. These tests drive the real handler against a real upstream server.

// announcementPath is the path the release upgrader asks for (from
// https://changelogs.ubuntu.com/meta-release-lts).
const announcementPath = "/ubuntu/dists/resolute-updates/main/dist-upgrader-all/current/ReleaseAnnouncement"

// TestServeHTTP_QueryStringIsNotSentUpstream: the request is served, and
// upstream is asked for the path alone.
func TestServeHTTP_QueryStringIsNotSentUpstream(t *testing.T) {
	body := []byte("= Welcome to Ubuntu 26.04 LTS =\n")
	var target atomic.Value // the upstream request line's target
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target.Store(r.RequestURI)
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	h := newTestHandler(t, nil, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, proxyReq("GET", srv.URL, announcementPath+"?lang=C"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %q, want 200", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != string(body) {
		t.Errorf("body = %q, want %q", rec.Body.String(), body)
	}
	if got := target.Load(); got != announcementPath {
		t.Errorf("upstream was asked for %v, want %q (the query is not sent)", got, announcementPath)
	}
}

// TestServeHTTP_QueryStringSharesItsPathsCacheEntry: whatever its query, a
// request reads and writes the one cache entry of its path. The
// announcement is a file the cache checks with upstream on every hit
// (revalidate_file.go), so the shared entry shows in what upstream is
// asked: one download, then the stored validator of that download, with
// no query, for each later request.
func TestServeHTTP_QueryStringSharesItsPathsCacheEntry(t *testing.T) {
	body := []byte("= Welcome to Ubuntu 26.04 LTS =\n")
	up, srv := newChangingUpstream(t, body)

	h := newTestHandler(t, nil, nil)
	steps := []struct {
		target string
		xCache string
	}{
		{announcementPath + "?lang=C", "MISS"},
		{announcementPath + "?lang=de_DE", "HIT"},
		{announcementPath, "HIT"},
	}
	for _, s := range steps {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, proxyReq("GET", srv.URL, s.target))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d body = %q, want 200", s.target, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("X-Cache"); got != s.xCache {
			t.Errorf("%s: X-Cache = %q, want %q", s.target, got, s.xCache)
		}
		if rec.Body.String() != string(body) {
			t.Errorf("%s: body = %q, want %q", s.target, rec.Body.String(), body)
		}
	}
	check := upstreamAsk{method: "GET", path: announcementPath, ifNoneMatch: `"v1"`, ifModifiedSince: v1Date, status: 304}
	wantAsks(t, up.asked(), upstreamAsk{method: "GET", path: announcementPath, status: 200}, check, check)
}
