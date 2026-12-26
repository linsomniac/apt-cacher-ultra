package freshness

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/linsomniac/apt-cacher-ultra/internal/aptpath"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/linsomniac/apt-cacher-ultra/internal/cache"
	"github.com/linsomniac/apt-cacher-ultra/internal/fetch"
	"github.com/linsomniac/apt-cacher-ultra/internal/hostsem"
)

// fakePackagesStanzas builds a Packages-text body declaring the given
// (filename → declared sha256) tuples. Returns the bytes; tests use
// this as the verified plaintext that ParsePackages will re-parse.
func fakePackagesStanzas(entries map[string]string) []byte {
	var sb strings.Builder
	for fn, h := range entries {
		fmt.Fprintf(&sb, "Package: %s\n", filepath.Base(fn))
		// Architecture is mandatory in a real binary Packages stanza; the
		// adopter skips incomplete-identity stanzas (missing name/arch/version),
		// so the fixture must supply it or no package_hash row is written.
		fmt.Fprintf(&sb, "Architecture: amd64\n")
		fmt.Fprintf(&sb, "Version: 1.0\n")
		fmt.Fprintf(&sb, "Filename: %s\n", fn)
		fmt.Fprintf(&sb, "Size: 1234\n")
		fmt.Fprintf(&sb, "SHA256: %s\n\n", h)
	}
	return []byte(sb.String())
}

// gzipBytes wraps b in a gzip stream. Used to seed the fakeFetcher
// with a Packages.gz body that the adopter will actually decompress.
func gzipBytes(b []byte) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(b); err != nil {
		panic(err)
	}
	if err := w.Close(); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// passThroughVerifier returns the input verbatim. It exists only for
// step-2 tests; production wiring will use the real GPG verifier from
// step 3. The detached form returns releaseBytes verbatim too,
// matching the real verifier's "Release file IS the verified
// plaintext" contract.
type passThroughVerifier struct{}

func (passThroughVerifier) VerifyInline(ctx context.Context, suite SuiteRef, inRelease []byte) ([]byte, error) {
	return inRelease, nil
}

func (passThroughVerifier) VerifyDetached(ctx context.Context, suite SuiteRef, releaseBytes, sigBytes []byte) ([]byte, error) {
	return releaseBytes, nil
}

// failingVerifier always returns an error; used to exercise the
// ErrAdoptionGPGFailed path.
type failingVerifier struct{ err error }

func (v failingVerifier) VerifyInline(ctx context.Context, suite SuiteRef, inRelease []byte) ([]byte, error) {
	return nil, v.err
}

func (v failingVerifier) VerifyDetached(ctx context.Context, suite SuiteRef, releaseBytes, sigBytes []byte) ([]byte, error) {
	return nil, v.err
}

// fakeFetcher serves canned bytes for specific URLs. Keys are full
// URLs; values are the bytes the fetcher writes to dst. URLs not in
// the map produce an error simulating an upstream 404.
type fakeFetcher struct {
	mu        sync.Mutex
	responses map[string][]byte
	errFor    map[string]error // optional per-URL error injection
	seen      []string         // every URL Fetch was called with, in order
	targets   []fetch.Target   // every target Fetch was called with, in order
	calls     atomic.Int32
}

// requested returns the URLs Fetch saw, newest-last. Used by REC 2
// tests to assert by-hash vs plain-path URL selection.
func (f *fakeFetcher) requested() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.seen))
	copy(out, f.seen)
	return out
}

// fetchTargets returns the targets Fetch saw, newest-last: each
// download's URL and its MaxBytes.
func (f *fakeFetcher) fetchTargets() []fetch.Target {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fetch.Target(nil), f.targets...)
}

func newFakeFetcher() *fakeFetcher {
	return &fakeFetcher{
		responses: make(map[string][]byte),
		errFor:    make(map[string]error),
	}
}

func (f *fakeFetcher) put(url string, body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.responses[url] = body
}

func (f *fakeFetcher) failWith(url string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errFor[url] = err
}

// fail404 / fail503 inject upstream HTTP status errors so adoption tests
// can simulate the SPEC2 §7.5.2 "upstream declared but doesn't serve"
// case (404 → skip) and the "upstream broken right now" case (5xx →
// fatal). The error type matters: the 4xx-skip path in adoptMember
// gates on errors.As(*fetch.StatusError) — a generic error from the
// fetcher (the unknown-URL fall-through above) does not match and stays
// fatal.
func (f *fakeFetcher) fail404(url string) {
	f.failWith(url, &fetch.StatusError{Code: 404})
}

func (f *fakeFetcher) fail503(url string) {
	f.failWith(url, &fetch.StatusError{Code: 503})
}

func (f *fakeFetcher) Fetch(ctx context.Context, target *fetch.Target, dst fetch.FetchDst) (*fetch.FetchResult, error) {
	f.calls.Add(1)
	f.mu.Lock()
	f.seen = append(f.seen, target.URL)
	f.targets = append(f.targets, *target)
	body, ok := f.responses[target.URL]
	if errInj, has := f.errFor[target.URL]; has {
		f.mu.Unlock()
		return nil, errInj
	}
	f.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("fakeFetcher: no canned response for %s", target.URL)
	}
	if _, err := dst.Write(body); err != nil {
		return nil, err
	}
	return &fetch.FetchResult{
		Status:        200,
		ContentLength: int64(len(body)),
	}, nil
}

// adoptionTestEnv sets up a *cache.Cache + Adopter pair for a single
// test, with an in-memory fake fetcher pre-seeded with a "real-ish"
// suite.
type adoptionTestEnv struct {
	t        *testing.T
	cache    *cache.Cache
	adopter  *Adopter
	fetcher  *fakeFetcher
	verifier Verifier
	suite    SuiteRef
}

func newAdoptionTestEnv(t *testing.T) *adoptionTestEnv {
	t.Helper()
	dir := t.TempDir()
	c, err := cache.Open(context.Background(), dir, discardLogger()) // no migration noise (final review, tests Minor 2)
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ff := newFakeFetcher()
	ad, err := NewAdopter(AdoptionConfig{
		Cache:       c,
		Fetcher:     ff,
		Verifier:    passThroughVerifier{},
		HostLimiter: hostsem.New(8),
		Logger:      discardLogger(), // silent (final fix wave FW-6: it logged adoption_success & co. to stderr)
	})
	if err != nil {
		t.Fatalf("NewAdopter: %v", err)
	}
	env := &adoptionTestEnv{
		t:        t,
		cache:    c,
		adopter:  ad,
		fetcher:  ff,
		verifier: passThroughVerifier{},
		suite: SuiteRef{
			CanonicalScheme: "http",
			CanonicalHost:   "archive.ubuntu.com",
			SuitePath:       "/ubuntu/dists/noble",
		},
	}
	// Spec C3: CommitAdoption is UPDATE-only, so an adopted suite needs a
	// row — in production the handler created it before any check ran.
	trackSuite(t, c, env.suite)
	return env
}

// trackSuite gives suite a suite_freshness row: spec C3 lets only the
// handler create rows, and CommitAdoption (UPDATE-only) and the checker
// (I-4) need one.
func trackSuite(t testing.TB, c *cache.Cache, suite SuiteRef) {
	t.Helper()
	if err := c.EnsureSuiteForTest(context.Background(), suite.CanonicalScheme, suite.CanonicalHost, suite.SuitePath); err != nil {
		t.Fatalf("EnsureSuiteForTest: %v", err)
	}
}

// shaOf hashes its arg with sha256 and returns the lowercase hex.
func shaOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// makeRelease constructs Release-style text declaring the given
// member contents (path → bytes). Returns the Release text and a
// map of path → declared SHA256 (which equals sha256(content)).
func makeRelease(members map[string][]byte) ([]byte, map[string]string) {
	hashes := make(map[string]string, len(members))
	var sb strings.Builder
	sb.WriteString("Origin: Ubuntu\n")
	sb.WriteString("Suite: noble\n")
	sb.WriteString("SHA256:\n")
	for p, body := range members {
		h := shaOf(body)
		hashes[p] = h
		fmt.Fprintf(&sb, " %s %d %s\n", h, len(body), p)
	}
	return []byte(sb.String()), hashes
}

func TestAdopter_HappyPath(t *testing.T) {
	env := newAdoptionTestEnv(t)

	// Two .debs declared in Packages stanzas. The Packages member's
	// content is real apt-style Packages text; Packages.gz is the same
	// content gzipped.
	debHash1 := strings.Repeat("a", 64)
	debHash2 := strings.Repeat("b", 64)
	pkgs := fakePackagesStanzas(map[string]string{
		"pool/main/f/foo/foo_1.deb": debHash1,
		"pool/main/b/bar/bar_2.deb": debHash2,
	})
	pkgsGz := gzipBytes(pkgs)
	src := []byte("Sources content")
	releaseText, declared := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages":    pkgs,
		"main/binary-amd64/Packages.gz": pkgsGz,
		"main/source/Sources":           src,
	})
	for p, body := range map[string][]byte{
		"main/binary-amd64/Packages":    pkgs,
		"main/binary-amd64/Packages.gz": pkgsGz,
		"main/source/Sources":           src,
	} {
		env.fetcher.put("http://archive.ubuntu.com/ubuntu/dists/noble/"+p, body)
	}

	if err := env.adopter.Run(context.Background(), env.suite, releaseText, "etag-1", "lastmod-1"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := env.fetcher.calls.Load(); got != 3 {
		t.Errorf("fetch calls = %d, want 3", got)
	}

	sf, err := env.cache.GetSuiteFreshness(context.Background(),
		env.suite.CanonicalScheme, env.suite.CanonicalHost, env.suite.SuitePath)
	if err != nil {
		t.Fatalf("GetSuiteFreshness: %v", err)
	}
	if sf.CurrentSnapshotID == nil {
		t.Fatal("current_snapshot_id not set after adoption")
	}
	snapshotID := *sf.CurrentSnapshotID

	// snapshot_member rows: 3 declared + 1 metadata-self (InRelease)
	// + 3 by-hash aliases (each declared in distinct dirs, all unique).
	got, err := env.cache.ListSnapshotMembers(context.Background(), snapshotID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 7 {
		t.Errorf("snapshot_member count = %d, want 7", len(got))
	}

	// Spot-check declared members.
	for p, want := range declared {
		var found *cache.SnapshotMember
		for i := range got {
			if got[i].Path == p {
				found = &got[i]
				break
			}
		}
		if found == nil {
			t.Errorf("missing snapshot_member for %q", p)
			continue
		}
		if found.DeclaredSHA256 != want || found.BlobHash != want {
			t.Errorf("%q (declared, blob) = (%s, %s), want both %s",
				p, found.DeclaredSHA256, found.BlobHash, want)
		}
	}

	// Metadata-self row for InRelease.
	var sawSelf bool
	for _, m := range got {
		if m.Path == "InRelease" {
			sawSelf = true
			if m.BlobHash != shaOf(releaseText) {
				t.Errorf("InRelease self row blob_hash = %s, want %s",
					m.BlobHash, shaOf(releaseText))
			}
		}
	}
	if !sawSelf {
		t.Error("metadata-self InRelease row missing")
	}

	// By-hash alias for Packages lands in the expected dir.
	pkgsDeclared := declared["main/binary-amd64/Packages"]
	wantAlias := "main/binary-amd64/by-hash/SHA256/" + pkgsDeclared
	var sawAlias bool
	for _, m := range got {
		if m.Path == wantAlias {
			sawAlias = true
		}
	}
	if !sawAlias {
		t.Errorf("by-hash alias %q missing", wantAlias)
	}

	// package_hash rows: two distinct .debs declared in two Packages
	// variants — must dedup to exactly 2 rows.
	for _, expected := range []struct {
		path string
		hash string
	}{
		{"/ubuntu/pool/main/f/foo/foo_1.deb", debHash1},
		{"/ubuntu/pool/main/b/bar/bar_2.deb", debHash2},
	} {
		ph, err := env.cache.GetPackageHash(context.Background(),
			env.suite.CanonicalScheme, env.suite.CanonicalHost, expected.path, snapshotID)
		if err != nil {
			t.Errorf("missing package_hash for %s: %v", expected.path, err)
			continue
		}
		if ph.DeclaredSHA256 != expected.hash {
			t.Errorf("package_hash %s declared = %s, want %s",
				expected.path, ph.DeclaredSHA256, expected.hash)
		}
	}
}

func TestAdopter_DetachedHappyPath(t *testing.T) {
	// Mirror of TestAdopter_HappyPath but exercising RunDetached. The
	// passThroughVerifier returns releaseBytes verbatim regardless of
	// form, so the same Release-style text drives both paths; the
	// detached-specific assertions are around the suite_snapshot row
	// (release_hash + release_gpg_hash, NOT inrelease_hash) and the
	// step-6 metadata-self rows ("Release" and "Release.gpg" instead
	// of "InRelease").
	env := newAdoptionTestEnv(t)

	debHash := strings.Repeat("a", 64)
	pkgs := fakePackagesStanzas(map[string]string{
		"pool/main/f/foo/foo_1.deb": debHash,
	})
	releaseText, declared := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": pkgs,
	})
	env.fetcher.put("http://archive.ubuntu.com/ubuntu/dists/noble/main/binary-amd64/Packages", pkgs)

	// passThroughVerifier returns releaseBytes verbatim, so the
	// "signature" can be any non-empty placeholder — the adopter only
	// hashes it for the pool blob and the snapshot_member row.
	sigBytes := []byte("placeholder-Release-gpg-bytes")
	if err := env.adopter.RunDetached(
		context.Background(), env.suite, releaseText, sigBytes, "etag-Z", "lastmod-Z",
	); err != nil {
		t.Fatalf("RunDetached: %v", err)
	}

	sf, err := env.cache.GetSuiteFreshness(context.Background(),
		env.suite.CanonicalScheme, env.suite.CanonicalHost, env.suite.SuitePath)
	if err != nil {
		t.Fatalf("GetSuiteFreshness: %v", err)
	}
	if sf.CurrentSnapshotID == nil {
		t.Fatal("current_snapshot_id not set after detached adoption")
	}
	snapshotID := *sf.CurrentSnapshotID

	// The snapshot row carries release_hash + release_gpg_hash, not
	// inrelease_hash. The schema CHECK constraint enforces XOR.
	snap, err := env.cache.GetSuiteSnapshot(context.Background(), snapshotID)
	if err != nil {
		t.Fatalf("GetSuiteSnapshot: %v", err)
	}
	if snap.SingleAnchorHash != nil {
		t.Errorf("detached snapshot has unexpected inrelease_hash=%s", *snap.SingleAnchorHash)
	}
	if snap.ReleaseHash == nil || *snap.ReleaseHash != shaOf(releaseText) {
		t.Errorf("release_hash = %v, want %s", snap.ReleaseHash, shaOf(releaseText))
	}
	if snap.ReleaseGPGHash == nil || *snap.ReleaseGPGHash != shaOf(sigBytes) {
		t.Errorf("release_gpg_hash = %v, want %s", snap.ReleaseGPGHash, shaOf(sigBytes))
	}

	got, err := env.cache.ListSnapshotMembers(context.Background(), snapshotID)
	if err != nil {
		t.Fatal(err)
	}

	// Step 6 in detached mode contributes TWO metadata-self rows.
	var sawRelease, sawReleaseGPG, sawInRelease bool
	for _, m := range got {
		switch m.Path {
		case "Release":
			sawRelease = true
			if m.BlobHash != shaOf(releaseText) {
				t.Errorf("Release self row blob_hash = %s, want %s", m.BlobHash, shaOf(releaseText))
			}
		case "Release.gpg":
			sawReleaseGPG = true
			if m.BlobHash != shaOf(sigBytes) {
				t.Errorf("Release.gpg self row blob_hash = %s, want %s", m.BlobHash, shaOf(sigBytes))
			}
		case "InRelease":
			sawInRelease = true
		}
	}
	if !sawRelease {
		t.Error("metadata-self Release row missing")
	}
	if !sawReleaseGPG {
		t.Error("metadata-self Release.gpg row missing")
	}
	if sawInRelease {
		t.Error("metadata-self InRelease row unexpectedly present in detached snapshot")
	}

	// Declared members still flow through unchanged. (We declared
	// only Packages here; spot-check it.)
	pkgsDeclared := declared["main/binary-amd64/Packages"]
	var sawPkgs bool
	for _, m := range got {
		if m.Path == "main/binary-amd64/Packages" {
			sawPkgs = true
			if m.BlobHash != pkgsDeclared {
				t.Errorf("Packages blob_hash = %s, want %s", m.BlobHash, pkgsDeclared)
			}
		}
	}
	if !sawPkgs {
		t.Error("declared member Packages missing from snapshot_member rows")
	}
}

// TestAdopter_FormDriftWARN_OnFormTransition verifies that
// adoption_form_drift fires when a suite's adoption form changes
// between the prior current snapshot and the one just committed, and
// that first-ever adoptions (no prior snapshot) don't false-positive.
func TestAdopter_FormDriftWARN_OnFormTransition(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	dir := t.TempDir()
	c, err := cache.Open(context.Background(), dir, discardLogger())
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ff := newFakeFetcher()
	ad, err := NewAdopter(AdoptionConfig{
		Cache:       c,
		Fetcher:     ff,
		Verifier:    passThroughVerifier{},
		HostLimiter: hostsem.New(8),
		Logger:      logger,
	})
	if err != nil {
		t.Fatalf("NewAdopter: %v", err)
	}

	suite := SuiteRef{
		CanonicalScheme: "http",
		CanonicalHost:   "archive.ubuntu.com",
		SuitePath:       "/ubuntu/dists/noble",
	}

	debHash := strings.Repeat("a", 64)
	pkgs := fakePackagesStanzas(map[string]string{
		"pool/main/f/foo/foo_1.deb": debHash,
	})
	inlineRelease, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": pkgs,
	})
	// Detached form uses a distinct Release body. The natural-key
	// UNIQUE index on suite_snapshot is over
	// (scheme, host, suite_path, COALESCE(inrelease_hash, release_hash))
	// — reusing the same bytes between an inline and a detached
	// adoption would hash-collide across forms. Real-world upstreams
	// that switch form produce distinct bytes anyway (an InRelease
	// wraps Release in a PGP envelope; the detached form drops the
	// envelope), so a modest header tweak is realistic.
	detachedRelease := append([]byte("Description: detached form\n"), inlineRelease...)

	ff.put("http://archive.ubuntu.com/ubuntu/dists/noble/main/binary-amd64/Packages", pkgs)

	// First adoption: inline. With no prior current snapshot,
	// adoption_form_drift must NOT fire — first adoption is not drift.
	trackSuite(t, c, suite)
	if err := ad.Run(context.Background(), suite, inlineRelease, "etag-1", ""); err != nil {
		t.Fatalf("Run inline: %v", err)
	}
	if got := logBuf.String(); strings.Contains(got, "adoption_form_drift") {
		t.Fatalf("first-ever adoption should not emit adoption_form_drift, got log:\n%s", got)
	}

	// Second adoption: detached. Prior snapshot was inline; new is
	// detached — adoption_form_drift WARN must fire with prior=inline,
	// new=detached.
	logBuf.Reset()
	sigBytes := []byte("placeholder-sig")
	if err := ad.RunDetached(context.Background(), suite, detachedRelease, sigBytes, "etag-2", ""); err != nil {
		t.Fatalf("RunDetached: %v", err)
	}
	out := logBuf.String()
	if !strings.Contains(out, "adoption_form_drift") {
		t.Fatalf("expected adoption_form_drift WARN, got log:\n%s", out)
	}
	if !strings.Contains(out, `"prior_form":"inline"`) {
		t.Errorf("expected prior_form=inline, got log:\n%s", out)
	}
	if !strings.Contains(out, `"new_form":"detached"`) {
		t.Errorf("expected new_form=detached, got log:\n%s", out)
	}

	// Third adoption: detached again with yet-another distinct Release
	// (same UNIQUE-index reasoning). Prior is now detached; new is
	// detached — no drift, no WARN.
	logBuf.Reset()
	detachedRelease2 := append([]byte("Description: detached form v2\n"), inlineRelease...)
	if err := ad.RunDetached(context.Background(), suite, detachedRelease2, sigBytes, "etag-3", ""); err != nil {
		t.Fatalf("RunDetached repeat: %v", err)
	}
	if got := logBuf.String(); strings.Contains(got, "adoption_form_drift") {
		t.Fatalf("repeat detached adoption should not emit adoption_form_drift, got log:\n%s", got)
	}
}

func TestAdopter_DetachedVerifyError(t *testing.T) {
	// Same as TestAdopter_VerifyError but routes through RunDetached
	// to confirm the error category propagates via the detached
	// codepath too.
	env := newAdoptionTestEnv(t)
	bad := errors.New("bad detached sig")
	env.adopter.verifier = failingVerifier{err: bad}
	err := env.adopter.RunDetached(
		context.Background(), env.suite,
		[]byte("release-bytes"), []byte("sig-bytes"), "", "",
	)
	if !errors.Is(err, ErrAdoptionGPGFailed) {
		t.Errorf("got %v, want ErrAdoptionGPGFailed", err)
	}
	if got := blobsInPool(t, env.cache); got != 0 {
		t.Errorf("pool/ has %d files after gpg failure, want 0", got)
	}
}

func TestAdopter_VerifyError(t *testing.T) {
	env := newAdoptionTestEnv(t)
	bad := errors.New("bad sig")
	env.adopter.verifier = failingVerifier{err: bad}
	err := env.adopter.Run(context.Background(), env.suite, []byte("anything"), "", "")
	if !errors.Is(err, ErrAdoptionGPGFailed) {
		t.Errorf("got %v, want ErrAdoptionGPGFailed", err)
	}
	// No candidate snapshot row should have been created.
	if got := blobsInPool(t, env.cache); got != 0 {
		t.Errorf("pool/ has %d files after gpg failure, want 0", got)
	}
}

func TestAdopter_ParseError(t *testing.T) {
	env := newAdoptionTestEnv(t)
	// Verified text with no SHA256 block — ParseRelease errors.
	garbage := []byte("Origin: Ubuntu\nSuite: noble\n")
	err := env.adopter.Run(context.Background(), env.suite, garbage, "", "")
	if !errors.Is(err, ErrAdoptionParseFailed) {
		t.Errorf("got %v, want ErrAdoptionParseFailed", err)
	}
}

// TestAdoptionMemberError_PreservesChainAndFields proves the typed
// member error keeps the category sentinel reachable via errors.Is
// (so classifyAdoptionOutcome still routes it) while exposing the
// failing member Path + Detail via errors.As (so the admin ring can
// surface WHICH member failed and WHY without string-parsing).
func TestAdoptionMemberError_PreservesChainAndFields(t *testing.T) {
	cases := []struct {
		name     string
		sentinel error
		path     string
		detail   string
	}{
		{"fetch", ErrAdoptionMemberFetchFailed, "Contents-amd64", "served 114572 vs declared 1664594"},
		{"mismatch", ErrAdoptionMemberMismatch, "main/binary-amd64/Packages.gz", "declared 2db8530df4cf, got 45b3a1c2e0f9"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := newMemberErr(tc.sentinel, tc.path, tc.detail)
			if !errors.Is(err, tc.sentinel) {
				t.Errorf("errors.Is(%v, sentinel) = false; sentinel chain broken", err)
			}
			var me *AdoptionMemberError
			if !errors.As(err, &me) {
				t.Fatalf("errors.As(*AdoptionMemberError) = false; %v", err)
			}
			if me.Path != tc.path {
				t.Errorf("Path = %q, want %q", me.Path, tc.path)
			}
			if me.Detail != tc.detail {
				t.Errorf("Detail = %q, want %q", me.Detail, tc.detail)
			}
			// The error string must still carry the path + detail so the
			// backstop adoption_run_failed log line stays self-describing.
			if !strings.Contains(err.Error(), tc.path) || !strings.Contains(err.Error(), tc.detail) {
				t.Errorf("Error() = %q, want it to contain path %q and detail %q", err.Error(), tc.path, tc.detail)
			}
		})
	}
}

// TestMemberErrorFields covers the freshness-layer extractor that
// pulls the failing member path + detail out of an adoption error for
// the observability ring. It must see through additional wrapping and
// return empty strings for non-member errors and nil.
func TestMemberErrorFields(t *testing.T) {
	t.Run("typed_error", func(t *testing.T) {
		p, d := memberErrorFields(newMemberErr(ErrAdoptionMemberFetchFailed, "Contents-amd64", "served 1 vs declared 2"))
		if p != "Contents-amd64" || d != "served 1 vs declared 2" {
			t.Errorf("got (%q,%q)", p, d)
		}
	})
	t.Run("further_wrapped", func(t *testing.T) {
		wrapped := fmt.Errorf("runShared: %w", newMemberErr(ErrAdoptionMemberMismatch, "main/binary-amd64/Packages.gz", "declared ab, got cd"))
		p, d := memberErrorFields(wrapped)
		if p != "main/binary-amd64/Packages.gz" || d != "declared ab, got cd" {
			t.Errorf("got (%q,%q)", p, d)
		}
	})
	t.Run("non_member_error", func(t *testing.T) {
		p, d := memberErrorFields(fmt.Errorf("%w: write txn", ErrAdoptionDBFailed))
		if p != "" || d != "" {
			t.Errorf("got (%q,%q), want empty", p, d)
		}
	})
	t.Run("nil", func(t *testing.T) {
		if p, d := memberErrorFields(nil); p != "" || d != "" {
			t.Errorf("got (%q,%q), want empty", p, d)
		}
	})
}

func TestAdopter_MemberFetchFailure(t *testing.T) {
	env := newAdoptionTestEnv(t)
	body := []byte("body")
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": body,
	})
	// Don't seed the fetcher — Fetch will return "no canned response"
	// which the adopter wraps in ErrAdoptionMemberFetchFailed.
	err := env.adopter.Run(context.Background(), env.suite, releaseText, "", "")
	if !errors.Is(err, ErrAdoptionMemberFetchFailed) {
		t.Errorf("got %v, want ErrAdoptionMemberFetchFailed", err)
	}
}

// TestAdopter_OrphanedCandidateReused exercises the
// idx_suite_snapshot_natural fix end-to-end through runShared:
//
//  1. First Run: member fetch fails. Step 4 leaves an orphaned
//     candidate row (adopted_at IS NULL) and Step 5 returns
//     ErrAdoptionMemberFetchFailed.
//  2. Second Run with the SAME release text (same content hash, so
//     same natural key): Step 4 must reuse the orphaned candidate
//     instead of failing with a UNIQUE constraint error. With the
//     member fetch now seeded, the run proceeds through
//     CommitAdoption and the suite ends up adopted.
//
// Without the fix, the second Run would fail with the
// "UNIQUE constraint failed: index 'idx_suite_snapshot_natural'"
// error from production logs.
func TestAdopter_OrphanedCandidateReused(t *testing.T) {
	ctx := context.Background()
	env := newAdoptionTestEnv(t)
	debHash := strings.Repeat("a", 64)
	pkgs := fakePackagesStanzas(map[string]string{
		"pool/main/f/foo/foo_1.deb": debHash,
	})
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": pkgs,
	})

	// Step 1: first attempt fails in member prefetch (no canned response).
	err := env.adopter.Run(ctx, env.suite, releaseText, "", "")
	if !errors.Is(err, ErrAdoptionMemberFetchFailed) {
		t.Fatalf("first Run: want ErrAdoptionMemberFetchFailed, got %v", err)
	}
	// suite_freshness has no current_snapshot_id yet — only the orphan.
	if sf, err := env.cache.GetSuiteFreshness(ctx,
		env.suite.CanonicalScheme, env.suite.CanonicalHost, env.suite.SuitePath,
	); err == nil && sf.CurrentSnapshotID != nil {
		t.Fatalf("after first Run: current_snapshot_id should be NULL, got %d",
			*sf.CurrentSnapshotID)
	}

	// Step 2: seed the fetcher and re-run with the same release text.
	// Without the fix this fails with ErrAdoptionDBFailed wrapping a
	// UNIQUE-constraint error from idx_suite_snapshot_natural.
	env.fetcher.put("http://archive.ubuntu.com/ubuntu/dists/noble/main/binary-amd64/Packages", pkgs)
	if err := env.adopter.Run(ctx, env.suite, releaseText, "", ""); err != nil {
		t.Fatalf("second Run: want success (orphan reuse), got %v", err)
	}

	sf, err := env.cache.GetSuiteFreshness(ctx,
		env.suite.CanonicalScheme, env.suite.CanonicalHost, env.suite.SuitePath)
	if err != nil {
		t.Fatalf("GetSuiteFreshness: %v", err)
	}
	if sf.CurrentSnapshotID == nil {
		t.Fatalf("after second Run: current_snapshot_id is NULL — adoption did not commit")
	}
	snap, err := env.cache.GetSuiteSnapshot(ctx, *sf.CurrentSnapshotID)
	if err != nil {
		t.Fatalf("GetSuiteSnapshot: %v", err)
	}
	if snap.AdoptedAt == nil {
		t.Errorf("snapshot %d adopted_at IS NULL after successful second Run",
			snap.SnapshotID)
	}
}

func TestAdopter_MemberHashMismatch(t *testing.T) {
	env := newAdoptionTestEnv(t)
	// Same length, different bytes — guarantees the hash check (not
	// the size sanity check) is what rejects the fetch.
	declared := []byte("a deliberate 32B body for testin")
	served := []byte("a different 32B body, same size!")
	if len(declared) != len(served) {
		t.Fatalf("test setup bug: declared %d != served %d bytes", len(declared), len(served))
	}
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": declared,
	})
	env.fetcher.put("http://archive.ubuntu.com/ubuntu/dists/noble/main/binary-amd64/Packages", served)

	err := env.adopter.Run(context.Background(), env.suite, releaseText, "", "")
	if !errors.Is(err, ErrAdoptionMemberMismatch) {
		t.Errorf("got %v, want ErrAdoptionMemberMismatch", err)
	}
}

// TestIsIndexTarget pins the apt-IndexTarget classification that REC 1
// keys on: only per-arch Packages* and per-component Sources* (and
// their pdiff Index manifests) are members apt fetches for core
// `apt update`/`apt install`. Everything else (Contents, dep11, i18n,
// icons) is optional and its failure must not abort the suite.
func TestIsIndexTarget(t *testing.T) {
	indexTargets := []string{
		"main/binary-amd64/Packages",
		"main/binary-amd64/Packages.gz",
		"main/binary-amd64/Packages.xz",
		"universe/binary-arm64/Packages.bz2",
		// Compression variants the arch-filter regex does not list must
		// STILL be IndexTargets — a failure on them stays fatal, never
		// silently skipped (Packages*/Sources* stay fatal, any codec).
		"main/binary-amd64/Packages.zst",
		"main/binary-amd64/Packages.lzma",
		"main/binary-amd64/Packages.lz4",
		"main/binary-amd64/Packages.diff/Index",
		"main/source/Sources",
		"main/source/Sources.gz",
		"main/source/Sources.zst",
		"main/source/Sources.diff/Index",
	}
	optional := []string{
		"Contents-amd64",
		"Contents-amd64.gz",
		"main/dep11/Components-amd64.yml.gz",
		"main/dep11/icons-128x128.tar.gz",
		"main/i18n/Translation-en.gz",
		"Release",
		"InRelease",
	}
	for _, p := range indexTargets {
		if !isIndexTarget(testDistsSuite, p) {
			t.Errorf("isIndexTarget(%q) = false, want true", p)
		}
	}
	for _, p := range optional {
		if isIndexTarget(testDistsSuite, p) {
			t.Errorf("isIndexTarget(%q) = true, want false", p)
		}
	}
}

// newTolerantAdopter rebuilds an Adopter over the test env's cache +
// fetcher with TolerateOptionalMemberFailures enabled (the production
// default), so REC 1 behavior can be exercised in isolation.
func newTolerantAdopter(t *testing.T, env *adoptionTestEnv) *Adopter {
	t.Helper()
	ad, err := NewAdopter(AdoptionConfig{
		Cache:                          env.cache,
		Fetcher:                        env.fetcher,
		Verifier:                       passThroughVerifier{},
		HostLimiter:                    hostsem.New(8),
		TolerateOptionalMemberFailures: true,
		Logger:                         discardLogger(),
	})
	if err != nil {
		t.Fatalf("NewAdopter: %v", err)
	}
	return ad
}

// TestAdopter_OptionalMemberFailureTolerated is the REC 1 core: a
// non-IndexTarget member that fails its integrity check (here a
// content-length mismatch, mirroring packages.icinga.com's
// Contents-amd64) is skipped, and the suite still adopts on the
// strength of its good Packages IndexTarget. The bad member must NOT
// land a snapshot_member row (apt 404s it; a tampered optional file
// can never be served).
func TestAdopter_OptionalMemberFailureTolerated(t *testing.T) {
	ctx := context.Background()
	env := newAdoptionTestEnv(t)
	ad := newTolerantAdopter(t, env)

	pkgs := fakePackagesStanzas(map[string]string{"pool/main/f/foo/foo_1.deb": strings.Repeat("a", 64)})
	declaredContents := []byte(strings.Repeat("X", 1000)) // declared size 1000
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": pkgs,
		"Contents-amd64":             declaredContents,
	})
	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	env.fetcher.put(base+"main/binary-amd64/Packages", pkgs)
	env.fetcher.put(base+"Contents-amd64", []byte("short")) // served 5 != declared 1000

	if err := ad.Run(ctx, env.suite, releaseText, "", ""); err != nil {
		t.Fatalf("expected adoption to succeed despite optional member failure, got %v", err)
	}
	sf, err := env.cache.GetSuiteFreshness(ctx, env.suite.CanonicalScheme, env.suite.CanonicalHost, env.suite.SuitePath)
	if err != nil || sf.CurrentSnapshotID == nil {
		t.Fatalf("suite not adopted: sf=%+v err=%v", sf, err)
	}
	members, err := env.cache.ListSnapshotMembers(ctx, *sf.CurrentSnapshotID)
	if err != nil {
		t.Fatal(err)
	}
	var sawPackages, sawContents bool
	for _, m := range members {
		if m.Path == "main/binary-amd64/Packages" {
			sawPackages = true
		}
		if m.Path == "Contents-amd64" {
			sawContents = true
		}
	}
	if !sawPackages {
		t.Error("good IndexTarget Packages member missing from adopted snapshot")
	}
	if sawContents {
		t.Error("skipped optional member Contents-amd64 must NOT have a snapshot_member row")
	}
}

// TestAdopter_OptionalMemberFailureFatalWhenStrict confirms the REC 1
// behavior is gated: with TolerateOptionalMemberFailures off (the
// default Adopter built by newAdoptionTestEnv), the same optional
// member failure still aborts the whole suite — preserving the
// Phase-6 strict all-or-nothing posture for operators who opt out.
func TestAdopter_OptionalMemberFailureFatalWhenStrict(t *testing.T) {
	ctx := context.Background()
	env := newAdoptionTestEnv(t) // tolerate defaults OFF

	pkgs := fakePackagesStanzas(map[string]string{"pool/main/f/foo/foo_1.deb": strings.Repeat("a", 64)})
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": pkgs,
		"Contents-amd64":             []byte(strings.Repeat("X", 1000)),
	})
	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	env.fetcher.put(base+"main/binary-amd64/Packages", pkgs)
	env.fetcher.put(base+"Contents-amd64", []byte("short"))

	err := env.adopter.Run(ctx, env.suite, releaseText, "", "")
	if !errors.Is(err, ErrAdoptionMemberFetchFailed) {
		t.Errorf("strict mode: want ErrAdoptionMemberFetchFailed, got %v", err)
	}
}

// TestAdopter_IndexTargetFailureAlwaysFatal proves REC 1 never weakens
// the surface apt installs from: even with tolerance ON, a failing
// IndexTarget member (Packages) aborts the suite.
func TestAdopter_IndexTargetFailureAlwaysFatal(t *testing.T) {
	ctx := context.Background()
	env := newAdoptionTestEnv(t)
	ad := newTolerantAdopter(t, env)

	good := fakePackagesStanzas(map[string]string{"pool/main/f/foo/foo_1.deb": strings.Repeat("a", 64)})
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": good,
	})
	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	env.fetcher.put(base+"main/binary-amd64/Packages", []byte("short, wrong length")) // size mismatch on an IndexTarget

	err := ad.Run(ctx, env.suite, releaseText, "", "")
	if !errors.Is(err, ErrAdoptionMemberFetchFailed) {
		t.Errorf("IndexTarget failure must stay fatal even when tolerant; got %v", err)
	}
}

// makeReleaseByHash builds Release-style text declaring one Packages
// member and advertising Acquire-By-Hash: yes. Returns the text plus
// the member's declared sha256.
func makeReleaseByHash(member string, body []byte) ([]byte, string) {
	h := shaOf(body)
	var sb strings.Builder
	sb.WriteString("Origin: Ubuntu\nSuite: noble\nAcquire-By-Hash: yes\nSHA256:\n")
	fmt.Fprintf(&sb, " %s %d %s\n", h, len(body), member)
	return []byte(sb.String()), h
}

func TestParseAcquireByHash(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"yes", "Origin: X\nAcquire-By-Hash: yes\nSHA256:\n a 1 p\n", true},
		{"yes_case_insensitive", "Acquire-By-Hash: Yes\n", true},
		{"no", "Acquire-By-Hash: no\nSHA256:\n a 1 p\n", false},
		{"absent", "Origin: X\nSHA256:\n a 1 p\n", false},
		{"indented_does_not_count", "SHA256:\n Acquire-By-Hash: yes\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseAcquireByHash([]byte(tc.body)); got != tc.want {
				t.Errorf("parseAcquireByHash(%q) = %v, want %v", tc.body, got, tc.want)
			}
		})
	}
}

// TestAdopter_ByHashFetchPreferred proves REC 2: when the Release
// advertises Acquire-By-Hash: yes, the member is fetched from its
// content-addressed by-hash URL (immune to the publication race), not
// the mutable path. Only the by-hash URL is seeded; success therefore
// proves it was the URL used.
func TestAdopter_ByHashFetchPreferred(t *testing.T) {
	ctx := context.Background()
	env := newAdoptionTestEnv(t)
	pkgs := fakePackagesStanzas(map[string]string{"pool/main/f/foo/foo_1.deb": strings.Repeat("a", 64)})
	member := "main/binary-amd64/Packages"
	releaseText, h := makeReleaseByHash(member, pkgs)

	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	byHashURL := base + "main/binary-amd64/by-hash/SHA256/" + h
	env.fetcher.put(byHashURL, pkgs) // ONLY the by-hash URL is served

	if err := env.adopter.Run(ctx, env.suite, releaseText, "", ""); err != nil {
		t.Fatalf("adoption should fetch via by-hash and succeed, got %v", err)
	}
	reqs := env.fetcher.requested()
	sawByHash := false
	for _, u := range reqs {
		if u == byHashURL {
			sawByHash = true
		}
		if u == base+member {
			t.Errorf("plain path %q was fetched; by-hash should have been preferred", base+member)
		}
	}
	if !sawByHash {
		t.Errorf("by-hash URL %q was never requested; got %v", byHashURL, reqs)
	}
}

// TestAdopter_ByHashFallbackToPath proves the safety fallback: if the
// by-hash URL is unavailable (e.g. upstream pruned the prior by-hash
// blob on republish → 404), adoption falls back to a fresh plain-path
// fetch rather than (mis)treating the by-hash 404 as a member skip.
func TestAdopter_ByHashFallbackToPath(t *testing.T) {
	ctx := context.Background()
	env := newAdoptionTestEnv(t)
	pkgs := fakePackagesStanzas(map[string]string{"pool/main/f/foo/foo_1.deb": strings.Repeat("a", 64)})
	member := "main/binary-amd64/Packages"
	releaseText, h := makeReleaseByHash(member, pkgs)

	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	env.fetcher.fail404(base + "main/binary-amd64/by-hash/SHA256/" + h) // by-hash pruned
	env.fetcher.put(base+member, pkgs)                                  // path still serves it

	if err := env.adopter.Run(ctx, env.suite, releaseText, "", ""); err != nil {
		t.Fatalf("by-hash 404 must fall back to path fetch, not skip; got %v", err)
	}
	sf, err := env.cache.GetSuiteFreshness(ctx, env.suite.CanonicalScheme, env.suite.CanonicalHost, env.suite.SuitePath)
	if err != nil || sf.CurrentSnapshotID == nil {
		t.Fatalf("suite not adopted after path fallback: sf=%+v err=%v", sf, err)
	}
}

// TestAdopter_ByHash404DoesNotEmitSkip locks in that the by-hash probe
// is side-effect-free: a by-hash 404 that successfully falls back to
// the plain path must NOT emit a misleading adoption_member_skipped
// WARN (which would inflate the skip metric and confuse operators).
func TestAdopter_ByHash404DoesNotEmitSkip(t *testing.T) {
	ctx := context.Background()
	env := newAdoptionTestEnv(t)
	var logbuf bytes.Buffer
	ad, err := NewAdopter(AdoptionConfig{
		Cache: env.cache, Fetcher: env.fetcher, Verifier: passThroughVerifier{},
		HostLimiter: hostsem.New(8),
		Logger:      slog.New(slog.NewTextHandler(&logbuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatalf("NewAdopter: %v", err)
	}
	pkgs := fakePackagesStanzas(map[string]string{"pool/main/f/foo/foo_1.deb": strings.Repeat("a", 64)})
	member := "main/binary-amd64/Packages"
	releaseText, h := makeReleaseByHash(member, pkgs)
	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	env.fetcher.fail404(base + "main/binary-amd64/by-hash/SHA256/" + h)
	env.fetcher.put(base+member, pkgs)

	if err := ad.Run(ctx, env.suite, releaseText, "", ""); err != nil {
		t.Fatalf("by-hash 404 fallback should succeed; got %v", err)
	}
	if strings.Contains(logbuf.String(), "adoption_member_skipped") {
		t.Errorf("by-hash 404 fallback wrongly emitted adoption_member_skipped:\n%s", logbuf.String())
	}
}

// TestAdopter_ByHashWrongBytesNoPoolPollution proves the by-hash probe
// uses the safe finalize: when the by-hash URL serves bytes whose hash
// differs from the declared sha256, those bytes must NEVER land in
// pool/, and adoption falls back to the (correct) plain-path fetch.
func TestAdopter_ByHashWrongBytesNoPoolPollution(t *testing.T) {
	ctx := context.Background()
	env := newAdoptionTestEnv(t)
	pkgs := fakePackagesStanzas(map[string]string{"pool/main/f/foo/foo_1.deb": strings.Repeat("a", 64)})
	member := "main/binary-amd64/Packages"
	releaseText, h := makeReleaseByHash(member, pkgs)

	// Wrong bytes of the SAME length as the declared body, so the hash
	// check (not the size check) is what rejects the by-hash response.
	wrong := bytes.Repeat([]byte("Z"), len(pkgs))
	wrongHash := shaOf(wrong)
	if wrongHash == h {
		t.Fatal("test setup bug: wrong bytes collide with declared hash")
	}
	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	env.fetcher.put(base+"main/binary-amd64/by-hash/SHA256/"+h, wrong) // by-hash serves wrong content
	env.fetcher.put(base+member, pkgs)                                 // path serves the real content

	if err := env.adopter.Run(ctx, env.suite, releaseText, "", ""); err != nil {
		t.Fatalf("should adopt via path after by-hash mismatch; got %v", err)
	}
	if ok, err := env.cache.BlobExists(wrongHash); err != nil {
		t.Fatal(err)
	} else if ok {
		t.Errorf("wrong by-hash bytes (%s) leaked into pool/ — FinalizeExpectingHash should have prevented this", wrongHash)
	}
	if ok, err := env.cache.BlobExists(h); err != nil || !ok {
		t.Errorf("declared Packages blob %s missing from pool after path fallback (ok=%v err=%v)", h, ok, err)
	}
}

func TestAdopter_PoolReuseSkipsFetch(t *testing.T) {
	// Two adoptions of the same content: the second should reuse the
	// pool blob and skip the upstream fetch. Use a Sources path
	// (not Packages) so step 8 doesn't try to ParsePackages on the
	// opaque test body.
	env := newAdoptionTestEnv(t)
	body := []byte("same Sources content twice")
	r1, _ := makeRelease(map[string][]byte{"main/source/Sources": body})
	env.fetcher.put("http://archive.ubuntu.com/ubuntu/dists/noble/main/source/Sources", body)

	if err := env.adopter.Run(context.Background(), env.suite, r1, "etag1", ""); err != nil {
		t.Fatalf("Run #1: %v", err)
	}
	firstCalls := env.fetcher.calls.Load()
	if firstCalls != 1 {
		t.Fatalf("first run fetch calls = %d, want 1", firstCalls)
	}

	// Second adoption: same member content, but a different InRelease
	// body so the candidate row is distinct on the natural-key UNIQUE.
	r2 := append([]byte{}, r1...)
	r2 = append(r2, '\n')
	if err := env.adopter.Run(context.Background(), env.suite, r2, "etag2", ""); err != nil {
		t.Fatalf("Run #2: %v", err)
	}
	if got := env.fetcher.calls.Load(); got != firstCalls {
		t.Errorf("second adoption did %d more fetches, expected pool reuse",
			got-firstCalls)
	}
}

func TestAdopter_PoolCorruptionDetectedAndRefetched(t *testing.T) {
	env := newAdoptionTestEnv(t)
	// Use a Sources member so step 8 doesn't try to parse the
	// opaque test body. Pool-corruption defense is an §7.5 step 5
	// concern; whether the file is Packages or Sources doesn't
	// affect the rehash-on-reuse logic.
	declared := []byte("real Sources content")
	corruptBody := []byte("rotted bytes that don't match declared")
	releaseText, hashes := makeRelease(map[string][]byte{
		"main/source/Sources": declared,
	})
	declaredHash := hashes["main/source/Sources"]
	env.fetcher.put("http://archive.ubuntu.com/ubuntu/dists/noble/main/source/Sources", declared)

	// Plant a corrupted file at pool/<declaredHash> BEFORE adoption.
	// Adoption's rehash-on-reuse must detect the mismatch, evict, and
	// refetch from upstream.
	poolPath := env.cache.BlobPath(declaredHash)
	if err := os.MkdirAll(filepath.Dir(poolPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(poolPath, corruptBody, 0o640); err != nil {
		t.Fatal(err)
	}

	if err := env.adopter.Run(context.Background(), env.suite, releaseText, "", ""); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// The pool blob must now hold the actual declared content.
	got, err := os.ReadFile(poolPath)
	if err != nil {
		t.Fatalf("read pool blob after refetch: %v", err)
	}
	if string(got) != string(declared) {
		t.Errorf("pool blob still corrupt after adoption: %q", got)
	}
	// One fetch should have happened (the refetch), not zero (false
	// reuse) and not more than one.
	if got := env.fetcher.calls.Load(); got != 1 {
		t.Errorf("fetch calls after corruption refetch = %d, want 1", got)
	}
}

func TestAdopter_RejectsUnsetDependencies(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*AdoptionConfig)
	}{
		{"nil cache", func(c *AdoptionConfig) { c.Cache = nil }},
		{"nil fetcher", func(c *AdoptionConfig) { c.Fetcher = nil }},
		{"nil verifier", func(c *AdoptionConfig) { c.Verifier = nil }},
		{"nil hostlimiter", func(c *AdoptionConfig) { c.HostLimiter = nil }},
		{"negative max", func(c *AdoptionConfig) { c.MaxConcurrent = -1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			c, _ := cache.Open(context.Background(), dir, discardLogger())
			t.Cleanup(func() { _ = c.Close() })
			cfg := AdoptionConfig{
				Cache:       c,
				Fetcher:     newFakeFetcher(),
				Verifier:    passThroughVerifier{},
				HostLimiter: hostsem.New(1),
				Logger:      discardLogger(),
			}
			tc.mutate(&cfg)
			if _, err := NewAdopter(cfg); err == nil {
				t.Errorf("expected error, got nil")
			}
		})
	}
}

// blockReq is the rendezvous point between a blockingFetcher.Fetch
// call and the test that wants to gate it. Each Fetch publishes one
// blockReq onto its pending channel, then waits on release before
// returning the canned body.
type blockReq struct{ release chan struct{} }

// blockingFetcher gates each Fetch through a blockReq that the test
// releases when it wants the fetch to complete.
type blockingFetcher struct {
	mu      sync.Mutex
	bodies  map[string][]byte
	pending chan blockReq
}

func (b *blockingFetcher) put(url string, body []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.bodies == nil {
		b.bodies = map[string][]byte{}
	}
	b.bodies[url] = body
}

func (b *blockingFetcher) Fetch(ctx context.Context, target *fetch.Target, dst fetch.FetchDst) (*fetch.FetchResult, error) {
	b.mu.Lock()
	body, ok := b.bodies[target.URL]
	b.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("blockingFetcher: no canned for %q", target.URL)
	}
	req := blockReq{release: make(chan struct{})}
	select {
	case b.pending <- req:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-req.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if _, err := dst.Write(body); err != nil {
		return nil, err
	}
	return &fetch.FetchResult{Status: 200, ContentLength: int64(len(body))}, nil
}

// blobsInPool counts files under pool/. Tests use it to verify that
// failure paths do not leave half-promoted blobs on disk.
func blobsInPool(t *testing.T, c *cache.Cache) int {
	t.Helper()
	root := filepath.Join(c.Dir(), "pool")
	count := 0
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if !info.IsDir() {
			count++
		}
		return nil
	})
	return count
}

func TestAdopter_PackageHash_DedupAcrossVariants(t *testing.T) {
	// Same .deb declared in Packages and Packages.gz must dedupe to
	// exactly one package_hash row — the primary key would otherwise
	// fail the atomic flip.
	env := newAdoptionTestEnv(t)
	debHash := strings.Repeat("c", 64)
	stanzas := fakePackagesStanzas(map[string]string{
		"pool/main/c/cab/cab.deb": debHash,
	})
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages":    stanzas,
		"main/binary-amd64/Packages.gz": gzipBytes(stanzas),
	})
	env.fetcher.put("http://archive.ubuntu.com/ubuntu/dists/noble/main/binary-amd64/Packages", stanzas)
	env.fetcher.put("http://archive.ubuntu.com/ubuntu/dists/noble/main/binary-amd64/Packages.gz", gzipBytes(stanzas))

	if err := env.adopter.Run(context.Background(), env.suite, releaseText, "", ""); err != nil {
		t.Fatalf("Run: %v", err)
	}
	sf, _ := env.cache.GetSuiteFreshness(context.Background(),
		env.suite.CanonicalScheme, env.suite.CanonicalHost, env.suite.SuitePath)
	if sf.CurrentSnapshotID == nil {
		t.Fatal("adoption didn't flip pointer")
	}
	ph, err := env.cache.GetPackageHash(context.Background(),
		env.suite.CanonicalScheme, env.suite.CanonicalHost,
		"/ubuntu/pool/main/c/cab/cab.deb", *sf.CurrentSnapshotID)
	if err != nil {
		t.Fatalf("GetPackageHash: %v", err)
	}
	if ph.DeclaredSHA256 != debHash {
		t.Errorf("declared = %s, want %s", ph.DeclaredSHA256, debHash)
	}
}

func TestAdopter_PackageHash_ConflictAcrossVariants(t *testing.T) {
	// Pathological: two Packages variants declare DIFFERENT SHA256
	// for the same .deb. apt would reject this; adoption must too.
	env := newAdoptionTestEnv(t)
	debA := strings.Repeat("a", 64)
	debB := strings.Repeat("b", 64)
	pkgsA := fakePackagesStanzas(map[string]string{"pool/main/x/x.deb": debA})
	pkgsB := fakePackagesStanzas(map[string]string{"pool/main/x/x.deb": debB})
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages":    pkgsA,
		"main/binary-amd64/Packages.gz": gzipBytes(pkgsB),
	})
	env.fetcher.put("http://archive.ubuntu.com/ubuntu/dists/noble/main/binary-amd64/Packages", pkgsA)
	env.fetcher.put("http://archive.ubuntu.com/ubuntu/dists/noble/main/binary-amd64/Packages.gz", gzipBytes(pkgsB))

	err := env.adopter.Run(context.Background(), env.suite, releaseText, "", "")
	if !errors.Is(err, ErrAdoptionParseFailed) {
		t.Errorf("got %v, want ErrAdoptionParseFailed", err)
	}
}

func TestAdopter_PackageHash_NonStandardSuiteSkips(t *testing.T) {
	// Suite path lacks the "/dists/<codename>" convention. Adoption
	// still succeeds; package_hash is empty (best-effort skip).
	env := newAdoptionTestEnv(t)
	env.suite = SuiteRef{
		CanonicalScheme: "http",
		CanonicalHost:   "weird.example",
		SuitePath:       "/some/non-standard/path",
	}
	debHash := strings.Repeat("d", 64)
	stanzas := fakePackagesStanzas(map[string]string{"pool/foo.deb": debHash})
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": stanzas,
	})
	env.fetcher.put("http://weird.example/some/non-standard/path/main/binary-amd64/Packages", stanzas)

	trackSuite(t, env.cache, env.suite)
	if err := env.adopter.Run(context.Background(), env.suite, releaseText, "", ""); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// snapshot_member rows still exist — snapshot adopted normally.
	sf, _ := env.cache.GetSuiteFreshness(context.Background(),
		env.suite.CanonicalScheme, env.suite.CanonicalHost, env.suite.SuitePath)
	if sf.CurrentSnapshotID == nil {
		t.Fatal("non-standard suite path failed to adopt")
	}
	// Probing for the .deb's package_hash returns ErrNotFound — step
	// 8 was skipped without error.
	_, err := env.cache.GetPackageHash(context.Background(),
		env.suite.CanonicalScheme, env.suite.CanonicalHost,
		"/pool/foo.deb", *sf.CurrentSnapshotID)
	if !errors.Is(err, cache.ErrNotFound) {
		t.Errorf("expected no package_hash row, got err=%v", err)
	}
}

func TestAdopter_PackageHash_GzipDecompressionWorks(t *testing.T) {
	// End-to-end check that gzip decompression actually happens — the
	// happy path test covers it, but this isolates the decompression
	// step (only Packages.gz, no plain Packages).
	env := newAdoptionTestEnv(t)
	debHash := strings.Repeat("e", 64)
	stanzas := fakePackagesStanzas(map[string]string{
		"pool/main/g/gz/gz.deb": debHash,
	})
	gz := gzipBytes(stanzas)
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages.gz": gz,
	})
	env.fetcher.put("http://archive.ubuntu.com/ubuntu/dists/noble/main/binary-amd64/Packages.gz", gz)

	if err := env.adopter.Run(context.Background(), env.suite, releaseText, "", ""); err != nil {
		t.Fatalf("Run: %v", err)
	}
	sf, _ := env.cache.GetSuiteFreshness(context.Background(),
		env.suite.CanonicalScheme, env.suite.CanonicalHost, env.suite.SuitePath)
	if sf.CurrentSnapshotID == nil {
		t.Fatal("adoption didn't flip pointer")
	}
	ph, err := env.cache.GetPackageHash(context.Background(),
		env.suite.CanonicalScheme, env.suite.CanonicalHost,
		"/ubuntu/pool/main/g/gz/gz.deb", *sf.CurrentSnapshotID)
	if err != nil {
		t.Fatalf("GetPackageHash: %v", err)
	}
	if ph.DeclaredSHA256 != debHash {
		t.Errorf("declared = %s, want %s", ph.DeclaredSHA256, debHash)
	}
}

func TestAdopter_PackageHash_GzipTrailingNulPadding(t *testing.T) {
	// ClickHouse serves Packages.gz with trailing NUL bytes covered by its
	// InRelease hash. Adoption accepts that padding after a valid member.
	env := newAdoptionTestEnv(t)
	debHash := strings.Repeat("e", 64)
	stanzas := fakePackagesStanzas(map[string]string{
		"pool/main/c/clickhouse/clickhouse.deb": debHash,
	})
	gz := append(gzipBytes(stanzas), make([]byte, 3057)...)
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages.gz": gz,
	})
	env.fetcher.put("http://archive.ubuntu.com/ubuntu/dists/noble/main/binary-amd64/Packages.gz", gz)

	if err := env.adopter.Run(context.Background(), env.suite, releaseText, "", ""); err != nil {
		t.Fatalf("Run: %v", err)
	}
	sf, err := env.cache.GetSuiteFreshness(context.Background(),
		env.suite.CanonicalScheme, env.suite.CanonicalHost, env.suite.SuitePath)
	if err != nil {
		t.Fatal(err)
	}
	if sf.CurrentSnapshotID == nil {
		t.Fatal("adoption didn't flip pointer")
	}
	ph, err := env.cache.GetPackageHash(context.Background(),
		env.suite.CanonicalScheme, env.suite.CanonicalHost,
		"/ubuntu/pool/main/c/clickhouse/clickhouse.deb", *sf.CurrentSnapshotID)
	if err != nil {
		t.Fatalf("GetPackageHash: %v", err)
	}
	if ph.DeclaredSHA256 != debHash {
		t.Errorf("declared = %s, want %s", ph.DeclaredSHA256, debHash)
	}
	// Padding remains part of the content-addressed blob served to clients.
	cached, err := os.ReadFile(env.cache.BlobPath(shaOf(gz)))
	if err != nil || !bytes.Equal(cached, gz) {
		t.Fatalf("cached padded blob changed: %v", err)
	}
}

func TestAdopter_PackageHash_GzipConcatenatedMultiMember(t *testing.T) {
	// Genuine concatenated multi-member .gz files (both with and without
	// trailing NUL padding after the final member) must decompress all
	// members into a combined Packages stream.
	for _, trailingNuls := range []int{0, 1024} {
		name := "no_padding"
		if trailingNuls > 0 {
			name = "with_trailing_nuls"
		}
		t.Run(name, func(t *testing.T) {
			env := newAdoptionTestEnv(t)
			hashA := strings.Repeat("a", 64)
			hashB := strings.Repeat("b", 64)
			member1 := gzipBytes(fakePackagesStanzas(map[string]string{
				"pool/main/a/alpha/alpha.deb": hashA,
			}))
			member2 := gzipBytes(fakePackagesStanzas(map[string]string{
				"pool/main/b/beta/beta.deb": hashB,
			}))
			gz := append(append([]byte{}, member1...), member2...)
			if trailingNuls > 0 {
				gz = append(gz, make([]byte, trailingNuls)...)
			}
			releaseText, _ := makeRelease(map[string][]byte{
				"main/binary-amd64/Packages.gz": gz,
			})
			env.fetcher.put("http://archive.ubuntu.com/ubuntu/dists/noble/main/binary-amd64/Packages.gz", gz)

			if err := env.adopter.Run(context.Background(), env.suite, releaseText, "", ""); err != nil {
				t.Fatalf("Run: %v", err)
			}
			sf, err := env.cache.GetSuiteFreshness(context.Background(),
				env.suite.CanonicalScheme, env.suite.CanonicalHost, env.suite.SuitePath)
			if err != nil {
				t.Fatal(err)
			}
			if sf.CurrentSnapshotID == nil {
				t.Fatal("adoption didn't flip pointer")
			}
			for path, wantHash := range map[string]string{
				"/ubuntu/pool/main/a/alpha/alpha.deb": hashA,
				"/ubuntu/pool/main/b/beta/beta.deb":   hashB,
			} {
				ph, err := env.cache.GetPackageHash(context.Background(),
					env.suite.CanonicalScheme, env.suite.CanonicalHost,
					path, *sf.CurrentSnapshotID)
				if err != nil {
					t.Fatalf("GetPackageHash(%s): %v", path, err)
				}
				if ph.DeclaredSHA256 != wantHash {
					t.Errorf("GetPackageHash(%s) = %s, want %s", path, ph.DeclaredSHA256, wantHash)
				}
			}
		})
	}
}

func TestAdopter_PackageHash_GzipTrailingGarbageRejected(t *testing.T) {
	// Non-NUL trailing garbage (including non-NUL bytes or a second gzip
	// member preceded by NUL padding) must still fail decompression with
	// ErrAdoptionParseFailed / gzip.ErrHeader.
	member := gzipBytes(fakePackagesStanzas(map[string]string{
		"pool/main/g/gz/gz.deb": strings.Repeat("e", 64),
	}))
	cases := []struct {
		name string
		tail []byte
	}{
		{"immediate_non_nul_garbage", []byte("not-a-gzip-member")},
		{"nul_followed_by_garbage", append(make([]byte, 128), []byte("garbage")...)},
		{"nul_followed_by_second_member", append(make([]byte, 128), member...)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newAdoptionTestEnv(t)
			gz := append(append([]byte{}, member...), tc.tail...)
			releaseText, _ := makeRelease(map[string][]byte{
				"main/binary-amd64/Packages.gz": gz,
			})
			env.fetcher.put("http://archive.ubuntu.com/ubuntu/dists/noble/main/binary-amd64/Packages.gz", gz)

			err := env.adopter.Run(context.Background(), env.suite, releaseText, "", "")
			if !errors.Is(err, ErrAdoptionParseFailed) {
				t.Fatalf("got %v, want ErrAdoptionParseFailed", err)
			}
			if !errors.Is(err, gzip.ErrHeader) {
				t.Errorf("got %v, want wrapped gzip.ErrHeader", err)
			}
		})
	}
}

func TestRepoRootFromSuitePath(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantOk  bool
		descrip string
	}{
		{"/ubuntu/dists/noble", "/ubuntu/", true, "ubuntu standard"},
		{"/debian/dists/bookworm-updates", "/debian/", true, "debian-updates"},
		{"/dists/foo", "/", true, "root-level dists"},
		{"/some/non/standard", "", false, "no /dists/ segment"},
		{"", "", false, "empty"},
	}
	for _, tc := range cases {
		t.Run(tc.descrip, func(t *testing.T) {
			got, ok := repoRootFromSuitePath(tc.in)
			if got != tc.want || ok != tc.wantOk {
				t.Errorf("repoRootFromSuitePath(%q) = (%q, %v), want (%q, %v)",
					tc.in, got, ok, tc.want, tc.wantOk)
			}
		})
	}
}

func TestIsPackagesMember(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"main/binary-amd64/Packages", true},
		{"main/binary-amd64/Packages.gz", true},
		{"main/binary-amd64/Packages.xz", true},   // SPEC3 §7.5.2: xz now supported
		{"main/binary-amd64/Packages.bz2", false}, // bz2 still unsupported
		{"main/binary-amd64/Sources", false},
		{"main/source/Sources", false},
		{"main/i18n/Translation-en", false},
		{"main/Contents-amd64.gz", false},
		{"Packages", true}, // root-level
		{"", false},
	}
	for _, tc := range cases {
		got := isPackagesMember(tc.path)
		if got != tc.want {
			t.Errorf("isPackagesMember(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

// TestIsPackagesBasename covers the SPEC3 §7.5.4 coverage detection
// helper. A Packages-prefixed basename — including unsupported
// compressions — must return true so a directory whose only variant
// is e.g. Packages.bz2 still flips coverage_complete to false instead
// of silently slipping through.
func TestIsPackagesBasename(t *testing.T) {
	cases := []struct {
		base string
		want bool
	}{
		{"Packages", true},
		{"Packages.gz", true},
		{"Packages.xz", true},
		{"Packages.bz2", true},
		{"Packages.zst", true},
		{"Packages.lz4", true},
		// Common false positives that must not match:
		{"Packages.", false}, // trailing dot but no extension
		{"PackagesFoo", false},
		{"Sources", false},
		{"NotPackages", false},
		{"", false},
		{"Release", false},
		{"InRelease", false},
	}
	for _, tc := range cases {
		got := isPackagesBasename(tc.base)
		if got != tc.want {
			t.Errorf("isPackagesBasename(%q) = %v, want %v", tc.base, got, tc.want)
		}
	}
}

func TestByHashAliasPath(t *testing.T) {
	cases := []struct {
		path, sha, want string
	}{
		{"main/binary-amd64/Packages", "abc", "main/binary-amd64/by-hash/SHA256/abc"},
		{"main/source/Sources", "def", "main/source/by-hash/SHA256/def"},
		// Suite-root members alias under the suite root's own by-hash
		// dir — apt requests dists/<suite>/by-hash/SHA256/<h> for
		// root-level Contents-* (SPEC6_7 §4; proven by the 2026-06-09
		// incident request logs). The old "" special case denied root
		// members both the adoption-time by-hash probe and the alias.
		{"Contents-amd64.gz", "ghi", "by-hash/SHA256/ghi"},
		{"", "x", ""}, // empty → skip
	}
	for _, tc := range cases {
		got := byHashAliasPath(tc.path, tc.sha)
		if got != tc.want {
			t.Errorf("byHashAliasPath(%q, %q) = %q, want %q", tc.path, tc.sha, got, tc.want)
		}
	}
}

func TestBuildMemberURL(t *testing.T) {
	cases := []struct {
		suite SuiteRef
		rel   string
		want  string
	}{
		{
			SuiteRef{CanonicalScheme: "http", CanonicalHost: "archive.ubuntu.com", SuitePath: "/ubuntu/dists/noble"},
			"main/binary-amd64/Packages",
			"http://archive.ubuntu.com/ubuntu/dists/noble/main/binary-amd64/Packages",
		},
		{
			// Trailing slash on suite path should not double up.
			SuiteRef{CanonicalScheme: "https", CanonicalHost: "deb.debian.org", SuitePath: "/debian/dists/bookworm/"},
			"main/binary-amd64/Packages.gz",
			"https://deb.debian.org/debian/dists/bookworm/main/binary-amd64/Packages.gz",
		},
	}
	for _, tc := range cases {
		got := buildMemberURL(tc.suite, tc.rel)
		if got != tc.want {
			t.Errorf("buildMemberURL = %q, want %q", got, tc.want)
		}
	}
}

// SPEC4 §12.1: blobHeartbeatTracker is a small mutex-guarded slice; its
// Add/Snapshot semantics are critical to the §7.5.2 heartbeat correctness.

func TestBlobHeartbeatTracker_AddAndSnapshot(t *testing.T) {
	tr := &blobHeartbeatTracker{}
	if got := tr.Snapshot(); got != nil {
		t.Errorf("empty tracker Snapshot = %v, want nil", got)
	}
	tr.Add("aa")
	tr.Add("bb")
	tr.Add("") // empty hashes are ignored — Add no-ops
	tr.Add("cc")
	got := tr.Snapshot()
	if len(got) != 3 {
		t.Errorf("len = %d, want 3 (empty add must not be tracked)", len(got))
	}
	want := []string{"aa", "bb", "cc"}
	for i, h := range want {
		if got[i] != h {
			t.Errorf("got[%d] = %q, want %q", i, got[i], h)
		}
	}

	// Snapshot must be a copy: mutating it must not affect subsequent
	// Snapshots.
	got[0] = "MUTATED"
	got2 := tr.Snapshot()
	if got2[0] != "aa" {
		t.Errorf("Snapshot returned an aliased slice; mutating one slot affected the next Snapshot")
	}
}

func TestBlobHeartbeatTracker_ConcurrentAddSnapshot(t *testing.T) {
	tr := &blobHeartbeatTracker{}
	var wg sync.WaitGroup
	const N = 100
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < N; i++ {
			tr.Add(fmt.Sprintf("hash-%04d", i))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < N; i++ {
			_ = tr.Snapshot() // -race verifies no data race against Add
		}
	}()
	wg.Wait()
	got := tr.Snapshot()
	if len(got) != N {
		t.Errorf("post-concurrent len = %d, want %d", len(got), N)
	}
}

// SPEC4 §12.1: §7.5.2 site-6 ticker. We construct an Adopter with a
// short heartbeat_interval and call runHeartbeatTicker on it as a
// goroutine; assert at least N writes land on suite_snapshot.heartbeat_at
// within the test budget.

func TestRunHeartbeatTicker_AdvancesHeartbeatAt(t *testing.T) {
	dir := t.TempDir()
	c, err := cache.Open(context.Background(), dir, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	// Plant a candidate snapshot row directly. Use a non-FK inrelease
	// hash by inserting a blob row first.
	ctx := context.Background()
	hash := strings.Repeat("a", 64)
	if err := c.PutBlob(ctx, hash, 1); err != nil {
		t.Fatal(err)
	}
	id, _, err := c.InsertTrackedCandidateForTest(ctx, cache.SnapshotCandidate{
		CanonicalScheme: "http",
		CanonicalHost:   "tick.example",
		SuitePath:       "/p",
		InReleaseHash:   &hash,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Backdate heartbeat_at to epoch=1 so any ticker write produces a
	// large jump that's unambiguous at the suite_snapshot's
	// unix-seconds resolution.
	dbPath := filepath.Join(c.Dir(), "cache.db")
	{
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE suite_snapshot SET heartbeat_at = 1 WHERE snapshot_id = ?`, id); err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
	}

	logBuf := &bytes.Buffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, nil))
	a := &Adopter{
		cache:             c,
		logger:            logger,
		heartbeatInterval: 50 * time.Millisecond,
	}

	tickerCtx, tickerCancel := context.WithCancel(ctx)
	tickerDone := make(chan struct{})
	go func() {
		defer close(tickerDone)
		a.runHeartbeatTicker(tickerCtx, "test.example", id, nil)
	}()

	// Poll for the heartbeat_at write to land. Generous timeout for
	// slow CI; a healthy machine sees the first tick within 50-150ms.
	deadline := time.Now().Add(5 * time.Second)
	advanced := false
	for time.Now().Before(deadline) {
		if hb := readHeartbeatAtDirect(t, dbPath, id); hb > 1 {
			advanced = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	tickerCancel()

	if !advanced {
		t.Errorf("heartbeat_at did not advance from epoch=1 within 5s; ticker did not fire")
	}

	// Ticker must exit cleanly on cancel within a reasonable bound.
	select {
	case <-tickerDone:
	case <-time.After(2 * time.Second):
		t.Errorf("ticker did not exit within 2s of cancel")
	}
}

func TestRunHeartbeatTicker_DisabledWhenIntervalZero(t *testing.T) {
	dir := t.TempDir()
	c, err := cache.Open(context.Background(), dir, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	a := &Adopter{
		cache:             c,
		logger:            slog.Default(),
		heartbeatInterval: 0,
	}
	// Should return immediately. Run with cancelled ctx to be safe.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() {
		a.runHeartbeatTicker(ctx, "test.example", 1, nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(100 * time.Millisecond):
		t.Errorf("runHeartbeatTicker with zero interval did not return immediately")
	}
}

func TestRunHeartbeatTicker_ExitsOnCancelWithoutTickingMoreThanOnce(t *testing.T) {
	dir := t.TempDir()
	c, err := cache.Open(context.Background(), dir, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	a := &Adopter{
		cache:             c,
		logger:            slog.Default(),
		heartbeatInterval: 50 * time.Millisecond,
	}

	// Cancel the ctx immediately after spawning. The ticker should exit
	// having ticked zero or one times (the cancellation race window).
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		a.runHeartbeatTicker(ctx, "test.example", 99999 /*nonexistent snapshot id; HeartbeatSnapshot is a no-op*/, nil)
		close(done)
	}()
	cancel()

	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		t.Errorf("ticker did not exit within 200ms of cancel")
	}
}

// readHeartbeatAtDirect reads suite_snapshot.heartbeat_at via a
// short-lived sql.DB on the cache file path. The cache package's
// internal *sql.DB is unexported so tests use this side door.
func readHeartbeatAtDirect(t *testing.T, dbPath string, id int64) int64 {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()
	var hb int64
	if err := db.QueryRow(`SELECT heartbeat_at FROM suite_snapshot WHERE snapshot_id = ?`, id).Scan(&hb); err != nil {
		t.Fatalf("read heartbeat_at: %v", err)
	}
	return hb
}

// TestAdopter_MemberSkipped_404SkipsMidList verifies the SPEC2 §7.5.2
// (Phase 2 clarification) "4xx is skipped, not fatal" behavior: a
// declared Release member that the upstream returns 404 for is
// omitted from snapshot_member, the per-skip WARN line is emitted,
// and the adoption otherwise commits cleanly with skipped_count
// surfaced on adoption_success. Canonical real-world trigger: Ubuntu
// declaring uncompressed Contents-amd64 in Release while only
// shipping Contents-amd64.gz.
func TestAdopter_MemberSkipped_404SkipsMidList(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	dir := t.TempDir()
	c, err := cache.Open(context.Background(), dir, discardLogger())
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ff := newFakeFetcher()
	ad, err := NewAdopter(AdoptionConfig{
		Cache:       c,
		Fetcher:     ff,
		Verifier:    passThroughVerifier{},
		HostLimiter: hostsem.New(8),
		Logger:      logger,
	})
	if err != nil {
		t.Fatalf("NewAdopter: %v", err)
	}
	suite := SuiteRef{
		CanonicalScheme: "http",
		CanonicalHost:   "archive.ubuntu.com",
		SuitePath:       "/ubuntu/dists/noble",
	}

	debHash := strings.Repeat("a", 64)
	pkgs := fakePackagesStanzas(map[string]string{
		"pool/main/f/foo/foo_1.deb": debHash,
	})
	contents := []byte("phantom Contents-amd64 body upstream wont serve")
	src := []byte("Sources content")
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": pkgs,
		"main/Contents-amd64":        contents,
		"main/source/Sources":        src,
	})

	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	ff.put(base+"main/binary-amd64/Packages", pkgs)
	ff.fail404(base + "main/Contents-amd64")
	ff.put(base+"main/source/Sources", src)

	trackSuite(t, c, suite)
	if err := ad.Run(context.Background(), suite, releaseText, "etag-1", ""); err != nil {
		t.Fatalf("Run: %v (expected nil — 4xx members should skip, not abort)", err)
	}

	// Snapshot must be committed.
	sf, err := c.GetSuiteFreshness(context.Background(),
		suite.CanonicalScheme, suite.CanonicalHost, suite.SuitePath)
	if err != nil {
		t.Fatalf("GetSuiteFreshness: %v", err)
	}
	if sf.CurrentSnapshotID == nil {
		t.Fatal("current_snapshot_id not set after partial-skip adoption")
	}

	// snapshot_member must contain Packages and Sources but NOT
	// the skipped Contents-amd64.
	members, err := c.ListSnapshotMembers(context.Background(), *sf.CurrentSnapshotID)
	if err != nil {
		t.Fatalf("ListSnapshotMembers: %v", err)
	}
	var sawPackages, sawSources, sawContents bool
	for _, m := range members {
		switch m.Path {
		case "main/binary-amd64/Packages":
			sawPackages = true
		case "main/source/Sources":
			sawSources = true
		case "main/Contents-amd64":
			sawContents = true
		}
	}
	if !sawPackages {
		t.Error("Packages snapshot_member missing — should have been fetched and recorded")
	}
	if !sawSources {
		t.Error("Sources snapshot_member missing — should have been fetched and recorded")
	}
	if sawContents {
		t.Error("skipped Contents-amd64 unexpectedly recorded as snapshot_member")
	}

	// Logs: per-skip WARN with the right fields, plus the
	// fetched/skipped counts on adoption_success.
	out := logBuf.String()
	if !strings.Contains(out, `"msg":"adoption_member_skipped"`) {
		t.Errorf("expected adoption_member_skipped log, got:\n%s", out)
	}
	if !strings.Contains(out, `"path":"main/Contents-amd64"`) {
		t.Errorf("expected path=main/Contents-amd64 in skip log, got:\n%s", out)
	}
	if !strings.Contains(out, `"upstream_status":404`) {
		t.Errorf("expected upstream_status:404 in skip log, got:\n%s", out)
	}
	if !strings.Contains(out, `"skipped_count":1`) {
		t.Errorf("expected skipped_count:1 in adoption_success log, got:\n%s", out)
	}
	if !strings.Contains(out, `"fetched_count":2`) {
		t.Errorf("expected fetched_count:2 in adoption_success log, got:\n%s", out)
	}
}

// TestAdopter_MemberSkipped_5xxStillFatal verifies that 5xx upstream
// errors during member fetch remain fatal (the 4xx-skip path only
// applies to client-error 4xx). 5xx means "upstream is broken right
// now", which is exactly what the existing
// adoption_member_fetch_failed semantics already cover.
func TestAdopter_MemberSkipped_5xxStillFatal(t *testing.T) {
	env := newAdoptionTestEnv(t)
	pkgs := fakePackagesStanzas(map[string]string{
		"pool/main/f/foo/foo_1.deb": strings.Repeat("a", 64),
	})
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": pkgs,
	})
	env.fetcher.fail503("http://archive.ubuntu.com/ubuntu/dists/noble/main/binary-amd64/Packages")

	err := env.adopter.Run(context.Background(), env.suite, releaseText, "", "")
	if !errors.Is(err, ErrAdoptionMemberFetchFailed) {
		t.Errorf("Run err = %v, want wrapped ErrAdoptionMemberFetchFailed", err)
	}

	sf, err := env.cache.GetSuiteFreshness(context.Background(),
		env.suite.CanonicalScheme, env.suite.CanonicalHost, env.suite.SuitePath)
	if err == nil && sf != nil && sf.CurrentSnapshotID != nil {
		t.Errorf("current_snapshot_id unexpectedly set after 5xx fatal: %d", *sf.CurrentSnapshotID)
	}
}

// TestAdopter_MemberSkipped_AllMembers404Fails verifies the
// SPEC2 §7.5.2 all-skipped guard: if every declared member 4xx's, the
// adoption fails (still wrapped as ErrAdoptionMemberFetchFailed)
// rather than committing a useless empty snapshot. The realistic
// trigger is a misconfigured suite_path that points at a directory
// whose Release lists members the archive serves under a different
// prefix.
func TestAdopter_MemberSkipped_AllMembers404Fails(t *testing.T) {
	env := newAdoptionTestEnv(t)
	pkgs := fakePackagesStanzas(map[string]string{
		"pool/main/f/foo/foo_1.deb": strings.Repeat("a", 64),
	})
	src := []byte("Sources content")
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": pkgs,
		"main/source/Sources":        src,
	})
	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	env.fetcher.fail404(base + "main/binary-amd64/Packages")
	env.fetcher.fail404(base + "main/source/Sources")

	err := env.adopter.Run(context.Background(), env.suite, releaseText, "", "")
	if !errors.Is(err, ErrAdoptionGuardFailed) {
		t.Fatalf("Run err = %v, want ErrAdoptionGuardFailed (all-skipped guard)", err)
	}
	if !strings.Contains(err.Error(), "all 2 declared members returned 4xx") {
		t.Errorf("Run err = %q, want 'all 2 declared members returned 4xx' substring", err.Error())
	}

	sf, err := env.cache.GetSuiteFreshness(context.Background(),
		env.suite.CanonicalScheme, env.suite.CanonicalHost, env.suite.SuitePath)
	if err == nil && sf != nil && sf.CurrentSnapshotID != nil {
		t.Errorf("current_snapshot_id unexpectedly set after all-404 adoption: %d", *sf.CurrentSnapshotID)
	}
}

// TestAdopter_MemberSkipped_403StaysFatal verifies that 4xx codes
// other than 404/410 (here: 403 Forbidden) remain fatal even though
// they are 4xx-shaped. SPEC2 §7.5.2: only 404 and 410 mean "upstream
// declared but does not serve"; 401/403 indicate auth/policy and
// 408/425/429 indicate transient conditions, all of which would
// silently degrade the snapshot if treated as skip.
func TestAdopter_MemberSkipped_403StaysFatal(t *testing.T) {
	env := newAdoptionTestEnv(t)
	pkgs := fakePackagesStanzas(map[string]string{
		"pool/main/f/foo/foo_1.deb": strings.Repeat("a", 64),
	})
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": pkgs,
	})
	env.fetcher.failWith(
		"http://archive.ubuntu.com/ubuntu/dists/noble/main/binary-amd64/Packages",
		&fetch.StatusError{Code: 403},
	)

	err := env.adopter.Run(context.Background(), env.suite, releaseText, "", "")
	if !errors.Is(err, ErrAdoptionMemberFetchFailed) {
		t.Errorf("Run err = %v, want wrapped ErrAdoptionMemberFetchFailed (403 must not skip)", err)
	}

	sf, err := env.cache.GetSuiteFreshness(context.Background(),
		env.suite.CanonicalScheme, env.suite.CanonicalHost, env.suite.SuitePath)
	if err == nil && sf != nil && sf.CurrentSnapshotID != nil {
		t.Errorf("current_snapshot_id unexpectedly set after 403 fatal: %d", *sf.CurrentSnapshotID)
	}
}

// TestAdopter_MemberSkipped_PackagesDirSkipped_CoverageIncomplete
// verifies the SPEC3 §7.5.4 coverage-complete contract under SPEC2
// §7.5.2 skips: when one architecture's Packages 404s and another's
// fetches successfully, the resulting snapshot must have
// package_coverage_complete = false (the missing arch's directory
// belongs in the denominator). Earlier review caught a regression
// where buildPackageHashes was passed only the fetched member set
// and silently dropped 404'd directories from the count, letting
// strict mode (SPEC3 §6.1) refuse only the arches with package_hash
// rows while letting the missing arch fall through to trust-upstream.
func TestAdopter_MemberSkipped_PackagesDirSkipped_CoverageIncomplete(t *testing.T) {
	env := newAdoptionTestEnv(t)
	pkgsAmd64 := fakePackagesStanzas(map[string]string{
		"pool/main/f/foo/foo_1_amd64.deb": strings.Repeat("a", 64),
	})
	pkgsArm64 := fakePackagesStanzas(map[string]string{
		"pool/main/b/bar/bar_2_arm64.deb": strings.Repeat("b", 64),
	})
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": pkgsAmd64,
		"main/binary-arm64/Packages": pkgsArm64,
	})
	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	// arm64 fetches; amd64 404s.
	env.fetcher.put(base+"main/binary-arm64/Packages", pkgsArm64)
	env.fetcher.fail404(base + "main/binary-amd64/Packages")

	if err := env.adopter.Run(context.Background(), env.suite, releaseText, "", ""); err != nil {
		t.Fatalf("Run: %v (one Packages directory skipped should not abort adoption)", err)
	}

	sf, err := env.cache.GetSuiteFreshness(context.Background(),
		env.suite.CanonicalScheme, env.suite.CanonicalHost, env.suite.SuitePath)
	if err != nil {
		t.Fatalf("GetSuiteFreshness: %v", err)
	}
	if sf.CurrentSnapshotID == nil {
		t.Fatal("current_snapshot_id not set after partial-skip adoption")
	}
	snap, err := env.cache.GetSuiteSnapshot(context.Background(), *sf.CurrentSnapshotID)
	if err != nil {
		t.Fatalf("GetSuiteSnapshot: %v", err)
	}
	if snap.PackageCoverageComplete {
		t.Error("package_coverage_complete = true, want false (amd64/Packages was 404-skipped)")
	}
}

// SPEC6_5 §7.2: archFromFilteredPath classifies Release-member paths
// for the [adoption].architectures filter. The four shape patterns
// (Packages*, Packages.diff/Index, Sources*, Sources.diff/Index) report
// (arch, true); paths outside the filter scope report (_, false).
func TestArchFromFilteredPath(t *testing.T) {
	cases := []struct {
		name         string
		path         string
		wantArch     string
		wantFiltered bool
	}{
		// Filter scope — binary index files.
		{"binary-amd64-Packages", "main/binary-amd64/Packages", "amd64", true},
		{"binary-amd64-Packages.gz", "main/binary-amd64/Packages.gz", "amd64", true},
		{"binary-amd64-Packages.xz", "main/binary-amd64/Packages.xz", "amd64", true},
		{"binary-amd64-Packages.bz2", "main/binary-amd64/Packages.bz2", "amd64", true},
		{"binary-arm64-Packages.gz", "main/binary-arm64/Packages.gz", "arm64", true},
		{"binary-armhf-Packages.xz", "non-free/binary-armhf/Packages.xz", "armhf", true},
		{"binary-i386-pdiff-index", "contrib/binary-i386/Packages.diff/Index", "i386", true},
		{"d-i-binary-amd64", "main/debian-installer/binary-amd64/Packages.gz", "amd64", true},

		// Filter scope — source index files.
		{"source-Sources", "main/source/Sources", "source", true},
		{"source-Sources.gz", "main/source/Sources.gz", "source", true},
		{"source-Sources.xz", "main/source/Sources.xz", "source", true},
		{"source-pdiff-index", "main/source/Sources.diff/Index", "source", true},

		// SPEC6_7 §7 filter extension — per-arch optional members.
		// Foreign-arch Contents/cnf/dep11 are the bulk of the ~160
		// guaranteed-404 fetch attempts per Ubuntu suite when the
		// allowlist is set; filtering them makes the skip log/metric
		// high-signal.
		{"contents-amd64", "main/Contents-amd64.gz", "amd64", true},
		{"contents-root-level", "Contents-amd64.gz", "amd64", true},
		{"contents-uncompressed", "Contents-armhf", "armhf", true},
		{"contents-udeb", "main/Contents-udeb-ppc64el.gz", "ppc64el", true},
		{"cnf-commands", "main/cnf/Commands-amd64.xz", "amd64", true},
		{"dep11-components", "main/dep11/Components-arm64.yml.gz", "arm64", true},
		{"dep11-components-xz", "main/dep11/Components-amd64.yml.xz", "amd64", true},

		// arch "all" is exempt — arch:all content serves every client
		// arch, so an allowlist must never filter it. This holds for the
		// REQUIRED binary-all IndexTarget (arch-independent packages that
		// apt fetches alongside binary-<host-arch>) just as much as for
		// the optional Contents-all / Components-all members: skipping
		// binary-all/Packages publishes a snapshot that 404s `apt update`
		// for every client regardless of host arch.
		{"binary-all-Packages", "main/binary-all/Packages", "", false},
		{"binary-all-Packages.gz", "main/binary-all/Packages.gz", "", false},
		{"binary-all-Packages.xz", "main/binary-all/Packages.xz", "", false},
		{"binary-all-pdiff-index", "main/binary-all/Packages.diff/Index", "", false},
		{"d-i-binary-all", "main/debian-installer/binary-all/Packages.gz", "", false},
		{"contents-all", "main/Contents-all.gz", "", false},
		{"dep11-components-all", "main/dep11/Components-all.yml.gz", "", false},

		// Out of filter scope — kept regardless of allowlist.
		{"binary-amd64-Release", "main/binary-amd64/Release", "", false},
		{"dep11-icons-archless", "main/dep11/icons-64x64.tar.gz", "", false},
		{"i18n-translation", "main/i18n/Translation-en.bz2", "", false},
		{"per-component-Release", "main/Release", "", false},
		{"InRelease", "InRelease", "", false},
		{"empty", "", "", false},
		{"deeply-nested-no-arch", "foo/bar/baz/qux", "", false},

		// Defensive: a Packages file that's NOT under binary-<arch>/
		// shouldn't match the binary regex (the path shape is invalid
		// for a real apt repo, but the predicate must be precise).
		{"packages-no-arch-prefix", "main/Packages.gz", "", false},
		{"sources-no-source-prefix", "main/Sources.gz", "", false},

		// pdiff patch files (the *.gz under Packages.diff/) are NOT
		// the Index — they're individual patches and aren't subject
		// to the §7.2 filter (they're listed BY the Index, which is
		// already filtered).
		{"pdiff-patch-not-index", "main/binary-amd64/Packages.diff/2026-05-09-1234.56.gz", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotArch, gotFiltered := aptpath.FilteredArchitecture(testDistsSuite, tc.path)
			if gotArch != tc.wantArch || gotFiltered != tc.wantFiltered {
				t.Errorf("aptpath.FilteredArchitecture(%q) = (%q, %v), want (%q, %v)",
					tc.path, gotArch, gotFiltered, tc.wantArch, tc.wantFiltered)
			}
		})
	}
}

// SPEC6_5 §6.2.2 / §15 #6: with no [adoption].architectures filter set,
// every binary-<arch>/Packages declared in Release is adopted; the
// per-arch .debs land in package_hash on the new snapshot. The handler
// then validates them via the existing path-agnostic hook (§6.2 + the
// AIDEV-VERIFY check), and arm64-only or i386-only clients reach a
// validated-hit on the next request.
func TestAdopter_MultiArch_NoFilter_AllArchsAdopted(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	dir := t.TempDir()
	c, err := cache.Open(context.Background(), dir, discardLogger())
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ff := newFakeFetcher()
	ad, err := NewAdopter(AdoptionConfig{
		Cache:       c,
		Fetcher:     ff,
		Verifier:    passThroughVerifier{},
		HostLimiter: hostsem.New(8),
		Logger:      logger,
		// Architectures unset = filter inert.
	})
	if err != nil {
		t.Fatalf("NewAdopter: %v", err)
	}
	suite := SuiteRef{
		CanonicalScheme: "http",
		CanonicalHost:   "archive.ubuntu.com",
		SuitePath:       "/ubuntu/dists/noble",
	}

	debHashAmd64 := strings.Repeat("a", 64)
	debHashArm64 := strings.Repeat("b", 64)
	debHashI386 := strings.Repeat("c", 64)
	pkgsAmd64 := fakePackagesStanzas(map[string]string{
		"pool/main/f/foo/foo_1.0_amd64.deb": debHashAmd64,
	})
	pkgsArm64 := fakePackagesStanzas(map[string]string{
		"pool/main/f/foo/foo_1.0_arm64.deb": debHashArm64,
	})
	pkgsI386 := fakePackagesStanzas(map[string]string{
		"pool/main/f/foo/foo_1.0_i386.deb": debHashI386,
	})
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": pkgsAmd64,
		"main/binary-arm64/Packages": pkgsArm64,
		"main/binary-i386/Packages":  pkgsI386,
	})
	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	ff.put(base+"main/binary-amd64/Packages", pkgsAmd64)
	ff.put(base+"main/binary-arm64/Packages", pkgsArm64)
	ff.put(base+"main/binary-i386/Packages", pkgsI386)

	trackSuite(t, c, suite)
	if err := ad.Run(context.Background(), suite, releaseText, "etag-1", ""); err != nil {
		t.Fatalf("Run: %v", err)
	}

	sf, err := c.GetSuiteFreshness(context.Background(),
		suite.CanonicalScheme, suite.CanonicalHost, suite.SuitePath)
	if err != nil {
		t.Fatalf("GetSuiteFreshness: %v", err)
	}
	if sf.CurrentSnapshotID == nil {
		t.Fatal("current_snapshot_id not set")
	}
	snapshotID := *sf.CurrentSnapshotID

	for _, expected := range []struct {
		path string
		hash string
		arch string
	}{
		{"/ubuntu/pool/main/f/foo/foo_1.0_amd64.deb", debHashAmd64, "amd64"},
		{"/ubuntu/pool/main/f/foo/foo_1.0_arm64.deb", debHashArm64, "arm64"},
		{"/ubuntu/pool/main/f/foo/foo_1.0_i386.deb", debHashI386, "i386"},
	} {
		ph, err := c.GetPackageHash(context.Background(),
			suite.CanonicalScheme, suite.CanonicalHost, expected.path, snapshotID)
		if err != nil {
			t.Errorf("missing package_hash for %s (%s): %v", expected.path, expected.arch, err)
			continue
		}
		if ph.DeclaredSHA256 != expected.hash {
			t.Errorf("package_hash %s declared = %s, want %s",
				expected.path, ph.DeclaredSHA256, expected.hash)
		}
	}

	// No skips with the empty-filter config.
	out := logBuf.String()
	if strings.Contains(out, `"reason":"arch_not_in_allowlist"`) {
		t.Errorf("unexpected arch_not_in_allowlist log line with empty filter:\n%s", out)
	}
}

// SPEC6_5 §6.2.2 / §11 H10 / §15 #6: [adoption].architectures = ["amd64"]
// keeps only the amd64 Packages member; arm64 / i386 Packages are
// skipped at the filter step (no upstream fetch), no package_hash rows
// are inserted for the non-amd64 arches, and the per-skip Warn carries
// reason="arch_not_in_allowlist". The arm64-only client requesting an
// arm64 .deb falls through to trust-upstream Phase 1 with no
// regression vs Phase 6 default behavior (H10's exact disposition).
// SPEC6_8 serve-contract guard: missingRequestableIndexGroups flags
// declared IndexTarget groups that a configured client would request
// (allowlist arches + the always-required "all") but the snapshot didn't
// fetch — the condition that makes a committed snapshot 404 `apt update`.
func TestMissingRequestableIndexGroups(t *testing.T) {
	rm := func(path string) ReleaseMember { return ReleaseMember{Path: path} }
	amd64 := map[string]struct{}{"amd64": {}}
	amd64src := map[string]struct{}{"amd64": {}, "source": {}}
	cases := []struct {
		name      string
		declared  []ReleaseMember
		fetched   []ReleaseMember
		allowlist map[string]struct{}
		want      []string
	}{
		{
			// "all" is required even with NO allowlist — every client needs
			// arch-independent packages. binary-amd64 is tolerated here
			// (no filter scoping the cache to it).
			name:      "binary-all required even when allowlist unset",
			declared:  []ReleaseMember{rm("main/binary-amd64/Packages"), rm("main/binary-all/Packages")},
			fetched:   []ReleaseMember{rm("main/binary-amd64/Packages")},
			allowlist: nil,
			want:      []string{"main/binary-all/Packages"},
		},
		{
			// Without an allowlist, a declared-but-unfetched FOREIGN arch
			// (Ubuntu's binary-armhf 404s on the main archive) stays a
			// tolerated skip — the guard must not regress that.
			name:      "foreign arch tolerated when allowlist unset",
			declared:  []ReleaseMember{rm("main/binary-amd64/Packages"), rm("main/binary-armhf/Packages")},
			fetched:   []ReleaseMember{rm("main/binary-amd64/Packages")},
			allowlist: nil,
			want:      nil,
		},
		{
			name:      "binary-all declared but not fetched is flagged",
			declared:  []ReleaseMember{rm("main/binary-amd64/Packages"), rm("main/binary-all/Packages")},
			fetched:   []ReleaseMember{rm("main/binary-amd64/Packages")},
			allowlist: amd64,
			want:      []string{"main/binary-all/Packages"},
		},
		{
			name:      "binary-all fetched is fine",
			declared:  []ReleaseMember{rm("main/binary-amd64/Packages"), rm("main/binary-all/Packages")},
			fetched:   []ReleaseMember{rm("main/binary-amd64/Packages"), rm("main/binary-all/Packages")},
			allowlist: amd64,
			want:      nil,
		},
		{
			name:      "binary-all served by a compressed variant is fine",
			declared:  []ReleaseMember{rm("main/binary-all/Packages"), rm("main/binary-all/Packages.gz")},
			fetched:   []ReleaseMember{rm("main/binary-all/Packages.gz")},
			allowlist: amd64,
			want:      nil,
		},
		{
			name:      "allowlisted arch wholly absent is flagged",
			declared:  []ReleaseMember{rm("main/binary-amd64/Packages")},
			fetched:   nil,
			allowlist: amd64,
			want:      []string{"main/binary-amd64/Packages"},
		},
		{
			name:      "foreign arch absent is NOT flagged",
			declared:  []ReleaseMember{rm("main/binary-arm64/Packages")},
			fetched:   nil,
			allowlist: amd64,
			want:      nil,
		},
		{
			name:      "source absent is NOT flagged when source not allowlisted",
			declared:  []ReleaseMember{rm("main/source/Sources")},
			fetched:   nil,
			allowlist: amd64,
			want:      nil,
		},
		{
			name:      "source absent IS flagged when source allowlisted",
			declared:  []ReleaseMember{rm("main/source/Sources")},
			fetched:   nil,
			allowlist: amd64src,
			want:      []string{"main/source/Sources"},
		},
		{
			name:      "non-IndexTarget members are ignored",
			declared:  []ReleaseMember{rm("main/Contents-all.gz"), rm("InRelease")},
			fetched:   nil,
			allowlist: amd64,
			want:      nil,
		},
		{
			name: "multiple missing groups returned sorted",
			declared: []ReleaseMember{
				rm("universe/binary-all/Packages"),
				rm("main/binary-all/Packages"),
				rm("main/binary-amd64/Packages"),
			},
			fetched:   []ReleaseMember{rm("main/binary-amd64/Packages")},
			allowlist: amd64,
			want:      []string{"main/binary-all/Packages", "universe/binary-all/Packages"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := missingRequestableIndexGroups(testDistsSuite, tc.declared, tc.fetched, indexRequirements{allowlist: tc.allowlist})
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("missingRequestableIndexGroups() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAdopter_MultiArch_AllowlistFiltersOutOtherArchs(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	dir := t.TempDir()
	c, err := cache.Open(context.Background(), dir, discardLogger())
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ff := newFakeFetcher()
	ad, err := NewAdopter(AdoptionConfig{
		Cache:         c,
		Fetcher:       ff,
		Verifier:      passThroughVerifier{},
		HostLimiter:   hostsem.New(8),
		Logger:        logger,
		Architectures: []string{"amd64"},
	})
	if err != nil {
		t.Fatalf("NewAdopter: %v", err)
	}
	suite := SuiteRef{
		CanonicalScheme: "http",
		CanonicalHost:   "archive.ubuntu.com",
		SuitePath:       "/ubuntu/dists/noble",
	}

	debHashAmd64 := strings.Repeat("a", 64)
	debHashArm64 := strings.Repeat("b", 64)
	pkgsAmd64 := fakePackagesStanzas(map[string]string{
		"pool/main/f/foo/foo_1.0_amd64.deb": debHashAmd64,
	})
	pkgsArm64 := fakePackagesStanzas(map[string]string{
		"pool/main/f/foo/foo_1.0_arm64.deb": debHashArm64,
	})
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": pkgsAmd64,
		"main/binary-arm64/Packages": pkgsArm64,
	})
	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	ff.put(base+"main/binary-amd64/Packages", pkgsAmd64)
	// Deliberately seed arm64 too — the filter must skip without fetching.
	ff.put(base+"main/binary-arm64/Packages", pkgsArm64)

	trackSuite(t, c, suite)
	if err := ad.Run(context.Background(), suite, releaseText, "etag-1", ""); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Exactly one declared-member fetch (amd64). The arm64 path is
	// filtered upfront — no upstream call.
	if got := ff.calls.Load(); got != 1 {
		t.Errorf("fetch calls = %d, want 1 (arm64 should be filter-skipped without upstream contact)", got)
	}

	sf, err := c.GetSuiteFreshness(context.Background(),
		suite.CanonicalScheme, suite.CanonicalHost, suite.SuitePath)
	if err != nil {
		t.Fatalf("GetSuiteFreshness: %v", err)
	}
	if sf.CurrentSnapshotID == nil {
		t.Fatal("current_snapshot_id not set")
	}
	snapshotID := *sf.CurrentSnapshotID

	// amd64 .deb has a package_hash row.
	amd64Path := "/ubuntu/pool/main/f/foo/foo_1.0_amd64.deb"
	if _, err := c.GetPackageHash(context.Background(),
		suite.CanonicalScheme, suite.CanonicalHost, amd64Path, snapshotID); err != nil {
		t.Errorf("missing package_hash for amd64 .deb: %v", err)
	}

	// arm64 .deb has NO package_hash row (its Packages was never adopted).
	arm64Path := "/ubuntu/pool/main/f/foo/foo_1.0_arm64.deb"
	if _, err := c.GetPackageHash(context.Background(),
		suite.CanonicalScheme, suite.CanonicalHost, arm64Path, snapshotID); !errors.Is(err, cache.ErrNotFound) {
		t.Errorf("arm64 .deb should have no package_hash row, got err=%v (wanted ErrNotFound)", err)
	}

	// adoption_member_skipped Warn with the new reason.
	out := logBuf.String()
	if !strings.Contains(out, `"reason":"arch_not_in_allowlist"`) {
		t.Errorf("expected adoption_member_skipped reason=arch_not_in_allowlist, got:\n%s", out)
	}
	if !strings.Contains(out, `"architecture":"arm64"`) {
		t.Errorf("expected architecture=arm64 in skip log, got:\n%s", out)
	}
	if !strings.Contains(out, `"path":"main/binary-arm64/Packages"`) {
		t.Errorf("expected filtered arm64 Packages path in skip log, got:\n%s", out)
	}
	if !strings.Contains(out, `"skipped_count":1`) {
		t.Errorf("expected skipped_count:1 in adoption_success log, got:\n%s", out)
	}
}

// Incident 2026-06-14 regression guard: a Debian-style third-party repo
// (packages.microsoft.com) publishes a SEPARATE binary-all IndexTarget
// for its arch-independent packages, which apt fetches on every host
// alongside binary-<host-arch>. With [adoption].architectures=["amd64"]
// the arch filter MUST keep binary-all (pseudo-arch "all" is exempt) —
// filtering it publishes a snapshot that serves an authoritative 404 on
// dists/<suite>/main/binary-all/Packages and hard-fails `apt update` for
// the snapshot's whole lifetime. (Ubuntu's own archive never hit this:
// it folds arch:all into each binary-<arch> and publishes no binary-all.)
func TestAdopter_Allowlist_KeepsBinaryAllIndexTarget(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	dir := t.TempDir()
	c, err := cache.Open(context.Background(), dir, discardLogger())
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ff := newFakeFetcher()
	ad, err := NewAdopter(AdoptionConfig{
		Cache:         c,
		Fetcher:       ff,
		Verifier:      passThroughVerifier{},
		HostLimiter:   hostsem.New(8),
		Logger:        logger,
		Architectures: []string{"amd64"},
	})
	if err != nil {
		t.Fatalf("NewAdopter: %v", err)
	}
	suite := SuiteRef{
		CanonicalScheme: "https",
		CanonicalHost:   "packages.microsoft.com",
		SuitePath:       "/ubuntu/24.04/prod/dists/noble",
	}

	debHashAmd64 := strings.Repeat("a", 64)
	debHashAll := strings.Repeat("c", 64)
	pkgsAmd64 := fakePackagesStanzas(map[string]string{
		"pool/main/m/msopenjdk/msopenjdk-21_21.0.0_amd64.deb": debHashAmd64,
	})
	// The arch-independent package lives ONLY in binary-all/Packages.
	pkgsAll := fakePackagesStanzas(map[string]string{
		"pool/main/p/packages-microsoft-prod/packages-microsoft-prod_1.1_all.deb": debHashAll,
	})
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": pkgsAmd64,
		"main/binary-all/Packages":   pkgsAll,
	})
	base := "https://packages.microsoft.com/ubuntu/24.04/prod/dists/noble/"
	ff.put(base+"main/binary-amd64/Packages", pkgsAmd64)
	ff.put(base+"main/binary-all/Packages", pkgsAll)

	trackSuite(t, c, suite)
	if err := ad.Run(context.Background(), suite, releaseText, "etag-1", ""); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// BOTH IndexTargets fetched — binary-all is NOT filtered.
	if got := ff.calls.Load(); got != 2 {
		t.Errorf("fetch calls = %d, want 2 (binary-amd64 + binary-all, neither filtered)", got)
	}

	sf, err := c.GetSuiteFreshness(context.Background(),
		suite.CanonicalScheme, suite.CanonicalHost, suite.SuitePath)
	if err != nil {
		t.Fatalf("GetSuiteFreshness: %v", err)
	}
	if sf.CurrentSnapshotID == nil {
		t.Fatal("current_snapshot_id not set")
	}
	snapshotID := *sf.CurrentSnapshotID

	// The binary-all/Packages member is present in the snapshot — apt's
	// request for it resolves to a real blob, not a "not in snapshot" 404.
	if _, err := c.GetSnapshotMember(context.Background(), snapshotID, "main/binary-all/Packages"); err != nil {
		t.Errorf("binary-all/Packages missing from snapshot (would 404 apt update): %v", err)
	}

	// The arch:all .deb has a package_hash row (its index WAS adopted).
	allDebPath := "/ubuntu/24.04/prod/pool/main/p/packages-microsoft-prod/packages-microsoft-prod_1.1_all.deb"
	if _, err := c.GetPackageHash(context.Background(),
		suite.CanonicalScheme, suite.CanonicalHost, allDebPath, snapshotID); err != nil {
		t.Errorf("missing package_hash for arch:all .deb: %v", err)
	}

	// binary-all must NOT appear as an arch-filter skip.
	out := logBuf.String()
	if strings.Contains(out, `"path":"main/binary-all/Packages"`) &&
		strings.Contains(out, `"reason":"arch_not_in_allowlist"`) {
		t.Errorf("binary-all wrongly filtered by allowlist, got:\n%s", out)
	}
	if !strings.Contains(out, `"skipped_count":0`) {
		t.Errorf("expected skipped_count:0 (nothing skipped), got:\n%s", out)
	}
	// adoption_success records the effective allowlist so an operator can
	// see WHICH filter was applied without inferring it from skip lines.
	if !strings.Contains(out, `"architectures":["amd64"]`) {
		t.Errorf("expected adoption_success to record architectures:[amd64], got:\n%s", out)
	}
}

// SPEC6_8 serve-contract guard, end to end: under [adoption].architectures
// =["amd64"], if upstream transiently 404s the REQUIRED binary-all
// IndexTarget (a round-robin mirror mid-sync — the exact shape of the
// 2026-06-14 incident, but reached via the 4xx_index_target skip rather
// than the arch filter), adoption must DEFER rather than commit a snapshot
// that 404s `apt update`. The prior coherent snapshot keeps serving and
// the next freshness tick re-attempts.
func TestAdopter_Allowlist_BlocksPublishWhenBinaryAllUnavailable(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	dir := t.TempDir()
	c, err := cache.Open(context.Background(), dir, discardLogger())
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ff := newFakeFetcher()
	ad, err := NewAdopter(AdoptionConfig{
		Cache:                          c,
		Fetcher:                        ff,
		Verifier:                       passThroughVerifier{},
		HostLimiter:                    hostsem.New(8),
		Logger:                         logger,
		Architectures:                  []string{"amd64"},
		TolerateOptionalMemberFailures: true,
	})
	if err != nil {
		t.Fatalf("NewAdopter: %v", err)
	}
	suite := SuiteRef{
		CanonicalScheme: "https",
		CanonicalHost:   "packages.microsoft.com",
		SuitePath:       "/ubuntu/24.04/prod/dists/noble",
	}

	pkgsAmd64 := fakePackagesStanzas(map[string]string{
		"pool/main/m/msopenjdk/msopenjdk-21_21.0.0_amd64.deb": strings.Repeat("a", 64),
	})
	pkgsAll := fakePackagesStanzas(map[string]string{
		"pool/main/p/packages-microsoft-prod/packages-microsoft-prod_1.1_all.deb": strings.Repeat("c", 64),
	})
	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": pkgsAmd64,
		"main/binary-all/Packages":   pkgsAll,
	})
	base := "https://packages.microsoft.com/ubuntu/24.04/prod/dists/noble/"
	ff.put(base+"main/binary-amd64/Packages", pkgsAmd64)
	// binary-all unavailable from the mirror this tick (mid-sync 404).
	ff.fail404(base + "main/binary-all/Packages")

	err = ad.Run(context.Background(), suite, releaseText, "etag-1", "")
	if !errors.Is(err, ErrAdoptionGuardFailed) {
		t.Fatalf("want ErrAdoptionGuardFailed (deferred), got %v", err)
	}

	// No degraded snapshot adopted — the (here: nonexistent) prior keeps serving.
	sf, ferr := c.GetSuiteFreshness(context.Background(),
		suite.CanonicalScheme, suite.CanonicalHost, suite.SuitePath)
	if ferr == nil && sf.CurrentSnapshotID != nil {
		t.Errorf("degraded snapshot was committed (id=%d) — apt would 404 binary-all", *sf.CurrentSnapshotID)
	}

	// The block is logged at ERROR with the offending group, so it is
	// alertable and diagnosable.
	out := logBuf.String()
	if !strings.Contains(out, `"level":"ERROR"`) ||
		!strings.Contains(out, "adoption_blocked_serve_target_missing") ||
		!strings.Contains(out, `"group":"main/binary-all/Packages"`) {
		t.Errorf("expected ERROR adoption_blocked_serve_target_missing for binary-all group, got:\n%s", out)
	}
}

// fakeSourcesStanzas builds a minimal Sources-file body with one
// stanza per (Package, Directory) pair, each declaring the given
// (filename -> SHA256) entries in a Checksums-Sha256 block.
func fakeSourcesStanzas(stanzas []fakeSourceStanza) []byte {
	var sb strings.Builder
	for _, s := range stanzas {
		fmt.Fprintf(&sb, "Package: %s\n", s.pkg)
		fmt.Fprintf(&sb, "Directory: %s\n", s.directory)
		sb.WriteString("Checksums-Sha256:\n")
		for fn, h := range s.files {
			fmt.Fprintf(&sb, " %s 100 %s\n", h, fn)
		}
		sb.WriteString("\n")
	}
	return []byte(sb.String())
}

type fakeSourceStanza struct {
	pkg       string
	directory string
	files     map[string]string // filename -> sha256
}

// SPEC6_5 §7.1: a Release-listed Sources file is fetched, parsed, and
// its declared artifacts (.dsc + tarballs) get package_hash rows with
// Architecture="source". The serve-time validation hook then operates
// on those paths exactly like binary .deb paths (handler.go is path-
// agnostic at the validation step — see AIDEV-VERIFY in §6.2).
func TestAdopter_Sources_HappyPath(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	dir := t.TempDir()
	c, err := cache.Open(context.Background(), dir, discardLogger())
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ff := newFakeFetcher()
	ad, err := NewAdopter(AdoptionConfig{
		Cache:       c,
		Fetcher:     ff,
		Verifier:    passThroughVerifier{},
		HostLimiter: hostsem.New(8),
		Logger:      logger,
	})
	if err != nil {
		t.Fatalf("NewAdopter: %v", err)
	}
	suite := SuiteRef{
		CanonicalScheme: "http",
		CanonicalHost:   "archive.ubuntu.com",
		SuitePath:       "/ubuntu/dists/noble",
	}

	dscHash := strings.Repeat("a", 64)
	tarHash := strings.Repeat("b", 64)
	patchHash := strings.Repeat("c", 64)
	srcBody := fakeSourcesStanzas([]fakeSourceStanza{
		{
			pkg:       "bash",
			directory: "pool/main/b/bash",
			files: map[string]string{
				"bash_5.1-2.dsc":        dscHash,
				"bash_5.1.orig.tar.xz":  tarHash,
				"bash_5.1-2.debian.tar": patchHash,
			},
		},
	})

	releaseText, _ := makeRelease(map[string][]byte{
		"main/source/Sources": srcBody,
	})
	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	ff.put(base+"main/source/Sources", srcBody)

	trackSuite(t, c, suite)
	if err := ad.Run(context.Background(), suite, releaseText, "etag-1", ""); err != nil {
		t.Fatalf("Run: %v", err)
	}

	sf, err := c.GetSuiteFreshness(context.Background(),
		suite.CanonicalScheme, suite.CanonicalHost, suite.SuitePath)
	if err != nil {
		t.Fatalf("GetSuiteFreshness: %v", err)
	}
	if sf.CurrentSnapshotID == nil {
		t.Fatal("current_snapshot_id not set after source adoption")
	}
	snapshotID := *sf.CurrentSnapshotID

	// Each declared source artifact has a package_hash row with
	// arch=source (for the .dsc + tarball + patch).
	for _, expected := range []struct {
		path string
		hash string
	}{
		{"/ubuntu/pool/main/b/bash/bash_5.1-2.dsc", dscHash},
		{"/ubuntu/pool/main/b/bash/bash_5.1.orig.tar.xz", tarHash},
		{"/ubuntu/pool/main/b/bash/bash_5.1-2.debian.tar", patchHash},
	} {
		ph, err := c.GetPackageHash(context.Background(),
			suite.CanonicalScheme, suite.CanonicalHost, expected.path, snapshotID)
		if err != nil {
			t.Errorf("missing package_hash for %s: %v", expected.path, err)
			continue
		}
		if ph.DeclaredSHA256 != expected.hash {
			t.Errorf("%s declared = %s, want %s", expected.path, ph.DeclaredSHA256, expected.hash)
		}
	}

	// source_parsed Debug log exists with the right shape.
	out := logBuf.String()
	if !strings.Contains(out, `"msg":"source_parsed"`) {
		t.Errorf("expected source_parsed log line, got:\n%s", out)
	}
	if !strings.Contains(out, `"stanza_count":1`) {
		t.Errorf("expected stanza_count:1, got:\n%s", out)
	}
	if !strings.Contains(out, `"package_hash_rows":3`) {
		t.Errorf("expected package_hash_rows:3, got:\n%s", out)
	}
}

// SPEC6_5 §11 H7: when Sources.gz and Sources.xz declare different
// SHA256 hashes for the same artifact path, the whole adoption fails
// with ErrAdoptionParseFailed and the prior snapshot continues to serve.
func TestAdopter_Sources_CrossVariantDisagreement(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	dir := t.TempDir()
	c, err := cache.Open(context.Background(), dir, discardLogger())
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ff := newFakeFetcher()
	ad, err := NewAdopter(AdoptionConfig{
		Cache:       c,
		Fetcher:     ff,
		Verifier:    passThroughVerifier{},
		HostLimiter: hostsem.New(8),
		Logger:      logger,
	})
	if err != nil {
		t.Fatalf("NewAdopter: %v", err)
	}
	suite := SuiteRef{
		CanonicalScheme: "http",
		CanonicalHost:   "archive.ubuntu.com",
		SuitePath:       "/ubuntu/dists/noble",
	}

	// Sources (plain) declares dsc with hashA; Sources.gz declares the
	// same dsc with hashB — a cross-declaration disagreement (also the
	// shape of an upstream that publishes two different orig tarballs
	// under one filename, e.g. packages.icinga.com's duplicate
	// icinga-director_1.11.1.orig.tar.gz). Source-package coverage is
	// best-effort (SPEC6_5 §10.2 / §11), so adoption must NOT fail the
	// whole suite: it logs source_hash_conflict, DROPS the conflicting
	// artifact (no package_hash row — never guesses a hash), and commits
	// the snapshot. Binary Packages disagreement stays fatal elsewhere.
	hashA := strings.Repeat("a", 64)
	hashB := strings.Repeat("b", 64)
	srcPlain := fakeSourcesStanzas([]fakeSourceStanza{
		{
			pkg:       "foo",
			directory: "pool/main/f/foo",
			files:     map[string]string{"foo_1.dsc": hashA},
		},
	})
	srcGzipped := fakeSourcesStanzas([]fakeSourceStanza{
		{
			pkg:       "foo",
			directory: "pool/main/f/foo",
			files:     map[string]string{"foo_1.dsc": hashB},
		},
	})
	srcGz := gzipBytes(srcGzipped)
	releaseText, _ := makeRelease(map[string][]byte{
		"main/source/Sources":    srcPlain,
		"main/source/Sources.gz": srcGz,
	})
	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	ff.put(base+"main/source/Sources", srcPlain)
	ff.put(base+"main/source/Sources.gz", srcGz)

	trackSuite(t, c, suite)
	if err := ad.Run(context.Background(), suite, releaseText, "etag-1", ""); err != nil {
		t.Fatalf("cross-declaration Sources disagreement must be tolerated, got %v", err)
	}

	// Suite adopted — the snapshot is committed despite the source
	// conflict (binary coverage, if any, is preserved).
	sf, err := c.GetSuiteFreshness(context.Background(),
		suite.CanonicalScheme, suite.CanonicalHost, suite.SuitePath)
	if err != nil || sf == nil || sf.CurrentSnapshotID == nil {
		t.Fatalf("suite not adopted despite tolerable source conflict: sf=%+v err=%v", sf, err)
	}

	// A source_hash_conflict WARN names the conflicting artifact.
	if !strings.Contains(logBuf.String(), "source_hash_conflict") {
		t.Errorf("expected a source_hash_conflict log line; got:\n%s", logBuf.String())
	}

	// The conflicting artifact has NO package_hash row — adoption drops
	// it rather than guessing which hash is right (falls back to
	// trust-on-fetch serving).
	if _, err := c.GetPackageHash(context.Background(),
		suite.CanonicalScheme, suite.CanonicalHost,
		"/ubuntu/pool/main/f/foo/foo_1.dsc", *sf.CurrentSnapshotID); !errors.Is(err, cache.ErrNotFound) {
		t.Errorf("conflicting dsc should have no package_hash row; GetPackageHash err = %v, want ErrNotFound", err)
	}
}

// TestAdopter_Sources_IntraFileOrigTarballConflict reproduces the exact
// packages.icinga.com defect: ONE Sources file with two source stanzas
// that both declare the same .orig.tar.gz path but with different
// SHA256 (two different orig tarballs published under one filename — a
// Debian Policy violation). The suite must still adopt: the conflicting
// orig artifact is dropped, but the good binary Packages coverage is
// preserved. This is the case REC #1 unmasked for icinga-jammy.
func TestAdopter_Sources_IntraFileOrigTarballConflict(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	dir := t.TempDir()
	c, err := cache.Open(context.Background(), dir, discardLogger())
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ff := newFakeFetcher()
	ad, err := NewAdopter(AdoptionConfig{
		Cache: c, Fetcher: ff, Verifier: passThroughVerifier{}, HostLimiter: hostsem.New(8), Logger: logger,
	})
	if err != nil {
		t.Fatalf("NewAdopter: %v", err)
	}
	suite := SuiteRef{CanonicalScheme: "http", CanonicalHost: "archive.ubuntu.com", SuitePath: "/ubuntu/dists/noble"}

	// One Sources file, two stanzas, same orig path, different hashes.
	hashA := strings.Repeat("a", 64)
	hashB := strings.Repeat("b", 64)
	orig := "icinga-director_1.11.1.orig.tar.gz"
	src := fakeSourcesStanzas([]fakeSourceStanza{
		{pkg: "icinga-director", directory: "pool/main/i/icinga-director", files: map[string]string{orig: hashA}},
		{pkg: "icinga-director", directory: "pool/main/i/icinga-director", files: map[string]string{orig: hashB}},
	})
	// A healthy binary Packages member whose coverage must survive.
	pkgs := fakePackagesStanzas(map[string]string{"pool/main/f/foo/foo_1.deb": strings.Repeat("c", 64)})

	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": pkgs,
		"main/source/Sources":        src,
	})
	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	ff.put(base+"main/binary-amd64/Packages", pkgs)
	ff.put(base+"main/source/Sources", src)

	trackSuite(t, c, suite)
	if err := ad.Run(context.Background(), suite, releaseText, "etag-1", ""); err != nil {
		t.Fatalf("intra-file orig conflict must be tolerated, got %v", err)
	}
	sf, err := c.GetSuiteFreshness(context.Background(), suite.CanonicalScheme, suite.CanonicalHost, suite.SuitePath)
	if err != nil || sf == nil || sf.CurrentSnapshotID == nil {
		t.Fatalf("suite not adopted: sf=%+v err=%v", sf, err)
	}
	if !strings.Contains(logBuf.String(), "source_hash_conflict") {
		t.Errorf("expected source_hash_conflict log; got:\n%s", logBuf.String())
	}
	// Conflicting orig dropped...
	if _, err := c.GetPackageHash(context.Background(), suite.CanonicalScheme, suite.CanonicalHost,
		"/ubuntu/pool/main/i/icinga-director/"+orig, *sf.CurrentSnapshotID); !errors.Is(err, cache.ErrNotFound) {
		t.Errorf("conflicting orig tarball should have no package_hash row; err = %v, want ErrNotFound", err)
	}
	// ...but the binary .deb coverage is intact.
	if _, err := c.GetPackageHash(context.Background(), suite.CanonicalScheme, suite.CanonicalHost,
		"/ubuntu/pool/main/f/foo/foo_1.deb", *sf.CurrentSnapshotID); err != nil {
		t.Errorf("binary .deb coverage lost after source conflict: %v", err)
	}
}

// fakePdiffIndex builds a minimal pdiff Index body with the given
// (filename -> SHA256, size) entries in a SHA256-Download block.
func fakePdiffIndex(entries map[string]string) []byte {
	var sb strings.Builder
	sb.WriteString("SHA256-Current:\n")
	sb.WriteString(" 9d2e1d4c8f3e1234567890abcdef1234567890abcdef1234567890abcdef9d2e 12345678\n")
	sb.WriteString("SHA256-Download:\n")
	for fn, h := range entries {
		fmt.Fprintf(&sb, " %s 1500 %s\n", h, fn)
	}
	sb.WriteString("Canonical-Path: dists/noble/main/binary-amd64/Packages\n")
	return []byte(sb.String())
}

// SPEC6_5 §7.3: a Release-listed Packages.diff/Index gets adopted +
// parsed; each SHA256-Download entry yields a package_hash row with
// arch derived from the Index path's binary-<arch>/ segment.
func TestAdopter_PdiffIndex_HappyPath(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	dir := t.TempDir()
	c, err := cache.Open(context.Background(), dir, discardLogger())
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ff := newFakeFetcher()
	ad, err := NewAdopter(AdoptionConfig{
		Cache:       c,
		Fetcher:     ff,
		Verifier:    passThroughVerifier{},
		HostLimiter: hostsem.New(8),
		Logger:      logger,
	})
	if err != nil {
		t.Fatalf("NewAdopter: %v", err)
	}
	suite := SuiteRef{
		CanonicalScheme: "http",
		CanonicalHost:   "archive.ubuntu.com",
		SuitePath:       "/ubuntu/dists/noble",
	}

	patch1Hash := strings.Repeat("a", 64)
	patch2Hash := strings.Repeat("b", 64)
	indexBody := fakePdiffIndex(map[string]string{
		"2026-05-09-1234.56.gz": patch1Hash,
		"2026-05-09-1800.00.gz": patch2Hash,
	})

	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages.diff/Index": indexBody,
	})
	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	ff.put(base+"main/binary-amd64/Packages.diff/Index", indexBody)

	trackSuite(t, c, suite)
	if err := ad.Run(context.Background(), suite, releaseText, "etag-1", ""); err != nil {
		t.Fatalf("Run: %v", err)
	}

	sf, err := c.GetSuiteFreshness(context.Background(),
		suite.CanonicalScheme, suite.CanonicalHost, suite.SuitePath)
	if err != nil {
		t.Fatalf("GetSuiteFreshness: %v", err)
	}
	if sf.CurrentSnapshotID == nil {
		t.Fatal("current_snapshot_id not set after pdiff Index adoption")
	}
	snapshotID := *sf.CurrentSnapshotID

	// Each declared patch has a package_hash row under suite.SuitePath
	// (including dists/<codename>/), matching client request paths.
	for _, expected := range []struct {
		path string
		hash string
	}{
		{"/ubuntu/dists/noble/main/binary-amd64/Packages.diff/2026-05-09-1234.56.gz", patch1Hash},
		{"/ubuntu/dists/noble/main/binary-amd64/Packages.diff/2026-05-09-1800.00.gz", patch2Hash},
	} {
		ph, err := c.GetPackageHash(context.Background(),
			suite.CanonicalScheme, suite.CanonicalHost, expected.path, snapshotID)
		if err != nil {
			t.Errorf("missing package_hash for %s: %v", expected.path, err)
			continue
		}
		if ph.DeclaredSHA256 != expected.hash {
			t.Errorf("%s declared = %s, want %s", expected.path, ph.DeclaredSHA256, expected.hash)
		}
	}
	// The broken missing-dists path must not be written.
	if _, err := c.GetPackageHash(context.Background(),
		suite.CanonicalScheme, suite.CanonicalHost,
		"/ubuntu/main/binary-amd64/Packages.diff/2026-05-09-1234.56.gz", snapshotID); !errors.Is(err, cache.ErrNotFound) {
		t.Errorf("unexpected package_hash row at missing-dists path: err=%v, want ErrNotFound", err)
	}

	// pdiff_index_parsed log fires with the right field shape.
	out := logBuf.String()
	if !strings.Contains(out, `"msg":"pdiff_index_parsed"`) {
		t.Errorf("expected pdiff_index_parsed log, got:\n%s", out)
	}
	if !strings.Contains(out, `"patch_count":2`) {
		t.Errorf("expected patch_count:2, got:\n%s", out)
	}
}

// SPEC6_5 §11 H6: an Index containing entries with malformed filenames
// drops those entries; well-formed entries proceed. The whole adoption
// stays successful.
func TestAdopter_PdiffIndex_MalformedEntriesSkipped(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	dir := t.TempDir()
	c, err := cache.Open(context.Background(), dir, discardLogger())
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ff := newFakeFetcher()
	ad, err := NewAdopter(AdoptionConfig{
		Cache:       c,
		Fetcher:     ff,
		Verifier:    passThroughVerifier{},
		HostLimiter: hostsem.New(8),
		Logger:      logger,
	})
	if err != nil {
		t.Fatalf("NewAdopter: %v", err)
	}
	suite := SuiteRef{
		CanonicalScheme: "http",
		CanonicalHost:   "archive.ubuntu.com",
		SuitePath:       "/ubuntu/dists/noble",
	}

	goodHash := strings.Repeat("a", 64)
	badHash := strings.Repeat("b", 64)
	indexBody := fakePdiffIndex(map[string]string{
		"2026-05-09-1234.56.gz":  goodHash,
		"not-a-pdiff-pattern.gz": badHash,
	})

	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages.diff/Index": indexBody,
	})
	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	ff.put(base+"main/binary-amd64/Packages.diff/Index", indexBody)

	trackSuite(t, c, suite)
	if err := ad.Run(context.Background(), suite, releaseText, "etag-1", ""); err != nil {
		t.Fatalf("Run: %v (malformed entry should be skipped, not abort)", err)
	}

	sf, err := c.GetSuiteFreshness(context.Background(),
		suite.CanonicalScheme, suite.CanonicalHost, suite.SuitePath)
	if err != nil {
		t.Fatalf("GetSuiteFreshness: %v", err)
	}
	snapshotID := *sf.CurrentSnapshotID

	// Good entry has a row.
	if _, err := c.GetPackageHash(context.Background(),
		suite.CanonicalScheme, suite.CanonicalHost,
		"/ubuntu/dists/noble/main/binary-amd64/Packages.diff/2026-05-09-1234.56.gz", snapshotID); err != nil {
		t.Errorf("missing package_hash for well-formed patch: %v", err)
	}
	// Malformed entry has no row.
	if _, err := c.GetPackageHash(context.Background(),
		suite.CanonicalScheme, suite.CanonicalHost,
		"/ubuntu/dists/noble/main/binary-amd64/Packages.diff/not-a-pdiff-pattern.gz", snapshotID); !errors.Is(err, cache.ErrNotFound) {
		t.Errorf("malformed entry should not have a package_hash row, got err=%v", err)
	}
}

// TestAdopter_PdiffIndex_ClientLookupIsolationAndGC verifies end-to-end
// that pdiff patch rows written by adoption:
//  1. Match real client request paths via cache.DeclaredHashesForPath
//     (including dists/<codename>/ for both Packages.diff and Sources.diff,
//     root-level /dists/<codename> suites, and trailing-slash SuitePaths);
//  2. Do not collide across two codenames sharing a repo root and patch
//     timestamp (each codename resolves strictly to its own declared hash);
//  3. Retain cached pdiff patch url_path rows during RunURLPathGCBatch.
func TestAdopter_PdiffIndex_ClientLookupIsolationAndGC(t *testing.T) {
	ctx := context.Background()
	env := newAdoptionTestEnv(t)

	const (
		scheme = "http"
		host   = "archive.ubuntu.com"
		tsFile = "2026-05-09-1234.56.gz"
	)

	noblePatchBytes := []byte("noble amd64 pdiff patch bytes")
	noblePatchHash := shaOf(noblePatchBytes)
	nobleSrcPatchHash := shaOf([]byte("noble source pdiff patch bytes"))
	jammyPatchHash := shaOf([]byte("jammy amd64 pdiff patch bytes"))
	rootSuitePatchHash := shaOf([]byte("root dists bookworm pdiff patch bytes"))

	nobleSuite := SuiteRef{
		CanonicalScheme: scheme,
		CanonicalHost:   host,
		SuitePath:       "/ubuntu/dists/noble",
	}
	jammySuite := SuiteRef{
		CanonicalScheme: scheme,
		CanonicalHost:   host,
		SuitePath:       "/ubuntu/dists/jammy",
	}
	// Root-level /dists/<codename> with a trailing slash to verify
	// TrimSuffix avoids double slashes in the stored patch path.
	bookwormSuite := SuiteRef{
		CanonicalScheme: scheme,
		CanonicalHost:   host,
		SuitePath:       "/dists/bookworm/",
	}

	noblePkgIdx := fakePdiffIndex(map[string]string{tsFile: noblePatchHash})
	nobleSrcIdx := fakePdiffIndex(map[string]string{tsFile: nobleSrcPatchHash})
	nobleRelease, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages.diff/Index": noblePkgIdx,
		"main/source/Sources.diff/Index":        nobleSrcIdx,
	})
	env.fetcher.put("http://"+host+"/ubuntu/dists/noble/main/binary-amd64/Packages.diff/Index", noblePkgIdx)
	env.fetcher.put("http://"+host+"/ubuntu/dists/noble/main/source/Sources.diff/Index", nobleSrcIdx)

	jammyPkgIdx := fakePdiffIndex(map[string]string{tsFile: jammyPatchHash})
	jammyRelease, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages.diff/Index": jammyPkgIdx,
	})
	env.fetcher.put("http://"+host+"/ubuntu/dists/jammy/main/binary-amd64/Packages.diff/Index", jammyPkgIdx)

	bookwormPkgIdx := fakePdiffIndex(map[string]string{tsFile: rootSuitePatchHash})
	bookwormRelease, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages.diff/Index": bookwormPkgIdx,
	})
	env.fetcher.put("http://"+host+"/dists/bookworm/main/binary-amd64/Packages.diff/Index", bookwormPkgIdx)

	trackSuite(t, env.cache, jammySuite)
	trackSuite(t, env.cache, bookwormSuite)

	if err := env.adopter.Run(ctx, nobleSuite, nobleRelease, "etag-noble", ""); err != nil {
		t.Fatalf("Run(noble): %v", err)
	}
	if err := env.adopter.Run(ctx, jammySuite, jammyRelease, "etag-jammy", ""); err != nil {
		t.Fatalf("Run(jammy): %v", err)
	}
	if err := env.adopter.Run(ctx, bookwormSuite, bookwormRelease, "etag-bookworm", ""); err != nil {
		t.Fatalf("Run(bookworm): %v", err)
	}

	noblePatchPath := "/ubuntu/dists/noble/main/binary-amd64/Packages.diff/" + tsFile
	nobleSrcPatchPath := "/ubuntu/dists/noble/main/source/Sources.diff/" + tsFile
	jammyPatchPath := "/ubuntu/dists/jammy/main/binary-amd64/Packages.diff/" + tsFile
	bookwormPatchPath := "/dists/bookworm/main/binary-amd64/Packages.diff/" + tsFile

	// Handler lookup via DeclaredHashesForPath must resolve each suite's
	// client request path uniquely to that suite's declared hash.
	cases := []struct {
		name      string
		reqPath   string
		wantHash  string
		wantSuite string
	}{
		{"noble binary pdiff", noblePatchPath, noblePatchHash, nobleSuite.SuitePath},
		{"noble source pdiff", nobleSrcPatchPath, nobleSrcPatchHash, nobleSuite.SuitePath},
		{"jammy binary pdiff (same timestamp)", jammyPatchPath, jammyPatchHash, jammySuite.SuitePath},
		{"root /dists/ suite (trailing slash)", bookwormPatchPath, rootSuitePatchHash, bookwormSuite.SuitePath},
	}
	for _, tc := range cases {
		rows, err := env.cache.DeclaredHashesForPath(ctx, scheme, host, tc.reqPath)
		if err != nil {
			t.Fatalf("%s: DeclaredHashesForPath(%q): %v", tc.name, tc.reqPath, err)
		}
		if len(rows) != 1 {
			t.Fatalf("%s: DeclaredHashesForPath(%q) returned %d rows (%+v), want 1",
				tc.name, tc.reqPath, len(rows), rows)
		}
		if rows[0].DeclaredSHA256 != tc.wantHash {
			t.Errorf("%s: DeclaredSHA256 = %s, want %s", tc.name, rows[0].DeclaredSHA256, tc.wantHash)
		}
		if rows[0].SuitePath != tc.wantSuite {
			t.Errorf("%s: SuitePath = %q, want %q", tc.name, rows[0].SuitePath, tc.wantSuite)
		}
		if rows[0].PackageName != "" {
			t.Errorf("%s: PackageName = %q, want empty", tc.name, rows[0].PackageName)
		}
	}

	// The broken missing-dists path must yield zero matches.
	if rows, err := env.cache.DeclaredHashesForPath(ctx, scheme, host,
		"/ubuntu/main/binary-amd64/Packages.diff/"+tsFile); err != nil || len(rows) != 0 {
		t.Errorf("DeclaredHashesForPath(missing-dists) = (%+v, %v), want empty", rows, err)
	}

	// GC URL-path retention: seed a cached url_path row for noble's real
	// pdiff patch path with an expired last_requested_at and verify
	// RunURLPathGCBatch retains it via the current snapshot's pdiff row.
	bw, err := env.cache.NewTempBlob()
	if err != nil {
		t.Fatalf("NewTempBlob: %v", err)
	}
	if _, err := bw.Write(noblePatchBytes); err != nil {
		t.Fatalf("Write: %v", err)
	}
	blobHash, err := bw.Finalize(int64(len(noblePatchBytes)))
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if err := env.cache.PutBlob(ctx, blobHash, int64(len(noblePatchBytes))); err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	expiredReq := int64(1)
	if err := env.cache.PutURLPath(ctx, cache.URLPath{
		CanonicalScheme: scheme,
		CanonicalHost:   host,
		Path:            noblePatchPath,
		BlobHash:        &blobHash,
		UpstreamURL:     "http://" + host + noblePatchPath,
		LastRequestedAt: &expiredReq,
	}); err != nil {
		t.Fatalf("PutURLPath: %v", err)
	}

	gcRes, err := env.cache.RunURLPathGCBatch(ctx, 100, 3600, 0, 3, "", "", "")
	if err != nil {
		t.Fatalf("RunURLPathGCBatch: %v", err)
	}
	if gcRes.Deleted != 0 {
		t.Errorf("RunURLPathGCBatch deleted %d rows, want 0 (adopted pdiff patch must be retained)", gcRes.Deleted)
	}
	if _, err := env.cache.LookupURL(ctx, scheme, host, noblePatchPath); err != nil {
		t.Errorf("LookupURL(%q) after GC failed: %v", noblePatchPath, err)
	}
}

// SPEC6_5 §1.3 / §5.1: the pseudo-arch "source" gates Sources adoption.
// architectures = ["amd64", "source"] keeps amd64 binary indices and
// the source/Sources index; an arm64/binary-arm64 index is filtered out
// even though the binary-amd64 index is kept.
func TestAdopter_MultiArch_AllowlistKeepsSourcePseudoArch(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	dir := t.TempDir()
	c, err := cache.Open(context.Background(), dir, discardLogger())
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ff := newFakeFetcher()
	ad, err := NewAdopter(AdoptionConfig{
		Cache:         c,
		Fetcher:       ff,
		Verifier:      passThroughVerifier{},
		HostLimiter:   hostsem.New(8),
		Logger:        logger,
		Architectures: []string{"amd64", "source"},
	})
	if err != nil {
		t.Fatalf("NewAdopter: %v", err)
	}
	suite := SuiteRef{
		CanonicalScheme: "http",
		CanonicalHost:   "archive.ubuntu.com",
		SuitePath:       "/ubuntu/dists/noble",
	}

	pkgsAmd64 := fakePackagesStanzas(map[string]string{
		"pool/main/f/foo/foo_1.0_amd64.deb": strings.Repeat("a", 64),
	})
	pkgsArm64 := fakePackagesStanzas(map[string]string{
		"pool/main/f/foo/foo_1.0_arm64.deb": strings.Repeat("b", 64),
	})
	srcBody := []byte("Sources content")

	releaseText, _ := makeRelease(map[string][]byte{
		"main/binary-amd64/Packages": pkgsAmd64,
		"main/binary-arm64/Packages": pkgsArm64,
		"main/source/Sources":        srcBody,
	})
	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	ff.put(base+"main/binary-amd64/Packages", pkgsAmd64)
	ff.put(base+"main/binary-arm64/Packages", pkgsArm64)
	ff.put(base+"main/source/Sources", srcBody)

	trackSuite(t, c, suite)
	if err := ad.Run(context.Background(), suite, releaseText, "etag-1", ""); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Two fetches: amd64 Packages + source Sources. arm64 was filtered.
	if got := ff.calls.Load(); got != 2 {
		t.Errorf("fetch calls = %d, want 2 (amd64 + source kept; arm64 filtered)", got)
	}

	out := logBuf.String()
	if !strings.Contains(out, `"reason":"arch_not_in_allowlist"`) ||
		!strings.Contains(out, `"architecture":"arm64"`) {
		t.Errorf("expected arm64 to be filtered with arch_not_in_allowlist reason, got:\n%s", out)
	}
	if strings.Contains(out, `"architecture":"source"`) {
		t.Errorf("source Sources should not be skipped (it is in the allowlist), got:\n%s", out)
	}
}

// TestAdoptMember_LimitsTheDownloadToTheDeclaredSize: a member's download
// is limited to its declared size (fetch.Target.MaxBytes, ruling HD-5), on
// the by-hash probe and on the plain path; a member declared empty gets
// one byte, since 0 is no limit.
func TestAdoptMember_LimitsTheDownloadToTheDeclaredSize(t *testing.T) {
	base := "http://archive.ubuntu.com/ubuntu/dists/noble/"
	for _, tc := range []struct {
		name string
		body []byte
		want int64
	}{
		{"declared 1234 bytes", bytes.Repeat([]byte("m"), 1234), 1234},
		{"declared empty", []byte{}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newAdoptionTestEnv(t)
			m := ReleaseMember{Path: "main/i18n/Translation-en", SHA256: shaOf(tc.body), Size: int64(len(tc.body))}
			byHashURL := base + "main/i18n/by-hash/SHA256/" + m.SHA256
			env.fetcher.fail503(byHashURL) // the probe fails, so the plain path runs too
			env.fetcher.put(base+m.Path, tc.body)

			if _, _, err := env.adopter.adoptMember(context.Background(), env.suite, m, probeByHashFirst); err != nil {
				t.Fatalf("adoptMember: %v", err)
			}
			targets := env.fetcher.fetchTargets()
			if len(targets) != 2 {
				t.Fatalf("fetched %d targets, want 2 (the by-hash probe, then the plain path): %+v", len(targets), targets)
			}
			for i, wantURL := range []string{byHashURL, base + m.Path} {
				if targets[i].URL != wantURL || targets[i].MaxBytes != tc.want {
					t.Errorf("fetch %d: URL %s, MaxBytes %d; want URL %s, MaxBytes %d",
						i, targets[i].URL, targets[i].MaxBytes, wantURL, tc.want)
				}
			}
		})
	}
}

// countingFetcher passes each Fetch to a real fetch.Client with the
// fetch's dst wrapped to count the bytes the client writes into it
// (written, summed over its fetches). A write that would take a fetch past
// ceiling is refused: a safety stop that only a cache ignoring
// fetch.Target.MaxBytes reaches, so that against an upstream that never
// ends such a cache fails at once instead of filling the disk.
type countingFetcher struct {
	inner   AdoptionFetcher
	ceiling int64
	written atomic.Int64
}

func (f *countingFetcher) Fetch(ctx context.Context, target *fetch.Target, dst fetch.FetchDst) (*fetch.FetchResult, error) {
	cd := &countingDst{FetchDst: dst, ceiling: f.ceiling}
	res, err := f.inner.Fetch(ctx, target, cd)
	f.written.Add(cd.n)
	return res, err
}

// countingDst is a fetch.FetchDst that counts the bytes written through it
// and refuses a write that would take it past ceiling.
type countingDst struct {
	fetch.FetchDst
	ceiling int64
	n       int64
}

func (d *countingDst) Write(p []byte) (int, error) {
	if d.n+int64(len(p)) > d.ceiling {
		return 0, fmt.Errorf("countingDst: safety ceiling of %d bytes", d.ceiling)
	}
	n, err := d.FetchDst.Write(p)
	d.n += int64(n)
	return n, err
}

// TestAdoptMember_AMemberLongerThanDeclaredStopsAtItsSize: an upstream
// that serves a member longer than its Release declares — chunked, so no
// declared length gives it away, and without end — has the download
// stopped at the declared size (the 2026-09 security review's A-2, ruling
// HD-5). The cache takes in exactly the declared size and the one byte
// that shows the body runs over; the member fails as a fetch failure
// naming fetch.ErrBodyTooLarge; nothing of it stays in pool/ or tmp/. And
// the cache stops reading the upstream: adoptMember returns within 15 s
// (a passing run takes about 0.25 s), where a cache that kept reading the
// endless body past its dst — draining it to reuse the connection, say —
// would read on until its 30 s context ended. The upstream then sees a
// failed write once the cache has closed the connection. What the upstream
// wrote is only logged: loopback socket buffers take in an amount that
// varies by host and load (ruling HD-12). Without the cap the cache reads
// on until countingFetcher's safety ceiling.
func TestAdoptMember_AMemberLongerThanDeclaredStopsAtItsSize(t *testing.T) {
	const declared = 1 << 20                                // the member's declared size
	chunk := bytes.Repeat([]byte("Package: padded\n"), 256) // 4 KiB
	// The declared member is the body's first MiB: what follows is the
	// excess an upstream pads it with, without end.
	m := ReleaseMember{
		Path:   "main/binary-amd64/Packages",
		SHA256: shaOf(bytes.Repeat(chunk, declared/len(chunk))),
		Size:   declared,
	}
	suite := SuiteRef{CanonicalScheme: "http", CanonicalHost: "archive.example.com", SuitePath: "/debian/dists/stable"}

	var requests atomic.Int32
	var wrote atomic.Int64
	writeFailed := make(chan error, 1)
	// The upstream is reached as a forward proxy (internal/fetch's
	// upstream_proxy_test.go): adoption builds a member's URL from
	// suite.CanonicalHost, with no port, and Fetch requires the URL's host
	// to be that host. The body never ends: the handler writes until a
	// write fails, as it does once the cache has closed the connection.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/debian/dists/stable/main/binary-amd64/Packages" {
			http.NotFound(w, r)
			return
		}
		requests.Add(1)
		flusher := w.(http.Flusher)
		w.WriteHeader(http.StatusOK)
		flusher.Flush() // headers out first: the body goes chunked
		for {
			n, err := w.Write(chunk)
			wrote.Add(int64(n))
			if err != nil {
				select {
				case writeFailed <- err:
				default:
				}
				return
			}
			flusher.Flush()
		}
	}))
	// Closing the client connections first ends a handler still writing
	// (the test has failed), so Close never waits on it.
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	client, err := fetch.New(fetch.Options{Proxy: srv.URL, AllowedHostRegex: []string{`^archive\.example\.com$`}})
	if err != nil {
		t.Fatalf("fetch.New: %v", err)
	}
	counting := &countingFetcher{inner: client, ceiling: 16 * declared}
	env := newAdoptionTestEnv(t)
	ad, err := NewAdopter(AdoptionConfig{
		Cache:       env.cache,
		Fetcher:     counting,
		Verifier:    passThroughVerifier{},
		HostLimiter: hostsem.New(8),
		Logger:      discardLogger(),
	})
	if err != nil {
		t.Fatalf("NewAdopter: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	_, _, err = ad.adoptMember(ctx, suite, m, probePath)
	// A bound on time, not on the upstream's bytes (ruling HD-12): with a
	// margin of some 50 times a passing run, it fails only a cache that
	// keeps reading the endless body until its context ends.
	if elapsed := time.Since(start); elapsed > 15*time.Second {
		t.Errorf("adoptMember took %s, want at most 15s: the cache kept reading the endless body past its limit", elapsed)
	}
	if got := counting.written.Load(); got != declared+1 {
		t.Errorf("the cache took in %d bytes, want exactly %d (the declared size and the one byte that shows the body runs over)",
			got, declared+1)
	}
	if !errors.Is(err, ErrAdoptionMemberFetchFailed) {
		t.Errorf("adoptMember error = %v, want ErrAdoptionMemberFetchFailed", err)
	}
	var me *AdoptionMemberError
	if !errors.As(err, &me) {
		t.Errorf("adoptMember error = %v, want an *AdoptionMemberError", err)
	} else if !strings.Contains(me.Detail, fetch.ErrBodyTooLarge.Error()) {
		t.Errorf("member error detail = %q, want it to name %q", me.Detail, fetch.ErrBodyTooLarge.Error())
	}
	if n := blobsInPool(t, env.cache); n != 0 {
		t.Errorf("pool/ holds %d files, want none", n)
	}
	if tmp, err := os.ReadDir(filepath.Join(env.cache.Dir(), "tmp")); err != nil || len(tmp) != 0 {
		t.Errorf("tmp/ holds %d files (err %v), want none", len(tmp), err)
	}

	select {
	case werr := <-writeFailed:
		t.Logf("the upstream wrote %d bytes before a write failed: %v", wrote.Load(), werr)
	case <-time.After(10 * time.Second):
		t.Fatalf("the upstream was still writing 10s after adoptMember returned (%d bytes so far): the cache did not stop reading",
			wrote.Load())
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("upstream saw %d requests for the member, want 1", got)
	}
}

// newRealClientAdopter is an Adopter over a fresh cache whose member
// fetches go through a real fetch.Client to srv, reached as a forward
// proxy for archive.example.com, as in
// TestAdoptMember_AMemberLongerThanDeclaredStopsAtItsSize (fakeFetcher
// ignores fetch.Target.MaxBytes).
func newRealClientAdopter(t *testing.T, srv *httptest.Server) (*Adopter, *cache.Cache) {
	t.Helper()
	client, err := fetch.New(fetch.Options{Proxy: srv.URL, AllowedHostRegex: []string{`^archive\.example\.com$`}})
	if err != nil {
		t.Fatalf("fetch.New: %v", err)
	}
	env := newAdoptionTestEnv(t)
	ad, err := NewAdopter(AdoptionConfig{
		Cache:       env.cache,
		Fetcher:     client,
		Verifier:    passThroughVerifier{},
		HostLimiter: hostsem.New(8),
		Logger:      discardLogger(),
	})
	if err != nil {
		t.Fatalf("NewAdopter: %v", err)
	}
	return ad, env.cache
}

// TestAdoptMember_AByHashFileLongerThanDeclaredFallsBackToThePlainPath: a
// by-hash URL that serves a file longer than the member's declared size (a
// newer file, say) fails the probe with fetch.ErrBodyTooLarge — chunked, or
// refused at its Content-Length — and adoption falls back to the plain
// path, as after any failure of the probe's upstream or bytes: the member
// adopts with its declared hash, after the probe and the plain path's
// request, and nothing is left in tmp/ (the hardening plan's final review,
// F-M2; ruling HD-5).
func TestAdoptMember_AByHashFileLongerThanDeclaredFallsBackToThePlainPath(t *testing.T) {
	for _, declared := range []bool{false, true} {
		t.Run(fmt.Sprintf("by-hash Content-Length=%t", declared), func(t *testing.T) {
			body := bytes.Repeat([]byte("Package: declared\n"), 600) // 10,800 bytes
			longer := append(append([]byte(nil), body...), bytes.Repeat([]byte("Package: newer\n"), 600)...)
			m := ReleaseMember{Path: "main/binary-amd64/Packages", SHA256: shaOf(body), Size: int64(len(body))}
			suite := SuiteRef{CanonicalScheme: "http", CanonicalHost: "archive.example.com", SuitePath: "/debian/dists/stable"}
			byHash := "/debian/dists/stable/main/binary-amd64/by-hash/SHA256/" + m.SHA256
			plain := "/debian/dists/stable/main/binary-amd64/Packages"

			var (
				mu   sync.Mutex
				seen []string
			)
			requests := func() []string {
				mu.Lock()
				defer mu.Unlock()
				return append([]string(nil), seen...)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				seen = append(seen, r.URL.Path)
				mu.Unlock()
				switch r.URL.Path {
				case byHash:
					if declared {
						w.Header().Set("Content-Length", fmt.Sprint(len(longer)))
					} else {
						w.WriteHeader(http.StatusOK)
						w.(http.Flusher).Flush() // headers out first: the body goes chunked
					}
					_, _ = w.Write(longer)
				case plain:
					w.Header().Set("Content-Length", fmt.Sprint(len(body)))
					_, _ = w.Write(body)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			ad, c := newRealClientAdopter(t, srv)

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			hash, _, err := ad.adoptMember(ctx, suite, m, probeByHashFirst)
			if err != nil {
				t.Fatalf("adoptMember: %v (requests %v), want the plain path's bytes adopted", err, requests())
			}
			if hash != m.SHA256 {
				t.Errorf("adopted hash %s, want the declared %s", hash, m.SHA256)
			}
			if got := requests(); len(got) != 2 || got[0] != byHash || got[1] != plain {
				t.Errorf("requests %v, want the by-hash probe, then the plain path", got)
			}
			if tmp, err := os.ReadDir(filepath.Join(c.Dir(), "tmp")); err != nil || len(tmp) != 0 {
				t.Errorf("tmp/ holds %d files (err %v), want none", len(tmp), err)
			}
			if n := blobsInPool(t, c); n != 1 {
				t.Errorf("pool/ holds %d files, want 1 (the declared member)", n)
			}
		})
	}
}

// TestAdoptMember_APlainPathMemberShortOfItsDeclaredSizeIsRefused: a
// Release that declares a member's right SHA-256 with a Size larger than
// the file (self-inconsistent; apt checks a file's size against its
// Release too) has the member refused on the plain path whatever its
// framing: with a Content-Length, by the size check against the response;
// chunked, where no length is declared, by verifyMember's check against the
// declared Size, as on the by-hash probe. Before, verifyMember checked the
// response's Content-Length, so a chunked body was checked by its hash
// alone and adopted (the hardening plan's final review, F-M6).
func TestAdoptMember_APlainPathMemberShortOfItsDeclaredSizeIsRefused(t *testing.T) {
	for _, declared := range []bool{false, true} {
		t.Run(fmt.Sprintf("Content-Length=%t", declared), func(t *testing.T) {
			body := bytes.Repeat([]byte("Package: real\n"), 500) // 7,000 bytes
			m := ReleaseMember{Path: "main/binary-amd64/Packages", SHA256: shaOf(body), Size: int64(len(body)) + 100}
			suite := SuiteRef{CanonicalScheme: "http", CanonicalHost: "archive.example.com", SuitePath: "/debian/dists/stable"}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/debian/dists/stable/main/binary-amd64/Packages" {
					http.NotFound(w, r)
					return
				}
				if declared {
					w.Header().Set("Content-Length", fmt.Sprint(len(body)))
				} else {
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush() // headers out first: the body goes chunked
				}
				_, _ = w.Write(body)
			}))
			defer srv.Close()
			ad, c := newRealClientAdopter(t, srv)

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, _, err := ad.adoptMember(ctx, suite, m, probePath)
			if !errors.Is(err, ErrAdoptionMemberFetchFailed) {
				t.Fatalf("adoptMember error = %v, want ErrAdoptionMemberFetchFailed: the file is %d bytes, its Release declares %d",
					err, len(body), m.Size)
			}
			var me *AdoptionMemberError
			if !errors.As(err, &me) || !strings.Contains(me.Detail, "7000") || !strings.Contains(me.Detail, "7100") {
				t.Errorf("adoptMember error = %v, want an *AdoptionMemberError whose detail names both sizes", err)
			}
			if n := blobsInPool(t, c); n != 0 {
				t.Errorf("pool/ holds %d files, want none", n)
			}
			if tmp, err := os.ReadDir(filepath.Join(c.Dir(), "tmp")); err != nil || len(tmp) != 0 {
				t.Errorf("tmp/ holds %d files (err %v), want none", len(tmp), err)
			}
		})
	}
}
