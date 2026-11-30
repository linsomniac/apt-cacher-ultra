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
// download path for it.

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
// AIDEV-NOTE: two of those are behaviour kept, not shortcuts. A hit never
// consulted the allowlist, so a file of a host that has since left it is
// still served from the cache; sending it to the miss path would turn it
// into a 403 (TestServeHTTP_FileOfAHostNoLongerAllowedIsServedAsBefore).
// And a row whose blob is missing must reach upstream without validators:
// a 304 would leave nothing to serve
// (TestServeHTTP_FileWhoseBlobIsGoneIsDownloadedWhole); returning nil lets
// the hit fail its blob read and fall to an ordinary miss.
func (h *Handler) copyToCheck(req *proxy.Request, row *cache.URLPath, validated bool) *cachedCopy {
	if !req.Revalidate || validated || row.BlobHash == nil {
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
