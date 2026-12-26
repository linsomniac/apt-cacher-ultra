package aptpath

import (
	"regexp"
	"strings"
)

// archFilterBinaryRE matches the binary-arch index file shapes that the
// SPEC6_5 §7.2 architecture filter scopes to: Packages files (and their
// compressed variants) plus the Packages.diff/Index pdiff manifest. Per-
// component-arch Release files (binary-<arch>/Release) are deliberately
// NOT covered — they pass through the filter.
var archFilterBinaryRE = regexp.MustCompile(`(?:^|/)binary-([a-z][a-z0-9]*)/(?:Packages(?:\.(?:gz|xz|bz2|lzma|lz4|zst))?|Packages\.diff/Index)$`)

// archFilterSourceRE matches the source-component index files (Sources
// and Sources.diff/Index) — the §7.2 filter treats these under the
// pseudo-arch "source".
var archFilterSourceRE = regexp.MustCompile(`(?:^|/)source/(?:Sources(?:\.(?:gz|xz|bz2|lzma|lz4|zst))?|Sources\.diff/Index)$`)

// flatArchFilterSourceRE matches a flat suite's root Sources index and its
// pdiff Index (spec C5 flat IndexTargets): the filter scopes them to the
// pseudo-arch "source" as it does a component's source/Sources. A flat
// suite's root Packages carries every architecture and is never filtered.
var flatArchFilterSourceRE = regexp.MustCompile(`^(?:Sources(?:\.(?:gz|xz|bz2|lzma|lz4|zst))?|Sources\.diff/Index)$`)

// archFilterOptionalRES are the SPEC6_7 §7 filter extension: per-arch
// OPTIONAL member shapes — Contents (plain and udeb flavor, component
// or suite-root level), cnf Commands, and dep11 Components. Capture 1
// is the arch in each. Foreign-arch instances of these are the bulk of
// the ~160 guaranteed-404 fetch attempts per Ubuntu suite (the main
// archive declares them but only ports.ubuntu.com serves them);
// pre-skipping them under the allowlist saves the traffic and makes
// the adoption_member_skipped log/metric high-signal. Arch-independent
// optional members (dep11 icons, i18n Translations) stay unfiltered.
var archFilterOptionalRES = []*regexp.Regexp{
	regexp.MustCompile(`(?:^|/)Contents-(?:udeb-)?([a-z][a-z0-9]*)(?:\.(?:gz|xz|bz2|lzma|lz4|zst))?$`),
	regexp.MustCompile(`(?:^|/)cnf/Commands-([a-z][a-z0-9]*)(?:\.(?:gz|xz|bz2|lzma|lz4|zst))?$`),
	regexp.MustCompile(`(?:^|/)dep11/Components-([a-z][a-z0-9]*)\.yml(?:\.(?:gz|xz|bz2|lzma|lz4|zst))?$`),
}

// FilteredArchitecture inspects a Release member's suite-relative path
// and reports the architecture tag the SPEC6_5 §7.2 / SPEC6_7 §7
// filter would key on. Returns ("amd64", true) for
// "main/binary-amd64/Packages.gz" or "Contents-amd64.gz", ("source",
// true) for "main/source/Sources.xz", and ("", false) for any path the
// filter does not scope to (Release.gpg, i18n translations, dep11
// icons, per-component-arch Release files, etc.).
//
// The pseudo-arch "all" is exempt by construction: arch:all content
// (e.g. Debian's Contents-all) serves clients of EVERY architecture,
// so no allowlist may filter it — it reports ("", false) like an
// unfiltered path.
//
// suitePath makes it layout-aware (spec C5 flat IndexTargets; the flat
// pdiff arch labels of plan design note 4): a flat suite's root Sources,
// Sources.* and Sources.diff/Index are "source", and its root Packages*
// and Packages.diff/Index — every architecture in one file, the
// pseudo-arch "all" — are never filtered. Under a dists suite a root
// Sources is no shape the filter knows.
func FilteredArchitecture(suitePath, p string) (arch string, filtered bool) {
	if IsFlatSuitePath(suitePath) && flatArchFilterSourceRE.MatchString(p) {
		return "source", true
	}
	if m := archFilterBinaryRE.FindStringSubmatch(p); m != nil {
		// The pseudo-arch "all" is the arch-independent IndexTarget
		// (binary-all/Packages): apt fetches it on EVERY host alongside
		// binary-<host-arch>, so no allowlist may filter it. Skipping it
		// publishes a snapshot that serves an authoritative 404 for
		// `apt update` regardless of the client's architecture. This
		// mirrors the same exemption in the optional-member loop below;
		// keeping both honors FilteredArchitecture's documented contract.
		if m[1] == "all" {
			return "", false
		}
		return m[1], true
	}
	if archFilterSourceRE.MatchString(p) {
		return "source", true
	}
	for _, re := range archFilterOptionalRES {
		if m := re.FindStringSubmatch(p); m != nil {
			if m[1] == "all" {
				return "", false
			}
			return m[1], true
		}
	}
	return "", false
}

// PdiffIndexArchitecture extracts the architecture tag for a pdiff
// Index path per SPEC6_5 §7.3: `binary-<arch>/Packages.diff/Index`
// yields the binary arch; `source/Sources.diff/Index` yields the
// pseudo-arch "source". Returns ("", false) when the path doesn't
// match either shape.
func PdiffIndexArchitecture(p string) (arch string, ok bool) {
	if m := archFilterBinaryRE.FindStringSubmatch(p); m != nil &&
		strings.HasSuffix(p, "/Packages.diff/Index") {
		return m[1], true
	}
	if archFilterSourceRE.MatchString(p) &&
		strings.HasSuffix(p, "/Sources.diff/Index") {
		return "source", true
	}
	return "", false
}
