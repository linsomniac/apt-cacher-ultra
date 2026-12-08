package freshness

// [[upstream_auth]] in the freshness machinery: inside a rule's scope a 401
// or 403 to the cache's own request means "needs credentials" — unknown,
// the check fails, nothing is deleted, recorded or changed — and the hot
// prefetch warms no package of a client-only scope. Out of every scope each
// result is today's.

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/cache"
	"github.com/linsomniac/apt-cacher-ultra/internal/config"
	"github.com/linsomniac/apt-cacher-ultra/internal/fetch"
	"github.com/linsomniac/apt-cacher-ultra/internal/hostsem"
	"github.com/linsomniac/apt-cacher-ultra/internal/metrics"
	"github.com/linsomniac/apt-cacher-ultra/internal/observability"
	"github.com/linsomniac/apt-cacher-ultra/internal/simtest"
	"github.com/linsomniac/apt-cacher-ultra/internal/upstreamauth"
	"github.com/linsomniac/apt-cacher-ultra/internal/wallclock"
)

// authSet builds an [[upstream_auth]] rule set from hand-built rules in
// their normalised forms.
func authSet(t *testing.T, rules ...config.UpstreamAuthRule) *upstreamauth.Set {
	t.Helper()
	s, err := upstreamauth.New(rules)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// clientOnlyRule is a client_auth rule without credentials_file for host
// and prefix: the cache has no credential of its own there.
func clientOnlyRule(host, prefix string) config.UpstreamAuthRule {
	return config.UpstreamAuthRule{Host: host, PathPrefix: prefix, ClientAuth: "upstream"}
}

// Final review F3: with no rule for the suite's host (the daemon's empty
// Set included) the two per-entry [[upstream_auth]] lookups of the
// freshness machinery return at once: no URL is parsed, nothing is
// allocated, and the answers are unchanged (nil; the hot set as it is).
func TestAuthLookups_NoRuleIsFree(t *testing.T) {
	suite := SuiteRef{CanonicalScheme: "https", CanonicalHost: "archive.example", SuitePath: "/r/dists/x"}
	raw := "https://archive.example/r/pool/main/h/hello/hello_1.0_amd64.deb"
	hot := []hotSetEntry{{path: "/r/pool/main/h/hello/hello_1.0_amd64.deb", upstreamURL: raw}}
	for name, set := range map[string]*upstreamauth.Set{
		"empty set":             authSet(t),
		"a rule for other host": authSet(t, clientOnlyRule("other.example", "/")),
	} {
		if r := matchAuthRule(set, suite, raw); r != nil {
			t.Errorf("%s: matchAuthRule = %+v, want nil", name, r)
		}
		if n := testing.AllocsPerRun(100, func() { _ = matchAuthRule(set, suite, raw) }); n != 0 {
			t.Errorf("%s: matchAuthRule allocates %v times, want 0", name, n)
		}
		a := &Adopter{upstreamAuth: set}
		if got := a.warmableHotSet(context.Background(), suite, 1, hot); len(got) != 1 || &got[0] != &hot[0] {
			t.Errorf("%s: warmableHotSet = %+v, want the hot set as it is", name, got)
		}
		if n := testing.AllocsPerRun(100, func() { _ = a.warmableHotSet(context.Background(), suite, 1, hot) }); n != 0 {
			t.Errorf("%s: warmableHotSet allocates %v times, want 0", name, n)
		}
	}
	// A rule for the host still answers (the early return is per host).
	set := authSet(t, clientOnlyRule("archive.example", "/r/"))
	if r := matchAuthRule(set, suite, raw); r == nil || !r.ClientOnly() {
		t.Errorf("rule for the host: matchAuthRule = %+v, want the client-only rule", r)
	}
	if got := (&Adopter{upstreamAuth: set, logger: discardLogger()}).warmableHotSet(context.Background(), suite, 1, hot); len(got) != 0 {
		t.Errorf("rule for the host: warmableHotSet = %+v, want the package dropped", got)
	}
}

// authRejectedTotal reads acu_upstream_auth_rejected_total for host.
func authRejectedTotal(t *testing.T, host string) float64 {
	t.Helper()
	var buf bytes.Buffer
	metrics.Default.Render(&buf)
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.HasPrefix(line, "acu_upstream_auth_rejected_total{") && strings.Contains(line, `host="`+host+`"`) {
			v, err := strconv.ParseFloat(line[strings.LastIndexByte(line, ' ')+1:], 64)
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
	}
	return 0
}

// hotPrefetchTotalFor reads acu_hot_prefetch_total for outcome and host.
func hotPrefetchTotalFor(t *testing.T, outcome, host string) float64 {
	t.Helper()
	var buf bytes.Buffer
	metrics.Default.Render(&buf)
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.HasPrefix(line, "acu_hot_prefetch_total{") && strings.Contains(line, `outcome="`+outcome+`"`) &&
			strings.Contains(line, `host="`+host+`"`) {
			v, err := strconv.ParseFloat(line[strings.LastIndexByte(line, ' ')+1:], 64)
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
	}
	return 0
}

// classify with a rule: 401 and 403 are unknown and need credentials;
// with no rule they are absent, as they always were; a 404 is absent
// either way (the accepted limit: a scope cannot tell a missing file from
// one hidden behind a 404).
func TestClassify_NeedsCredentials(t *testing.T) {
	pass := func([]byte) bool { return true }
	rule := authSet(t, clientOnlyRule("h", "/r/")).Match("https", "h", "/r/dists/x/InRelease")
	if rule == nil {
		t.Fatal("setup: the rule does not match")
	}
	for _, code := range []int{401, 403} {
		err := &fetch.StatusError{Code: code}
		o := classify(nil, err, pass, false, rule)
		if o.class != classUnknown || o.status != code || !o.needsCredentials {
			t.Errorf("%d with a rule: class %v status %d needsCredentials %v; want unknown, %d, true",
				code, o.class, o.status, o.needsCredentials, code)
		}
		if !errors.Is(o.err, ErrNeedsCredentials) {
			t.Errorf("%d with a rule: err %v does not wrap ErrNeedsCredentials", code, o.err)
		}
		if o.authDenied() {
			t.Errorf("%d with a rule: authDenied = true, want false", code)
		}
		o = classify(nil, err, pass, false, nil)
		if o.class != classAbsent || !o.authDenied() || o.needsCredentials {
			t.Errorf("%d without a rule: class %v authDenied %v needsCredentials %v; want absent, true, false",
				code, o.class, o.authDenied(), o.needsCredentials)
		}
	}
	o := classify(nil, &fetch.StatusError{Code: 404}, pass, false, rule)
	if o.class != classAbsent || o.needsCredentials {
		t.Errorf("404 with a rule: class %v needsCredentials %v; want absent, false", o.class, o.needsCredentials)
	}
}

// An adopted suite in scope whose InRelease now answers 401: the check
// fails (the streak grows), the snapshot stays current, nothing is
// recorded as anchor_absent, the rule remembers the rejection, the counter
// counts each one and the WARN is logged once a minute.
func TestCheck_NeedsCredentials_AdoptedSuite(t *testing.T) {
	set := authSet(t, clientOnlyRule(rigHost, "/r/"))
	rule := set.Match("https", rigHost, rigSuite+"/InRelease")
	r := newRetryRigOn(t, 0, "https", set)
	anchor := rigURLOn("https", rigAnchorURL)
	r.up.setAt(anchor, r.release("base", 0))
	r.check()
	snap := r.row().CurrentSnapshotID
	if snap == nil {
		t.Fatal("setup: base content not adopted")
	}
	r.up.setFail(anchor, &fetch.StatusError{Code: 401})
	before := authRejectedTotal(t, rigHost)
	for i := int64(1); i <= 2; i++ {
		r.clock.advance(time.Minute)
		r.check()
		row := r.row()
		if row.CheckFailCount != i {
			t.Fatalf("check %d: streak %d, want %d (a failed check)", i, row.CheckFailCount, i)
		}
		if row.CurrentSnapshotID == nil || *row.CurrentSnapshotID != *snap {
			t.Fatalf("check %d: current snapshot %v, want %d unchanged", i, row.CurrentSnapshotID, *snap)
		}
		if row.AdoptionFailCount != 0 || row.AdoptionFailReason != nil {
			t.Fatalf("check %d: record %q/%d, want none", i, strOf(row.AdoptionFailReason), row.AdoptionFailCount)
		}
	}
	for _, ev := range r.events("freshness_check") {
		if ev["result"] == "anchor_absent" {
			t.Fatalf("a check ended anchor_absent: %v", ev)
		}
	}
	if st := rule.Status(); st.LastRejectedAt == nil {
		t.Fatal("the rule's LastRejectedAt is not set")
	}
	if got := authRejectedTotal(t, rigHost) - before; got != 2 {
		t.Fatalf("acu_upstream_auth_rejected_total grew by %v, want 2", got)
	}
	warns := r.events("upstream_auth_needs_credentials")
	if len(warns) != 1 {
		t.Fatalf("%d upstream_auth_needs_credentials lines for two checks inside a minute, want 1", len(warns))
	}
	w := warns[0]
	if w["level"] != "WARN" || w["canonical_host"] != rigHost || w["path_prefix"] != "/r/" || w["suite_path"] != rigSuite ||
		w["upstream_status"] != float64(401) || w["have_credentials"] != false {
		t.Fatalf("WARN line %v", w)
	}
}

// The same upstream out of every scope — no rules, or a rule for another
// prefix — gives today's result: the current anchor is absent
// (TestCheck_CurrentAnchorClassification's "anchor_absent", streak 0), and
// nothing is counted or logged as needing credentials.
func TestCheck_NeedsCredentials_OutOfScopeUnchanged(t *testing.T) {
	for name, set := range map[string]*upstreamauth.Set{
		"no rules":             nil,
		"another prefix":       authSet(t, clientOnlyRule(rigHost, "/other/")),
		"another host's scope": authSet(t, clientOnlyRule("other.example", "/r/")),
	} {
		t.Run(name, func(t *testing.T) {
			r := newRetryRigOn(t, 0, "https", set)
			anchor := rigURLOn("https", rigAnchorURL)
			r.up.setAt(anchor, r.release("base", 0))
			r.check()
			if r.row().CurrentSnapshotID == nil {
				t.Fatal("setup: base content not adopted")
			}
			r.up.setFail(anchor, &fetch.StatusError{Code: 401})
			before := authRejectedTotal(t, rigHost)
			r.clock.advance(time.Minute)
			r.check()
			row := r.row()
			if lastResult(r) != "anchor_absent" || row.CheckFailCount != 0 {
				t.Fatalf("result %q streak %d, want anchor_absent and 0", lastResult(r), row.CheckFailCount)
			}
			if got := authRejectedTotal(t, rigHost) - before; got != 0 {
				t.Fatalf("acu_upstream_auth_rejected_total grew by %v out of scope", got)
			}
			if n := len(r.events("upstream_auth_needs_credentials")); n != 0 {
				t.Fatalf("%d upstream_auth_needs_credentials lines out of scope", n)
			}
		})
	}
}

// A flat suite in scope with a cached InRelease that now answers 401
// while its index answers 200: the anchor row stays (the check fails).
// Without the rule the row is deleted — ruling PG-28's 401 beside a
// content answer, today's behaviour.
func TestAnchorless_NeedsCredentials_NoDelete(t *testing.T) {
	pk := gzBody("v1")
	for _, tc := range []struct {
		name   string
		set    *upstreamauth.Set
		kept   bool
		result string
	}{
		{"in scope", authSet(t, clientOnlyRule(flatRigHost, "/fury/")), true, "failed"},
		{"no rules", nil, false, "anchorless_refreshed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newFlatRigOn(t, "/fury", "https", tc.set)
			fetched := wallclock.Unix() - 3600
			r.cacheRow("Packages.gz", pk, 1, fetched, rigETag(pk))
			r.cacheRow("InRelease", []byte("<html>junk</html>"), 1, fetched, "")
			r.up.setAt(r.url("Packages.gz"), gzBody("v2"))
			r.up.setFail(r.url("InRelease"), &fetch.StatusError{Code: 401})
			r.check()
			if got := r.lastResult(); got != tc.result {
				t.Fatalf("result %q, want %q", got, tc.result)
			}
			if kept := r.lookup("InRelease") != nil; kept != tc.kept {
				t.Fatalf("InRelease row kept = %v, want %v", kept, tc.kept)
			}
		})
	}
}

// A never-adopted suite in scope whose probes answer 401: the check fails
// and nothing is recorded — not anchor_absent, not an unsigned refusal.
// Without the rule the same answers record what they record today.
func TestFirstAdoption_NeedsCredentials(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(r *retryRig)
		today   string // the record without a rule
	}{
		{"every probe 401", func(r *retryRig) {
			for _, u := range []string{rigAnchorURL, rigReleaseURL, rigReleaseGPGURL} {
				r.up.setFail(rigURLOn("https", u), &fetch.StatusError{Code: 401})
			}
		}, cache.ReasonAnchorAbsent},
		{"Release.gpg 401 behind a Release", func(r *retryRig) {
			r.up.setAt(rigURLOn("https", rigReleaseURL), r.releaseText("v1", 0))
			r.up.setFail(rigURLOn("https", rigReleaseGPGURL), &fetch.StatusError{Code: 401})
		}, cache.ReasonUnsignedDisabled},
	} {
		t.Run(tc.name+", in scope", func(t *testing.T) {
			r := newRetryRigOn(t, 0, "https", authSet(t, clientOnlyRule(rigHost, "/r/")))
			tc.prepare(r)
			r.check()
			row := r.row()
			if row.CheckFailCount != 1 || row.CurrentSnapshotID != nil || row.LastSuccessAt != nil {
				t.Fatalf("row %+v, want a failed check: streak 1, nothing adopted, no success", row)
			}
			if row.AdoptionFailCount != 0 || row.AdoptionFailReason != nil {
				t.Fatalf("record %q/%d, want none", strOf(row.AdoptionFailReason), row.AdoptionFailCount)
			}
		})
		t.Run(tc.name+", no rules", func(t *testing.T) {
			r := newRetryRigOn(t, 0, "https", nil)
			tc.prepare(r)
			r.check()
			if got := strOf(r.row().AdoptionFailReason); got != tc.today {
				t.Fatalf("record %q, want %q (today's)", got, tc.today)
			}
		})
	}
}

// The hot prefetch sends no request for a package of a client-only scope
// (the cache has no credential of its own there) and counts no failure; a
// scope whose rule has credentials_file set is warmed as before.
func TestHotPrefetch_SkipsClientOnlyScope(t *testing.T) {
	creds := filepath.Join(t.TempDir(), "credentials")
	if err := os.WriteFile(creds, []byte("machine archive.example login u password p\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		rule      config.UpstreamAuthRule
		requested bool
	}{
		{"client-only scope", clientOnlyRule("archive.example", "/pool/"), false},
		{"scope with credentials_file", config.UpstreamAuthRule{Host: "archive.example", PathPrefix: "/pool/",
			ClientAuth: "none", CredentialsFile: creds}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHotPrefetchFixtureOn(t, 5*time.Second, "https", authSet(t, tc.rule))
			f.fetcher.setBody(f.debUpstreamURL, []byte("new deb bytes v2"))
			logs := &lockedBuffer{}
			f.adopter.logger = slog.New(slog.NewJSONHandler(logs, nil))
			failedBefore := hotPrefetchTotalFor(t, "deb_failed", "archive.example")

			rows, stats := f.adopter.runHotPrefetch(context.Background(), f.suite, f.candidate, f.candidatePackageHashes, nil)
			f.fetcher.mu.Lock()
			calls := f.fetcher.calls
			f.fetcher.mu.Unlock()
			if tc.requested {
				if calls != 1 || stats.fetched != 1 || len(rows) != 1 {
					t.Fatalf("calls %d, stats %+v, rows %d; want the package fetched", calls, stats, len(rows))
				}
				return
			}
			if calls != 0 || len(rows) != 0 {
				t.Fatalf("calls %d, rows %d; want no request and no row", calls, len(rows))
			}
			if stats.failed != 0 || stats.mismatched != 0 || stats.unattempted != 0 {
				t.Fatalf("stats %+v, want no failure", stats)
			}
			if got := hotPrefetchTotalFor(t, "deb_failed", "archive.example") - failedBefore; got != 0 {
				t.Fatalf("deb_failed counted %v, want 0", got)
			}
			if n := len(logRecords(t, logs, "hot_prefetch_deb_failed")); n != 0 {
				t.Fatalf("%d hot_prefetch_deb_failed lines, want 0", n)
			}
		})
	}
}

// adoptDetachedOn is adoptDetached for a rig of any scheme: the suite's
// current snapshot is a "base" Release + Release.gpg pair.
func adoptDetachedOn(r *retryRig) {
	r.t.Helper()
	ctx := context.Background()
	if err := r.cache.EvictURLPath(ctx, r.scheme, rigHost, rigSuite+"/InRelease"); err != nil {
		r.t.Fatal(err)
	}
	other := hashOf([]byte("stale Release.gpg"))
	if err := r.cache.PutBlob(ctx, other, 1); err != nil {
		r.t.Fatal(err)
	}
	for path, h := range map[string]string{rigSuite + "/Release": testHex64, rigSuite + "/Release.gpg": other} {
		if err := r.cache.PutURLPath(ctx, cache.URLPath{CanonicalScheme: r.scheme, CanonicalHost: rigHost, Path: path,
			BlobHash: &h, UpstreamURL: r.scheme + "://" + rigHost + path, IsMetadata: true, RequestCount: 1}); err != nil {
			r.t.Fatal(err)
		}
	}
	r.up.setAt(rigURLOn(r.scheme, rigReleaseURL), r.releaseText("base", 0))
	r.up.setAt(rigURLOn(r.scheme, rigReleaseGPGURL), armoredSig("base sig"))
	r.check()
	if snap := r.currentSnapshot(); snap == nil || snap.Form != cache.FormDetached {
		r.t.Fatalf("rig: base pair not adopted: %+v", snap)
	}
}

// adoptUnsignedOn is adoptUnsigned for a rig of any scheme.
func adoptUnsignedOn(r *retryRig) {
	r.t.Helper()
	r.adopter.adoptUnsigned = true
	rel := r.releaseText("base", 0)
	r.up.setAt(rigURLOn(r.scheme, rigReleaseURL), rel)
	if err := r.adopter.RunUnsigned(context.Background(), SuiteRef{CanonicalScheme: r.scheme, CanonicalHost: rigHost,
		SuitePath: rigSuite}, rel, "", ""); err != nil {
		r.t.Fatal(err)
	}
	if snap := r.currentSnapshot(); snap == nil || snap.Form != cache.FormUnsigned {
		r.t.Fatalf("rig: unsigned base not adopted: %+v", snap)
	}
}

// Every form's own request of an adopted suite: inside a scope its 401 is
// no absence — the detached Release and the unsigned Release fail the
// check, a changed Release whose Release.gpg answers 401 waits ("changed",
// as for any unanswered signature) — and nothing is recorded; without a
// rule each is today's anchor_absent.
func TestCheck_NeedsCredentials_EveryForm(t *testing.T) {
	for _, tc := range []struct {
		name    string
		adopt   func(r *retryRig)
		refuse  func(r *retryRig)
		inScope string // the result in scope; "failed" for a failed check
	}{
		{"detached Release", adoptDetachedOn, func(r *retryRig) {
			r.up.setFail(rigURLOn("https", rigReleaseURL), &fetch.StatusError{Code: 401})
		}, "failed"},
		{"Release.gpg of a changed Release", adoptDetachedOn, func(r *retryRig) {
			r.up.setAt(rigURLOn("https", rigReleaseURL), r.releaseText("v2", 0))
			r.up.setFail(rigURLOn("https", rigReleaseGPGURL), &fetch.StatusError{Code: 403})
		}, "changed"},
		{"unsigned Release", adoptUnsignedOn, func(r *retryRig) {
			r.up.setFail(rigURLOn("https", rigReleaseURL), &fetch.StatusError{Code: 401})
		}, "failed"},
	} {
		for _, scoped := range []bool{true, false} {
			name := tc.name + ", no rules"
			var set *upstreamauth.Set
			if scoped {
				name, set = tc.name+", in scope", authSet(t, clientOnlyRule(rigHost, "/r/"))
			}
			t.Run(name, func(t *testing.T) {
				r := newRetryRigOn(t, 0, "https", set)
				tc.adopt(r)
				snap := r.row().CurrentSnapshotID
				tc.refuse(r)
				r.clock.advance(time.Minute)
				r.check()
				row := r.row()
				if !scoped {
					if lastResult(r) != "anchor_absent" || row.CheckFailCount != 0 {
						t.Fatalf("result %q streak %d, want anchor_absent and 0 (today's)", lastResult(r), row.CheckFailCount)
					}
					return
				}
				switch tc.inScope {
				case "failed":
					if row.CheckFailCount != 1 {
						t.Fatalf("streak %d, want 1 (a failed check)", row.CheckFailCount)
					}
				default:
					if lastResult(r) != tc.inScope || row.CheckFailCount != 0 {
						t.Fatalf("result %q streak %d, want %s and 0", lastResult(r), row.CheckFailCount, tc.inScope)
					}
				}
				if row.CurrentSnapshotID == nil || *row.CurrentSnapshotID != *snap {
					t.Fatalf("current snapshot %v, want %d unchanged", row.CurrentSnapshotID, *snap)
				}
				if row.AdoptionFailCount != 0 || row.AdoptionFailReason != nil {
					t.Fatalf("record %q/%d, want none", strOf(row.AdoptionFailReason), row.AdoptionFailCount)
				}
				if n := len(r.events("upstream_auth_needs_credentials")); n != 1 {
					t.Fatalf("%d upstream_auth_needs_credentials lines, want 1", n)
				}
			})
		}
	}
}

// The cache's own credentials (credentials_file, Task 12) on the freshness
// machinery's requests, end to end through a real fetch client: the rule
// set is the client's Authorizer, as main.go wires it. The upstream is an
// https repository at example.com (httptest's certificate names it) that
// protects everything; the freshness and adoption code build URLs without
// a port, so the client reaches it through an upstream proxy that tunnels
// every CONNECT there.

const (
	credsHost  = "example.com"
	credsUser  = "cache-user"
	credsPass  = "cache-pass"
	credsSuite = "/r/dists/x"
)

// credsSeen is one request the protected upstream answered.
type credsSeen struct {
	method, path, auth string
	status             int
}

// credsUpstream is the protected repository: a request without Basic
// credsUser:credsPass is 401 with a challenge. Generation n of suite
// credsSuite declares hello_n.0, so a new generation has a changed package,
// which is what a hot prefetch warms.
type credsUpstream struct {
	srv *httptest.Server

	mu       sync.Mutex
	seen     []credsSeen
	release  []byte
	packages []byte
}

func credsDebPath(n int) string { return fmt.Sprintf("/r/pool/main/h/hello/hello_%d.0_amd64.deb", n) }

func credsDebBody(n int) []byte { return bytes.Repeat([]byte(fmt.Sprintf("deb v%d ", n)), 50) }

// publish makes generation n current.
func (u *credsUpstream) publish(n int) {
	body := credsDebBody(n)
	pkgs := []byte(fmt.Sprintf("Package: hello\nVersion: %d.0\nArchitecture: amd64\nFilename: %s\nSize: %d\nSHA256: %s\n\n",
		n, strings.TrimPrefix(credsDebPath(n), "/r/"), len(body), hashOf(body)))
	rel := simtest.ClearsignedFixture(string(datedRelease(fmt.Sprintf("generation %d", n), 0,
		map[string][]byte{"main/binary-amd64/Packages": pkgs})))
	u.mu.Lock()
	u.release, u.packages = rel, pkgs
	u.mu.Unlock()
}

func (u *credsUpstream) requests() []credsSeen {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]credsSeen(nil), u.seen...)
}

func newCredsUpstream(t *testing.T) *credsUpstream {
	t.Helper()
	u := &credsUpstream{}
	u.publish(1)
	u.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		release, packages := u.release, u.packages
		u.mu.Unlock()
		var body []byte
		status := http.StatusNotFound
		switch r.URL.Path {
		case credsSuite + "/InRelease":
			body, status = release, http.StatusOK
		case credsSuite + "/main/binary-amd64/Packages":
			body, status = packages, http.StatusOK
		case credsDebPath(1):
			body, status = credsDebBody(1), http.StatusOK
		case credsDebPath(2):
			body, status = credsDebBody(2), http.StatusOK
		}
		if user, pass, ok := r.BasicAuth(); !ok || user != credsUser || pass != credsPass {
			status = http.StatusUnauthorized
		}
		u.mu.Lock()
		u.seen = append(u.seen, credsSeen{r.Method, r.URL.Path, r.Header.Get("Authorization"), status})
		u.mu.Unlock()
		switch status {
		case http.StatusOK:
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = w.Write(body)
		case http.StatusUnauthorized:
			w.Header().Set("WWW-Authenticate", `Basic realm="repo"`)
			http.Error(w, "unauthorized", status)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(u.srv.Close)
	return u
}

// newCredsTunnel starts an HTTP CONNECT proxy that connects every tunnel to
// dest, whatever the CONNECT names, and returns its URL.
func newCredsTunnel(t *testing.T, dest string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
			return
		}
		out, err := net.Dial("tcp", dest)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		in, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			_ = out.Close()
			return
		}
		_, _ = io.WriteString(in, "HTTP/1.1 200 Connection established\r\n\r\n")
		go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
		_, _ = io.Copy(in, out)
		_ = in.Close()
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// credsRig wires a real cache, fetch client, Adopter and Checker for suite
// credsSuite on credsHost (https), inside a credentials-only rule whose
// file holds credsUser and password. Its stale InRelease anchor makes any
// served InRelease "changed". The clock starts at rigStart.
type credsRig struct {
	t       *testing.T
	up      *credsUpstream
	cache   *cache.Cache
	checker *Checker
	clock   *rigClock
	logs    *lockedBuffer
	rule    *upstreamauth.Rule
}

func newCredsRig(t *testing.T, password string) *credsRig {
	t.Helper()
	ctx := context.Background()
	up := newCredsUpstream(t)
	tunnel := newCredsTunnel(t, up.srv.Listener.Addr().String())

	credsFile := filepath.Join(t.TempDir(), "auth.conf")
	if err := os.WriteFile(credsFile, []byte("machine "+credsHost+" login "+credsUser+" password "+password+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	set := authSet(t, config.UpstreamAuthRule{Host: credsHost, PathPrefix: "/", ClientAuth: "none", CredentialsFile: credsFile})

	pool := x509.NewCertPool()
	pool.AddCert(up.srv.Certificate())
	restore := fetch.SetRootCAsForTest(pool)
	fc, err := fetch.New(fetch.Options{
		Proxy:            tunnel,
		ConnectTimeout:   2 * time.Second,
		TotalTimeout:     10 * time.Second,
		AllowedHostRegex: []string{`^example\.com$`},
		Authorizer:       set,
		Logger:           discardLogger(),
	})
	restore() // the seam is read at construction
	if err != nil {
		t.Fatal(err)
	}

	c, err := cache.Open(ctx, t.TempDir(), discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	stale := testHex64
	if err := c.PutBlob(ctx, stale, 1); err != nil {
		t.Fatal(err)
	}
	if err := c.PutURLPath(ctx, cache.URLPath{CanonicalScheme: "https", CanonicalHost: credsHost, Path: credsSuite + "/InRelease",
		BlobHash: &stale, UpstreamURL: "https://" + credsHost + credsSuite + "/InRelease", IsMetadata: true, RequestCount: 1}); err != nil {
		t.Fatal(err)
	}
	interest := int64(rigStart)
	if err := c.SeedSuiteForTest(ctx, cache.SuiteFreshness{CanonicalScheme: "https", CanonicalHost: credsHost, SuitePath: credsSuite,
		LastRequestedAt: &interest}); err != nil {
		t.Fatal(err)
	}

	r := &credsRig{t: t, up: up, cache: c, clock: &rigClock{t: time.Unix(rigStart, 0)}, logs: &lockedBuffer{},
		rule: set.Match("https", credsHost, credsSuite+"/InRelease")}
	logger := slog.New(slog.NewJSONHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ad, err := NewAdopter(AdoptionConfig{Cache: c, Fetcher: fc, Verifier: passThroughVerifier{},
		HostLimiter: hostsem.New(8), MaxConcurrent: 2, UpstreamAuth: set,
		HotPackagesWindow: 24 * time.Hour, HotPrefetchBudget: 10 * time.Second,
		Logger: logger, now: r.clock.now})
	if err != nil {
		t.Fatal(err)
	}
	lifeCtx, cancel := context.WithCancel(ctx)
	r.checker, err = New(Config{Cache: c, Fetcher: fc, HostLimiter: hostsem.New(8),
		Refresh: 15 * time.Minute, Adopter: ad, LifetimeCtx: lifeCtx,
		AdoptionRing: observability.NewRing(50), UpstreamAuth: set, Logger: logger,
		now: r.clock.now, rand: func() float64 { return 0.5 }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); r.checker.WaitForAdoptions() })
	return r
}

func (r *credsRig) check() {
	r.checker.Check(context.Background(), "https", credsHost, credsSuite)
	r.checker.WaitForAdoptions()
}

func (r *credsRig) row() cache.SuiteFreshness {
	r.t.Helper()
	s, err := r.cache.GetSuiteFreshness(context.Background(), "https", credsHost, credsSuite)
	if err != nil {
		r.t.Fatal(err)
	}
	return *s
}

func (r *credsRig) events(msg string) []map[string]any {
	var out []map[string]any
	for _, line := range strings.Split(r.logs.String(), "\n") {
		var m map[string]any
		if line != "" && json.Unmarshal([]byte(line), &m) == nil && m["msg"] == msg {
			out = append(out, m)
		}
	}
	return out
}

// TestFreshness_UsesCredentials: an upstream protecting everything, a rule
// with credentials. A suite's check and its adoption succeed — every
// request carried the cache's credentials and none was refused — and when
// a new release changes a package a client asked for, the hot prefetch
// requests the new package, with the credentials too.
func TestFreshness_UsesCredentials(t *testing.T) {
	r := newCredsRig(t, credsPass)
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte(credsUser+":"+credsPass))

	r.check()
	first := r.row().CurrentSnapshotID
	if first == nil {
		t.Fatalf("generation 1 not adopted; upstream saw %+v", r.up.requests())
	}

	// A client fetched generation 1's package: its url_path row holds the
	// declared bytes with a request stamp inside the hot window.
	ctx := context.Background()
	blob := writeFixtureBlob(t, r.cache, credsDebBody(1))
	now := r.clock.now().Unix()
	if err := r.cache.PutURLPath(ctx, cache.URLPath{CanonicalScheme: "https", CanonicalHost: credsHost, Path: credsDebPath(1),
		BlobHash: &blob, UpstreamURL: "https://" + credsHost + credsDebPath(1), LastRequestedAt: &now, RequestCount: 1}); err != nil {
		t.Fatal(err)
	}

	r.up.publish(2)
	r.clock.advance(time.Minute)
	r.check()
	if second := r.row().CurrentSnapshotID; second == nil || *second == *first {
		t.Fatalf("generation 2 not adopted (current %v, first %d); upstream saw %+v", second, *first, r.up.requests())
	}

	got := r.up.requests()
	paths := map[string]bool{}
	for _, s := range got {
		paths[s.path] = true
		if s.auth != want || s.status == http.StatusUnauthorized {
			t.Errorf("request %+v: want the cache's credentials and no refusal", s)
		}
	}
	for _, p := range []string{credsSuite + "/InRelease", credsSuite + "/main/binary-amd64/Packages", credsDebPath(2)} {
		if !paths[p] {
			t.Errorf("upstream never saw %s (the check, the adoption's member, the hot prefetch); saw %+v", p, got)
		}
	}
	if n := len(r.events("upstream_auth_needs_credentials")); n != 0 {
		t.Errorf("%d upstream_auth_needs_credentials lines, want none", n)
	}
}

// TestFreshness_CredentialsRefused: the same with a wrong password in the
// file. Upstream refuses the check's request, which carried the configured
// (wrong) credentials: the check fails as needing credentials, nothing is
// adopted or recorded, and the WARN says the rule has credentials.
func TestFreshness_CredentialsRefused(t *testing.T) {
	r := newCredsRig(t, "wrong-pass")
	sent := "Basic " + base64.StdEncoding.EncodeToString([]byte(credsUser+":wrong-pass"))

	r.check()
	row := r.row()
	if row.CheckFailCount != 1 || row.CurrentSnapshotID != nil || row.LastSuccessAt != nil {
		t.Fatalf("row %+v, want a failed check: streak 1, nothing adopted, no success", row)
	}
	if row.AdoptionFailCount != 0 || row.AdoptionFailReason != nil {
		t.Fatalf("record %q/%d, want none", strOf(row.AdoptionFailReason), row.AdoptionFailCount)
	}
	got := r.up.requests()
	if len(got) == 0 {
		t.Fatal("upstream saw no request")
	}
	for _, s := range got {
		if s.auth != sent || s.status != http.StatusUnauthorized {
			t.Errorf("request %+v: want the configured credentials, refused", s)
		}
	}
	warns := r.events("upstream_auth_needs_credentials")
	if len(warns) != 1 {
		t.Fatalf("%d upstream_auth_needs_credentials lines, want 1", len(warns))
	}
	if w := warns[0]; w["level"] != "WARN" || w["have_credentials"] != true || w["canonical_host"] != credsHost ||
		w["upstream_status"] != float64(401) {
		t.Fatalf("WARN line %v, want have_credentials=true for a 401 on %s", w, credsHost)
	}
	if st := r.rule.Status(); st.LastRejectedAt == nil {
		t.Error("the rule's LastRejectedAt is not set")
	}
	for _, secret := range []string{strings.TrimPrefix(sent, "Basic "), "wrong-pass"} {
		if strings.Contains(r.logs.String(), secret) {
			t.Errorf("%q was logged", secret)
		}
	}
}
