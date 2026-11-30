package proxy

import (
	"path"
	"strings"

	"github.com/linsomniac/apt-cacher-ultra/internal/aptpath"
)

// metadataPrefixes lists filename prefixes that classify a path as
// suite/index metadata. SPEC §4.5: Packages*, Sources*, Contents-*,
// Translation-*, Components-*, icons-*.
var metadataPrefixes = []string{
	"Packages",
	"Sources",
	"Contents-",
	"Translation-",
	"Components-",
	"icons-",
}

// poolArtifactSuffixes are the extensions of Debian pool artifacts: a
// basename ending in one is never metadata (isPoolArtifact, ruling PG-2).
var poolArtifactSuffixes = []string{".deb", ".udeb", ".ddeb", ".dsc", ".buildinfo", ".changes", ".diff.gz"}

// isPoolArtifact reports whether base names a Debian pool artifact: one of
// poolArtifactSuffixes, or a source tarball — a "_" and a ".tar." component
// (foo_1.0.orig.tar.xz, foo_1.0-1.debian.tar.xz). icons-48x48.tar.gz (no
// "_") and Translation-pt_BR.xz (no ".tar.") stay metadata.
func isPoolArtifact(base string) bool {
	for _, s := range poolArtifactSuffixes {
		if strings.HasSuffix(base, s) {
			return true
		}
	}
	return strings.Contains(base, "_") && strings.Contains(base, ".tar.")
}

// metadataExact lists exact filenames that classify a path as metadata.
var metadataExact = map[string]struct{}{
	"InRelease":   {},
	"Release":     {},
	"Release.gpg": {},
}

// IsMetadata reports whether p is an apt repository metadata path. The
// classification drives policy: metadata is subject to freshness checks
// (SPEC §7). Of everything else, a file whose name fixes its bytes
// (IsImmutable: a package, a pdiff patch) is a blob that never needs
// another look, and any other file is checked with upstream each time it
// is served from the cache (Revalidates).
//
// Special cases beyond simple basename matching:
//   - any path containing "/by-hash/" — content-addressed metadata
//   - "*.diff/Index" — pdiff index living inside a .diff/ directory
func IsMetadata(p string) bool {
	if p == "" {
		return false
	}
	// AIDEV-NOTE: by-hash matches anywhere in the path because by-hash
	// directories appear under each component, e.g.
	// /ubuntu/dists/noble/main/binary-amd64/by-hash/SHA256/abc...
	if strings.Contains(p, "/by-hash/") {
		return true
	}

	base := path.Base(p)
	if _, ok := metadataExact[base]; ok {
		return true
	}
	if base == "Index" {
		// .diff/Index lives inside a directory whose name ends in ".diff".
		dir := path.Base(path.Dir(p))
		if strings.HasSuffix(dir, ".diff") {
			return true
		}
	}
	// AIDEV-NOTE: ruling PG-2 (phase G). The prefixes below collide with
	// real package names — a package icons-foo puts
	// pool/…/icons-foo_1.0_all.deb under "icons-", and a flat repository
	// may publish Packages_1.0_all.deb — and a pool artifact classified as
	// metadata is freshness-revalidated, never hash-checked and never
	// refused by strict mode. So an artifact's basename is never metadata,
	// whatever its prefix; by-hash and .diff/Index keep their rules above.
	// Residual: a url_path row an earlier binary stored for such a .deb
	// keeps is_metadata = 1 until it is refetched; serving and strict mode
	// read the request's classification (this function), so only the
	// admin page's hot paths (their Kind column and JSON is_metadata)
	// show the stale flag.
	if isPoolArtifact(base) {
		return false
	}
	for _, prefix := range metadataPrefixes {
		if strings.HasPrefix(base, prefix) {
			return true
		}
	}
	return false
}

// IsImmutable reports whether p names a file whose bytes never change at
// that URL, because its name carries what identifies them: a pool artifact
// (its version), a by-hash file (its hash) or a pdiff patch (its
// timestamp: any file but Index inside a "*.diff" directory).
func IsImmutable(p string) bool {
	if strings.Contains(p, "/by-hash/") {
		return true
	}
	base := path.Base(p)
	if isPoolArtifact(base) {
		return true
	}
	return base != "Index" && strings.HasSuffix(path.Base(path.Dir(p)), ".diff")
}

// Revalidates reports whether a cached copy of p is checked with upstream
// before it is served: p is neither apt metadata nor immutable.
//
// AIDEV-NOTE: issue #19's follow-up (2026-11-29). The cache knew two
// kinds of file: apt metadata, which a suite's freshness check and
// adoption keep current, and everything else, cached as a blob that never
// needs another look. "Everything else" is right for a package — its name
// carries its version — and wrong for every other file: Ubuntu's release
// upgrader (dists/<suite>-updates/main/dist-upgrader-all/current/, where
// "current" moves at each upgrader update), meta-release, an installer
// image under installer-<arch>/current/, a repository's key. Those stayed
// at their first bytes for as long as clients kept asking for them. The
// rule is therefore written from what is known to be immutable
// (IsImmutable), not from a list of names that are known to change: a
// file nobody has thought of is checked, which costs one conditional
// request, instead of going stale, which nothing reports. Before adding a
// name to IsImmutable, be sure upstream never replaces its bytes.
func Revalidates(p string) bool {
	return !IsMetadata(p) && !IsImmutable(p)
}

// SuitePath returns the canonical suite path for p (see
// aptpath.SuitePath, which owns the grammar). Kept as a proxy-level name
// because callers throughout the package use it.
func SuitePath(p string) string { return aptpath.SuitePath(p) }
