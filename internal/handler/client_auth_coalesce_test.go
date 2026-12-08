package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/cache"
	"github.com/linsomniac/apt-cacher-ultra/internal/config"
	"github.com/linsomniac/apt-cacher-ultra/internal/simtest"
)

// Requests that wait on another request's download in a client-only scope:
// that download carried the other client's header, so upstream's refusal of
// it (401, 403) says nothing about the waiting client. The waiting request
// downloads once more, with its own header (serveCacheMiss, refusedShare).
// Everything else a download ends with stays shared.

const (
	authB = "Bearer second-good-token"
	authC = "Bearer third-good-token"
	authD = "Bearer fourth-good-token"
)

// holdDownloads makes u accept a check carrying one of accepted (200; any
// other is refused) and answer every download with answer, after the first
// download to arrive has signalled inGet and release has been closed.
func (u *authUpstream) holdDownloads(accepted []string, answer func(w http.ResponseWriter, r *http.Request)) (inGet <-chan struct{}, release chan struct{}) {
	in := make(chan struct{}, 1)
	release = make(chan struct{})
	u.setProbe(func(w http.ResponseWriter, r *http.Request) {
		if vals := r.Header.Values("Authorization"); len(vals) != 1 || !slices.Contains(accepted, vals[0]) {
			authRefuse(w)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	u.setDownload(func(w http.ResponseWriter, r *http.Request) {
		select {
		case in <- struct{}{}:
		default:
		}
		<-release
		answer(w, r)
	})
	return in, release
}

// serveTo answers a download carrying one of ok with u.body and refuses
// every other (401, challenges).
func (u *authUpstream) serveTo(ok ...string) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		if !slices.Contains(ok, r.Header.Get("Authorization")) {
			authRefuse(w)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(u.body)))
		_, _ = w.Write(u.body)
	}
}

// coalesced sends one GET of p per header: the first leads the download,
// which upstream holds until the others wait on its singleflight call
// (key); then upstream answers. The recorders are in the headers' order.
func coalesced(t *testing.T, h *Handler, up *authUpstream, key, p string, inGet <-chan struct{}, release chan struct{}, auths ...string) []*httptest.ResponseRecorder {
	t.Helper()
	var wg sync.WaitGroup
	recs := make([]*httptest.ResponseRecorder, len(auths))
	wg.Go(func() { recs[0] = authDo(h, up.req(http.MethodGet, p, auths[0])) })
	select {
	case <-inGet:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("the leader's download never reached upstream")
	}
	for i := 1; i < len(auths); i++ {
		wg.Go(func() { recs[i] = authDo(h, up.req(http.MethodGet, p, auths[i])) })
	}
	waitSFWaiters(t, h, key, len(auths)-1)
	close(release)
	wg.Wait()
	return recs
}

const hitKey = "https|127.0.0.1|" + hitPath

const retryLogMsg = "upstream_auth_refused_share_retry"

func wantRefused(t *testing.T, who string, up *authUpstream, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), string(up.body)) {
		t.Errorf("%s: status=%d body=%q, want upstream's 401", who, rec.Code, rec.Body.String())
	}
	if got := rec.Header().Values("WWW-Authenticate"); !slices.Equal(got, authChallenges) {
		t.Errorf("%s: WWW-Authenticate=%q, want %q", who, got, authChallenges)
	}
}

func wantServed(t *testing.T, who string, up *authUpstream, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusOK || rec.Body.String() != string(up.body) {
		t.Errorf("%s: status=%d body=%q, want the file", who, rec.Code, rec.Body.String())
	}
}

func downloadAuths(up *authUpstream) []string {
	var out []string
	for _, d := range up.downloads() {
		out = append(out, d.auth)
	}
	return out
}

// TestClientAuth_CoalescedLeaderRefused: the leader's download is refused
// (its credential was revoked after its check) while a follower with an
// accepted check waits on it. The leader gets upstream's 401; the follower
// downloads again with its own header and gets the file.
func TestClientAuth_CoalescedLeaderRefused(t *testing.T) {
	up := newAuthUpstream(t)
	inGet, release := up.holdDownloads([]string{goodAuth, authB}, up.serveTo(authB))
	h, logs := newAuthHandler(t, up, authHandlerOpts{})

	recs := coalesced(t, h, up, hitKey, hitPath, inGet, release, goodAuth, authB)

	wantRefused(t, "leader", up, recs[0])
	wantServed(t, "follower", up, recs[1])
	if got := recs[1].Header().Get(hdrXCache); got != cacheMiss {
		t.Errorf("follower: X-Cache=%q, want %q (its own download)", got, cacheMiss)
	}
	if heads := up.heads(); len(heads) != 2 {
		t.Errorf("HEADs=%+v, want one check per client", heads)
	}
	if got := downloadAuths(up); !slices.Equal(got, []string{goodAuth, authB}) {
		t.Errorf("download headers=%q, want the leader's, then the follower's own", got)
	}
	if n := len(logs.find(retryLogMsg)); n != 1 {
		t.Errorf("%d retry log lines, want 1", n)
	}
	if all := fmt.Sprint(logs.records()); strings.Contains(all, "good-token") {
		t.Errorf("a log line contains a client's credential: %s", all)
	}
	// The file is cached now: an accepted client gets a hit.
	rec := authDo(h, up.req(http.MethodGet, hitPath, authB))
	if rec.Code != http.StatusOK || rec.Header().Get(hdrXCache) != cacheHit {
		t.Errorf("afterwards: status=%d X-Cache=%q, want a 200 hit", rec.Code, rec.Header().Get(hdrXCache))
	}
}

// The same while the refused call is still in the singleflight map: its
// leader has woken the follower but not yet removed the entry. The
// follower's second download must be a new call, not the finished one read
// again.
func TestClientAuth_CoalescedLeaderRefusedInTheCleanupWindow(t *testing.T) {
	up := newAuthUpstream(t)
	followerGet := make(chan struct{})
	var once sync.Once
	serve := up.serveTo(authB)
	inGet, release := up.holdDownloads([]string{goodAuth, authB}, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == authB {
			once.Do(func() { close(followerGet) })
		}
		serve(w, r)
	})
	h, _ := newAuthHandler(t, up, authHandlerOpts{})
	// The leader stays in its cleanup window until the follower's own
	// download has reached upstream (bounded: a follower that never
	// downloads fails the assertions below instead of hanging).
	_, leave := holdFirstLeaderInCleanup(t)
	go func() {
		select {
		case <-followerGet:
		case <-time.After(5 * time.Second):
		}
		leave()
	}()

	recs := coalesced(t, h, up, hitKey, hitPath, inGet, release, goodAuth, authB)

	wantRefused(t, "leader", up, recs[0])
	wantServed(t, "follower", up, recs[1])
	if got := downloadAuths(up); !slices.Equal(got, []string{goodAuth, authB}) {
		t.Errorf("download headers=%q, want the leader's, then the follower's own", got)
	}
}

// A follower whose own download is refused too gets that refusal: upstream's
// answer to its own header.
func TestClientAuth_CoalescedRetryIsRefusedToo(t *testing.T) {
	up := newAuthUpstream(t)
	inGet, release := up.holdDownloads([]string{goodAuth, authB}, up.serveTo())
	h, _ := newAuthHandler(t, up, authHandlerOpts{})

	recs := coalesced(t, h, up, hitKey, hitPath, inGet, release, goodAuth, authB)

	wantRefused(t, "leader", up, recs[0])
	wantRefused(t, "follower", up, recs[1])
	if got := downloadAuths(up); !slices.Equal(got, []string{goodAuth, authB}) {
		t.Errorf("download headers=%q, want the leader's, then the follower's own", got)
	}
}

// Several followers: each gets the file, none through the leader's header.
// They coalesce again when they retry together, so there are at most as
// many further downloads as followers.
func TestClientAuth_CoalescedSeveralFollowersRetry(t *testing.T) {
	up := newAuthUpstream(t)
	followers := []string{authB, authC, authD}
	inGet, release := up.holdDownloads(append([]string{goodAuth}, followers...), up.serveTo(followers...))
	h, _ := newAuthHandler(t, up, authHandlerOpts{hostLimit: 8, checkLimit: 8})

	recs := coalesced(t, h, up, hitKey, hitPath, inGet, release, append([]string{goodAuth}, followers...)...)

	wantRefused(t, "leader", up, recs[0])
	for i, rec := range recs[1:] {
		wantServed(t, fmt.Sprintf("follower %d", i+1), up, rec)
	}
	got := downloadAuths(up)
	if len(got) < 2 || len(got) > 1+len(followers) || got[0] != goodAuth {
		t.Fatalf("download headers=%q, want the leader's, then 1 to %d by followers", got, len(followers))
	}
	for _, a := range got[1:] {
		if !slices.Contains(followers, a) {
			t.Errorf("a later download carried %q, want a follower's own header", a)
		}
	}
}

// What stays shared: a refusal in a scope where the download carries the
// cache's own credentials (it is the same for every client), a refusal
// outside a client_auth scope, and an answer that is no refusal.
func TestClientAuth_CoalescedResultsThatStayShared(t *testing.T) {
	notFound := func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }
	for _, tc := range []struct {
		name       string
		rule       func(t *testing.T) config.UpstreamAuthRule
		answer     func(w http.ResponseWriter, r *http.Request)
		wantStatus int
		wantAuth   string // the one download's header
	}{
		{"both switches, the cache's credentials refused", bothRule, authRefuse1, http.StatusUnauthorized, cacheAuth},
		{"client-only, 404", func(*testing.T) config.UpstreamAuthRule { return clientRule }, notFound, http.StatusNotFound, goodAuth},
		{"client-only, 500", func(*testing.T) config.UpstreamAuthRule { return clientRule },
			func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }, http.StatusBadGateway, goodAuth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newAuthUpstream(t)
			inGet, release := up.holdDownloads([]string{goodAuth, authB}, tc.answer)
			h, logs := newAuthHandler(t, up, authHandlerOpts{rules: []config.UpstreamAuthRule{tc.rule(t)}})

			recs := coalesced(t, h, up, hitKey, hitPath, inGet, release, goodAuth, authB)

			for i, rec := range recs {
				if rec.Code != tc.wantStatus {
					t.Errorf("client %d: status=%d, want %d", i, rec.Code, tc.wantStatus)
				}
			}
			got := downloadAuths(up)
			if len(got) == 0 || got[0] != tc.wantAuth || slices.Contains(got, authB) {
				t.Errorf("download headers=%q, want only downloads with %q: the follower must not download for itself", got, tc.wantAuth)
			}
			// A refusal and a 404 are not retried by the fetch client either
			// (a 500 is), so one download is all there may be.
			if tc.wantStatus != http.StatusBadGateway && len(got) != 1 {
				t.Errorf("%d downloads (%q), want 1", len(got), got)
			}
			if n := len(logs.find(retryLogMsg)); n != 0 {
				t.Errorf("%d retry log lines, want 0", n)
			}
		})
	}
}

// authRefuse1 is authRefuse as a download answer.
func authRefuse1(w http.ResponseWriter, _ *http.Request) { authRefuse(w) }

// A follower whose client left while it waited downloads nothing.
func TestClientAuth_CoalescedFollowerLeftIsNotRetried(t *testing.T) {
	up := newAuthUpstream(t)
	inGet, release := up.holdDownloads([]string{goodAuth, authB}, up.serveTo(authB))
	h, logs := newAuthHandler(t, up, authHandlerOpts{})

	var wg sync.WaitGroup
	wg.Go(func() { authDo(h, up.req(http.MethodGet, hitPath, goodAuth)) })
	select {
	case <-inGet:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("the leader's download never reached upstream")
	}
	ctx, cancel := context.WithCancel(context.Background())
	var follower *httptest.ResponseRecorder
	wg.Go(func() { follower = authDo(h, up.req(http.MethodGet, hitPath, authB).WithContext(ctx)) })
	waitSFWaiters(t, h, hitKey, 1)
	cancel()
	close(release)
	wg.Wait()

	if got := downloadAuths(up); !slices.Equal(got, []string{goodAuth}) {
		t.Errorf("download headers=%q, want the leader's only", got)
	}
	if follower.Code == http.StatusOK {
		t.Errorf("follower: status=%d, want no file for a client that left", follower.Code)
	}
	var outcomes []any
	for _, l := range logs.find("request") {
		outcomes = append(outcomes, l["outcome"])
	}
	if !slices.Contains(outcomes, any("client_canceled")) {
		t.Errorf("request outcomes=%v, want the follower's client_canceled", outcomes)
	}
}

// The recovery of a snapshot member (its pool file is gone): the leader's
// refused download is a 502 for the leader, as every failed recovery is;
// the follower recovers the member with its own header.
func TestClientAuth_CoalescedRecoveryLeaderRefused(t *testing.T) {
	up := newAuthUpstream(t)
	up.body = []byte("Package: hello\n")
	inGet, release := up.holdDownloads([]string{goodAuth, authB}, up.serveTo(authB))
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

	key := "snapshot:https|127.0.0.1|" + noblePackages + "|" + pk
	recs := coalesced(t, h, up, key, noblePackages, inGet, release, goodAuth, authB)

	if recs[0].Code != http.StatusBadGateway {
		t.Errorf("leader: status=%d, want 502 (a failed recovery)", recs[0].Code)
	}
	wantServed(t, "follower", up, recs[1])
	if got := downloadAuths(up); !slices.Equal(got, []string{goodAuth, authB}) {
		t.Errorf("download headers=%q, want the leader's, then the follower's own", got)
	}
}
