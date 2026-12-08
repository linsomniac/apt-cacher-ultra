package freshness

// [[upstream_auth]] in the freshness machinery: inside a rule's scope a 401
// or 403 to the cache's own request means "needs credentials" — unknown,
// the check fails, nothing is deleted, recorded or changed — and the hot
// prefetch warms no package of a client-only scope. Out of every scope each
// result is today's.

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/cache"
	"github.com/linsomniac/apt-cacher-ultra/internal/config"
	"github.com/linsomniac/apt-cacher-ultra/internal/fetch"
	"github.com/linsomniac/apt-cacher-ultra/internal/metrics"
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
