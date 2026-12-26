package cache

import (
	"context"
	"testing"
)

// TestCommitAdoption_SyncsInReleaseAnchorBlobHash is the regression test
// for the freeze trap's root cause (SPEC3 §7.5.1 Step 3c). Adoption must
// sync the InRelease url_path anchor's blob_hash to the newly-adopted
// snapshot hash so the SPEC4 §5 GC guards (b)/(c) can vouch for it — while
// PRESERVING the existing row's (port-correct) upstream_url rather than
// clobbering it with portless reconstruction.
//
// AIDEV-NOTE: keep this with the version-aware-retention GC tests — a future
// edit that adds `upstream_url = excluded.upstream_url` to the anchor upsert
// would silently overwrite an operator's port-bearing anchor URL and refreeze
// the suite (the production freeze trap). This is the only coverage of that.
func TestCommitAdoption_SyncsInReleaseAnchorBlobHash(t *testing.T) {
	c := openCache(t)
	ctx := context.Background()
	defer stubNow(t, 1_700_000_000)()

	stale := seedBlob(t, c, "stale client-fetched inrelease")
	adopted := seedBlob(t, c, "adopted inrelease bytes")

	const host = "archive.test"
	const suite = "/ubuntu/dists/noble"
	const anchorPath = suite + "/InRelease"
	const customURL = "http://archive.test:8080/ubuntu/dists/noble/InRelease"

	// Pre-existing anchor row from a prior client miss: blob_hash points
	// at the STALE bytes and carries a port-bearing upstream_url adoption
	// must PRESERVE.
	if _, err := c.db.Exec(`INSERT INTO url_path
	  (canonical_scheme, canonical_host, path, blob_hash, upstream_url,
	   is_metadata, last_requested_at, request_count)
	  VALUES ('http', ?, ?, ?, ?, 1, ?, 5)`,
		host, anchorPath, stale, customURL, int64(1_699_000_000)); err != nil {
		t.Fatalf("seed anchor: %v", err)
	}

	id, _, err := c.InsertTrackedCandidateForTest(ctx, SnapshotCandidate{
		CanonicalScheme: "http", CanonicalHost: host, SuitePath: suite,
		InReleaseHash: &adopted,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CommitAdoption(ctx, id, []SnapshotMember{
		{SnapshotID: id, Path: "InRelease", BlobHash: adopted, DeclaredSHA256: adopted},
	}, nil, nil, nil, false); err != nil {
		t.Fatalf("CommitAdoption: %v", err)
	}

	u, err := c.LookupURL(ctx, "http", host, anchorPath)
	if err != nil {
		t.Fatalf("anchor LookupURL: %v", err)
	}
	if u.BlobHash == nil || *u.BlobHash != adopted {
		t.Errorf("anchor blob_hash = %v, want adopted snapshot inrelease_hash %s", u.BlobHash, adopted)
	}
	if u.UpstreamURL != customURL {
		t.Errorf("anchor upstream_url = %q, want preserved %q", u.UpstreamURL, customURL)
	}
	if !u.IsMetadata {
		t.Error("anchor is_metadata must remain 1")
	}
}

// TestCommitAdoption_CreatesInReleaseAnchorWhenMissing covers the case
// where the anchor was already reaped before adoption (e.g. Layer A
// recovery is racing): adoption creates it with the reconstructed URL.
func TestCommitAdoption_CreatesInReleaseAnchorWhenMissing(t *testing.T) {
	c := openCache(t)
	ctx := context.Background()
	defer stubNow(t, 1_700_000_000)()

	adopted := seedBlob(t, c, "adopted inrelease bytes (no prior anchor)")
	const host = "archive.test"
	const suite = "/ubuntu/dists/noble"
	const anchorPath = suite + "/InRelease"

	id, _, err := c.InsertTrackedCandidateForTest(ctx, SnapshotCandidate{
		CanonicalScheme: "http", CanonicalHost: host, SuitePath: suite,
		InReleaseHash: &adopted,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CommitAdoption(ctx, id, []SnapshotMember{
		{SnapshotID: id, Path: "InRelease", BlobHash: adopted, DeclaredSHA256: adopted},
	}, nil, nil, nil, false); err != nil {
		t.Fatalf("CommitAdoption: %v", err)
	}

	u, err := c.LookupURL(ctx, "http", host, anchorPath)
	if err != nil {
		t.Fatalf("anchor not created by adoption: %v", err)
	}
	if u.BlobHash == nil || *u.BlobHash != adopted {
		t.Errorf("created anchor blob_hash = %v, want %s", u.BlobHash, adopted)
	}
	if u.UpstreamURL != "http://"+host+anchorPath {
		t.Errorf("created anchor upstream_url = %q, want reconstructed %q", u.UpstreamURL, "http://"+host+anchorPath)
	}
	if !u.IsMetadata {
		t.Error("created anchor is_metadata must be 1")
	}
}

// Spec C1.3: a reconstructed anchor URL uses apt's path encoding.
func TestCommitAdoption_CreatesAnchorWithAptEncodedURL(t *testing.T) {
	c := openCache(t)
	ctx := context.Background()
	defer stubNow(t, 1_700_000_000)()

	adopted := seedBlob(t, c, "adopted inrelease bytes (encoded path)")
	const host = "archive.test"
	const suite = "/a+b/dists/x"

	id, _, err := c.InsertTrackedCandidateForTest(ctx, SnapshotCandidate{
		CanonicalScheme: "http", CanonicalHost: host, SuitePath: suite, InReleaseHash: &adopted,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CommitAdoption(ctx, id, []SnapshotMember{
		{SnapshotID: id, Path: "InRelease", BlobHash: adopted, DeclaredSHA256: adopted},
	}, nil, nil, nil, false); err != nil {
		t.Fatalf("CommitAdoption: %v", err)
	}
	u, err := c.LookupURL(ctx, "http", host, suite+"/InRelease")
	if err != nil {
		t.Fatal(err)
	}
	if want := "http://archive.test/a%2bb/dists/x/InRelease"; u.UpstreamURL != want {
		t.Errorf("anchor upstream_url = %q, want %q", u.UpstreamURL, want)
	}
}

func assertOptString(t *testing.T, field string, got *string, want string) {
	t.Helper()
	if want == "" {
		if got != nil {
			t.Errorf("%s = %q, want nil", field, *got)
		}
		return
	}
	if got == nil || *got != want {
		if got == nil {
			t.Errorf("%s = nil, want %q", field, want)
		} else {
			t.Errorf("%s = %q, want %q", field, *got, want)
		}
	}
}

// TestCommitAdoption_SyncsAnchorValidatorsOnConflict verifies that Step 3c
// updates or clears upstream_etag and upstream_lastmod when an existing anchor
// url_path row is overwritten with a new blob hash, while preserving
// upstream_url, last_requested_at, and request_count.
func TestCommitAdoption_SyncsAnchorValidatorsOnConflict(t *testing.T) {
	const (
		host    = "archive.test"
		suite   = "/ubuntu/dists/noble"
		staleET = `"etag-h1"`
		staleLM = "Mon, 01 Jan 2024 00:00:00 GMT"
		newET   = `"etag-h2"`
		newLM   = "Tue, 02 Jan 2024 00:00:00 GMT"
		repLM   = "Wed, 03 Jan 2024 00:00:00 GMT"
		lastReq = int64(1_699_000_000)
	)
	strPtr := func(s string) *string { return &s }

	cases := []struct {
		name        string
		form        AnchorForm
		anchorName  string
		candETag    *string
		candLastMod *string
		setRep      bool
		repDate     string
		wantETag    string
		wantLastMod string
	}{
		{
			name:        "inline updates validators from representation_metadata and candidate",
			form:        FormInline,
			anchorName:  "InRelease",
			candETag:    strPtr(newET),
			candLastMod: strPtr(newLM),
			setRep:      true,
			repDate:     newLM,
			wantETag:    newET,
			wantLastMod: newLM,
		},
		{
			name:        "inline falls back to candidate lastmod without representation_metadata",
			form:        FormInline,
			anchorName:  "InRelease",
			candETag:    strPtr(newET),
			candLastMod: strPtr(newLM),
			wantETag:    newET,
			wantLastMod: newLM,
		},
		{
			name:        "inline uses representation_metadata when candidate lastmod absent",
			form:        FormInline,
			anchorName:  "InRelease",
			setRep:      true,
			repDate:     repLM,
			wantETag:    "",
			wantLastMod: repLM,
		},
		{
			name:        "inline clears stale validators when candidate has none",
			form:        FormInline,
			anchorName:  "InRelease",
			wantETag:    "",
			wantLastMod: "",
		},
		{
			name:        "inline clears stale validators when representation_metadata date is empty",
			form:        FormInline,
			anchorName:  "InRelease",
			setRep:      true,
			repDate:     "",
			wantETag:    "",
			wantLastMod: "",
		},
		{
			name:        "inline does not revive invalid/future date rejected by representation_metadata",
			form:        FormInline,
			anchorName:  "InRelease",
			candETag:    strPtr(newET),
			candLastMod: strPtr("Thu, 01 Jan 2099 00:00:00 GMT"),
			setRep:      true,
			repDate:     "Thu, 01 Jan 2099 00:00:00 GMT",
			wantETag:    newET,
			wantLastMod: "",
		},
		{
			name:        "unsigned Release updates validators",
			form:        FormUnsigned,
			anchorName:  "Release",
			candETag:    strPtr(newET),
			candLastMod: strPtr(newLM),
			setRep:      true,
			repDate:     newLM,
			wantETag:    newET,
			wantLastMod: newLM,
		},
		{
			name:        "unsigned Release clears stale validators when absent",
			form:        FormUnsigned,
			anchorName:  "Release",
			wantETag:    "",
			wantLastMod: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := openCache(t)
			ctx := context.Background()
			defer stubNow(t, 1_710_000_000)()

			staleHash := seedBlob(t, c, "stale "+tc.anchorName)
			newHash := seedBlob(t, c, "adopted "+tc.anchorName)
			anchorPath := suite + "/" + tc.anchorName
			customURL := "http://archive.test:8080" + anchorPath

			if err := c.PutRepresentation(ctx, "http", host, anchorPath, staleHash, staleLM); err != nil {
				t.Fatalf("PutRepresentation stale: %v", err)
			}
			if _, err := c.db.Exec(`INSERT INTO url_path
			  (canonical_scheme, canonical_host, path, blob_hash, upstream_url,
			   is_metadata, last_requested_at, request_count, last_fetched_at,
			   upstream_etag, upstream_lastmod)
			  VALUES ('http', ?, ?, ?, ?, 1, ?, 5, ?, ?, ?)`,
				host, anchorPath, staleHash, customURL, lastReq, lastReq, staleET, staleLM); err != nil {
				t.Fatalf("seed stale anchor: %v", err)
			}
			if tc.setRep {
				if err := c.PutRepresentation(ctx, "http", host, anchorPath, newHash, tc.repDate); err != nil {
					t.Fatalf("PutRepresentation new: %v", err)
				}
			}

			id, _, err := c.InsertTrackedCandidateForTest(ctx, SnapshotCandidate{
				CanonicalScheme:  "http",
				CanonicalHost:    host,
				SuitePath:        suite,
				InReleaseHash:    &newHash,
				Form:             tc.form,
				InReleaseETag:    tc.candETag,
				InReleaseLastMod: tc.candLastMod,
			})
			if err != nil {
				t.Fatalf("InsertTrackedCandidateForTest: %v", err)
			}
			if err := c.CommitAdoption(ctx, id, []SnapshotMember{
				{SnapshotID: id, Path: tc.anchorName, BlobHash: newHash, DeclaredSHA256: newHash},
			}, nil, nil, nil, false); err != nil {
				t.Fatalf("CommitAdoption: %v", err)
			}

			u, err := c.LookupURL(ctx, "http", host, anchorPath)
			if err != nil {
				t.Fatalf("LookupURL: %v", err)
			}
			if u.BlobHash == nil || *u.BlobHash != newHash {
				t.Fatalf("blob_hash = %v, want %s", u.BlobHash, newHash)
			}
			assertOptString(t, "upstream_etag", u.UpstreamETag, tc.wantETag)
			assertOptString(t, "upstream_lastmod", u.UpstreamLastMod, tc.wantLastMod)
			if u.UpstreamURL != customURL {
				t.Errorf("upstream_url = %q, want preserved %q", u.UpstreamURL, customURL)
			}
			if u.LastRequestedAt == nil || *u.LastRequestedAt != lastReq {
				t.Errorf("last_requested_at = %v, want preserved %d", u.LastRequestedAt, lastReq)
			}
			if u.RequestCount != 5 {
				t.Errorf("request_count = %d, want preserved 5", u.RequestCount)
			}
		})
	}
}

// TestCommitAdoption_DetachedAnchorValidators verifies that detached adoption
// syncs Release validators from the candidate / representation_metadata and
// clears Release.gpg's ETag while taking Release.gpg's Last-Modified only from
// its own representation_metadata (never borrowing Release's validators or
// leaving stale ones from a prior blob), on both conflict and fresh insert.
func TestCommitAdoption_DetachedAnchorValidators(t *testing.T) {
	const (
		host       = "archive.test"
		suite      = "/ubuntu/dists/noble"
		staleRelET = `"rel-etag-h1"`
		staleRelLM = "Mon, 01 Jan 2024 00:00:00 GMT"
		staleSigET = `"sig-etag-h1"`
		staleSigLM = "Mon, 01 Jan 2024 01:00:00 GMT"
		newRelET   = `"rel-etag-h2"`
		newRelLM   = "Tue, 02 Jan 2024 00:00:00 GMT"
		newSigLM   = "Tue, 02 Jan 2024 02:00:00 GMT"
		lastReq    = int64(1_699_000_000)
	)

	for _, tc := range []struct {
		name      string
		preseed   bool
		setSigRep bool
		wantSigLM string
	}{
		{name: "conflict with sig representation date", preseed: true, setSigRep: true, wantSigLM: newSigLM},
		{name: "conflict clears stale sig validators when sig representation absent", preseed: true, setSigRep: false, wantSigLM: ""},
		{name: "insert populates validators when anchors missing", preseed: false, setSigRep: true, wantSigLM: newSigLM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := openCache(t)
			ctx := context.Background()
			defer stubNow(t, 1_710_000_000)()

			relPath := suite + "/Release"
			sigPath := suite + "/Release.gpg"
			relCustomURL := "http://archive.test:8080" + relPath
			sigCustomURL := "http://archive.test:8080" + sigPath

			if tc.preseed {
				staleRel := seedBlob(t, c, "stale Release")
				staleSig := seedBlob(t, c, "stale Release.gpg")
				if _, err := c.db.Exec(`INSERT INTO url_path
				  (canonical_scheme, canonical_host, path, blob_hash, upstream_url,
				   is_metadata, last_requested_at, request_count, last_fetched_at,
				   upstream_etag, upstream_lastmod)
				  VALUES
				   ('http', ?, ?, ?, ?, 1, ?, 3, ?, ?, ?),
				   ('http', ?, ?, ?, ?, 1, ?, 4, ?, ?, ?)`,
					host, relPath, staleRel, relCustomURL, lastReq, lastReq, staleRelET, staleRelLM,
					host, sigPath, staleSig, sigCustomURL, lastReq, lastReq, staleSigET, staleSigLM); err != nil {
					t.Fatalf("seed stale detached anchors: %v", err)
				}
			}

			newRel := seedBlob(t, c, "adopted Release")
			newSig := seedBlob(t, c, "adopted Release.gpg")
			if err := c.PutRepresentation(ctx, "http", host, relPath, newRel, newRelLM); err != nil {
				t.Fatalf("PutRepresentation Release: %v", err)
			}
			if tc.setSigRep {
				if err := c.PutRepresentation(ctx, "http", host, sigPath, newSig, newSigLM); err != nil {
					t.Fatalf("PutRepresentation Release.gpg: %v", err)
				}
			}

			relET, relLM := newRelET, newRelLM
			id, _, err := c.InsertTrackedCandidateForTest(ctx, SnapshotCandidate{
				CanonicalScheme:  "http",
				CanonicalHost:    host,
				SuitePath:        suite,
				ReleaseHash:      &newRel,
				ReleaseGPGHash:   &newSig,
				Form:             FormDetached,
				InReleaseETag:    &relET,
				InReleaseLastMod: &relLM,
			})
			if err != nil {
				t.Fatalf("InsertTrackedCandidateForTest: %v", err)
			}
			if err := c.CommitAdoption(ctx, id, []SnapshotMember{
				{SnapshotID: id, Path: "Release", BlobHash: newRel, DeclaredSHA256: newRel},
				{SnapshotID: id, Path: "Release.gpg", BlobHash: newSig, DeclaredSHA256: newSig},
			}, nil, nil, nil, false); err != nil {
				t.Fatalf("CommitAdoption: %v", err)
			}

			relRow, err := c.LookupURL(ctx, "http", host, relPath)
			if err != nil {
				t.Fatalf("LookupURL Release: %v", err)
			}
			if relRow.BlobHash == nil || *relRow.BlobHash != newRel {
				t.Fatalf("Release blob_hash = %v, want %s", relRow.BlobHash, newRel)
			}
			assertOptString(t, "Release upstream_etag", relRow.UpstreamETag, newRelET)
			assertOptString(t, "Release upstream_lastmod", relRow.UpstreamLastMod, newRelLM)

			sigRow, err := c.LookupURL(ctx, "http", host, sigPath)
			if err != nil {
				t.Fatalf("LookupURL Release.gpg: %v", err)
			}
			if sigRow.BlobHash == nil || *sigRow.BlobHash != newSig {
				t.Fatalf("Release.gpg blob_hash = %v, want %s", sigRow.BlobHash, newSig)
			}
			assertOptString(t, "Release.gpg upstream_etag", sigRow.UpstreamETag, "")
			assertOptString(t, "Release.gpg upstream_lastmod", sigRow.UpstreamLastMod, tc.wantSigLM)

			if tc.preseed {
				if relRow.UpstreamURL != relCustomURL || relRow.RequestCount != 3 || relRow.LastRequestedAt == nil || *relRow.LastRequestedAt != lastReq {
					t.Errorf("Release metadata not preserved: url=%q reqCount=%d lastReq=%v", relRow.UpstreamURL, relRow.RequestCount, relRow.LastRequestedAt)
				}
				if sigRow.UpstreamURL != sigCustomURL || sigRow.RequestCount != 4 || sigRow.LastRequestedAt == nil || *sigRow.LastRequestedAt != lastReq {
					t.Errorf("Release.gpg metadata not preserved: url=%q reqCount=%d lastReq=%v", sigRow.UpstreamURL, sigRow.RequestCount, sigRow.LastRequestedAt)
				}
			}
		})
	}
}

// TestCommitAdoption_CreatesInReleaseAnchorWithValidators verifies the INSERT
// branch populates upstream_etag and upstream_lastmod when seeding a missing
// inline anchor row.
func TestCommitAdoption_CreatesInReleaseAnchorWithValidators(t *testing.T) {
	c := openCache(t)
	ctx := context.Background()
	defer stubNow(t, 1_710_000_000)()

	const (
		host       = "archive.test"
		suite      = "/ubuntu/dists/noble"
		anchorPath = suite + "/InRelease"
		etag       = `"etag-insert"`
		lastmod    = "Tue, 02 Jan 2024 00:00:00 GMT"
	)
	adopted := seedBlob(t, c, "adopted inrelease with validators")
	if err := c.PutRepresentation(ctx, "http", host, anchorPath, adopted, lastmod); err != nil {
		t.Fatalf("PutRepresentation: %v", err)
	}
	et, lm := etag, lastmod
	id, _, err := c.InsertTrackedCandidateForTest(ctx, SnapshotCandidate{
		CanonicalScheme:  "http",
		CanonicalHost:    host,
		SuitePath:        suite,
		InReleaseHash:    &adopted,
		InReleaseETag:    &et,
		InReleaseLastMod: &lm,
	})
	if err != nil {
		t.Fatalf("InsertTrackedCandidateForTest: %v", err)
	}
	if err := c.CommitAdoption(ctx, id, []SnapshotMember{
		{SnapshotID: id, Path: "InRelease", BlobHash: adopted, DeclaredSHA256: adopted},
	}, nil, nil, nil, false); err != nil {
		t.Fatalf("CommitAdoption: %v", err)
	}

	u, err := c.LookupURL(ctx, "http", host, anchorPath)
	if err != nil {
		t.Fatalf("LookupURL: %v", err)
	}
	assertOptString(t, "upstream_etag", u.UpstreamETag, etag)
	assertOptString(t, "upstream_lastmod", u.UpstreamLastMod, lastmod)
}
