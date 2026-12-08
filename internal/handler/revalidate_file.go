package handler

// Checking a cached file with upstream before it is served (issue #19's
// follow-up, 2026-11-29).
//
// The cache had two ways to keep a cached file right. Apt metadata is kept
// current by its suite: the freshness check, adoption, snapshots. A package
// needs nothing, because its name carries its version. Every other file was
// treated like a package: cached at first request and served from then on
// without another look. Ubuntu's release upgrader showed what that does.
// Its files live under dists/<suite>-updates/main/dist-upgrader-all/current/
// and "current" moves at each upgrader update, so a cache that had served
// one release upgrade kept handing out that upgrader, and its copy of
// meta-release kept telling clients about the releases it first saw.
//
// Such a file (proxy.Request.Revalidate: neither apt metadata nor a file
// whose name fixes its bytes) is now checked on every hit. The hit does not
// serve; it hands its cached copy to the miss path, which downloads
// conditionally with that copy's validators (fetch.Target.IfNoneMatch,
// IfModifiedSince):
//
//   - 304: the copy is current. It is served as a hit (X-Cache: HIT), and
//     the request line carries upstream_status=304.
//   - 200: the file changed. It is stored and served exactly as a miss.
//   - upstream down, 5xx or timed out: the copy is served stale
//     (HIT-STALE), under serve.serve_stale_when_upstream_down, as stale
//     metadata is.
//   - 4xx: upstream's answer about the file, passed on as on a miss; the
//     cached row stays and is asked about again by the next request.
//
// A copy whose upstream sent no validator cannot be asked about, so it is
// downloaded again each time: slower, never stale.
//
// AIDEV-NOTE: the check goes through serveCacheMiss and runFetch, not
// beside them, on purpose: singleflight then makes one upstream request
// for any number of clients asking at once, the host semaphore and the
// strict-mode and package-hash checks apply unchanged, and a changed file
// is stored by the code that stores every miss. Do not add a second
// download path for it. Since [[upstream_auth]] the path serves a second
// kind of file: metadata of an unadopted suite in a client-only scope,
// whose conditional download carries the client's header (copyToCheck).

import (
	"github.com/linsomniac/apt-cacher-ultra/internal/cache"
	"github.com/linsomniac/apt-cacher-ultra/internal/proxy"
)

// cachedCopy is the cached copy of a file whose hit is being checked with
// upstream: its pool blob and the validators upstream sent with it (empty
// when it sent none).
type cachedCopy struct {
	hash    string
	etag    string
	lastmod string
}

// copyToCheck returns the cached copy of req's file when a hit of row must
// be checked with upstream before it is served, and nil when the hit is
// served as it is: the file is apt metadata or immutable, its bytes were
// just matched against a snapshot's declared hash (validated), its host is
// no longer allowed, or its pool blob is gone.
//
// A second kind of file is checked too: apt metadata in a client-only
// [[upstream_auth]] scope (a client_auth rule without credentials_file;
// sr.rule.ClientOnly()). tryURLPathHit only sees the metadata of a suite
// without an adopted snapshot, and in such a scope the cache's own
// anonymous requests may never adopt it, so a cached copy would go stale
// unnoticed: every request for it is answered from a conditional download
// sent with that client's header (sr.auth, runFetch). 304 serves the copy,
// 200 stores and serves the new file, a 4xx is passed on and leaves the
// copy and its row as they were. sr may be nil, and sr.rule nil: then only
// the first kind is checked.
//
// AIDEV-NOTE: by-hash metadata is the exception to "every request is
// answered from a conditional download". copyToCheck sets sr.cached and
// tryURLPathHit returns "not served", but tryCacheHit then runs
// tryByHashContentAddressed, whose gate 5 lets an in-scope (checked)
// request through: the file is served from the pool by its hash and
// sr.cached is dropped. Harmless — the client's check asked upstream about
// this very URL, and a by-hash file's name fixes its bytes, so it cannot go
// stale (pinned in TestClientAuth_ByHashOutsideScope: a second in-scope
// by-hash request is a HEAD and no GET).
//
// AIDEV-NOTE: two kinds of file take this path: a file that is neither
// metadata nor immutable (req.Revalidate), and metadata of an unadopted
// suite in a client-only scope (design doc 2026-12-07-upstream-auth,
// "Metadata in a scope without credentials"). Out of every such scope
// metadata hits are served from the cache as before
// (TestNoRule_CopyToCheckUnchanged).
//
// AIDEV-NOTE: two of those are behaviour kept, not shortcuts. A hit never
// consulted the allowlist, so a file of a host that has since left it is
// still served from the cache; sending it to the miss path would turn it
// into a 403 (TestServeHTTP_FileOfAHostNoLongerAllowedIsServedAsBefore).
// And a row whose blob is missing must reach upstream without validators:
// a 304 would leave nothing to serve
// (TestServeHTTP_FileWhoseBlobIsGoneIsDownloadedWhole); returning nil lets
// the hit fail its blob read and fall to an ordinary miss.
func (h *Handler) copyToCheck(req *proxy.Request, row *cache.URLPath, validated bool, sr *suiteReq) *cachedCopy {
	askEachTime := sr != nil && sr.rule.ClientOnly() && req.IsMetadata // ClientOnly is false for a nil rule
	if (!req.Revalidate && !askEachTime) || validated || row.BlobHash == nil {
		return nil
	}
	if !h.fetch.HostAllowed(req.CanonicalHost) {
		return nil
	}
	if exists, err := h.cache.BlobExists(*row.BlobHash); err != nil || !exists {
		return nil
	}
	c := &cachedCopy{hash: *row.BlobHash}
	if row.UpstreamETag != nil {
		c.etag = *row.UpstreamETag
	}
	if row.UpstreamLastMod != nil {
		c.lastmod = *row.UpstreamLastMod
	}
	return c
}
