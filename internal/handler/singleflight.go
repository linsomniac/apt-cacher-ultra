package handler

import (
	"errors"
	"sync"
)

// errSFLeaderPanicked is the result a singleflight call's waiters get when
// its leader's fn panicked (the panic continues on the leader's goroutine).
var errSFLeaderPanicked = errors.New("handler: the shared request's leader panicked")

// sfResult is the value the leader of a singleflight call produces and
// every waiter on the same key reads.
//
// blobHash is the sha256 hex of the cached file after a successful
// fetch; on error it is empty. status is the upstream HTTP status (or 0
// when no response was received), used for X-Upstream-Status diagnostics.
//
// SPEC6_5 §2.3: when the post-fetch dispatch validated the body against
// a package_hash row's declared SHA256, validatedHash is set true and
// packageName carries that row's Package: column (empty for pdiff
// patches, which have no package name). Both fields are zero when no
// validation occurred (Phase 1 trust-upstream regime, or metadata).
type sfResult struct {
	blobHash      string
	size          int64
	status        int
	err           error
	validatedHash bool
	packageName   string
	// suiteTracked: the request's suite has a row after the miss's writer
	// operation (spec C3).
	suiteTracked bool
	// unproven: the miss created its suite's row, but a cached signed
	// anchor changed after it was sniffed (cache.CreateResult.Unproven);
	// the leader runs markCachedSignedAnchors after its late registration.
	unproven bool
	// vouchingSuites: the suites whose snapshots vouched a validated .deb.
	vouchingSuites []string
	// created: this miss created its suite's row (cache.SuiteCreated): the
	// leader fires T1 once its response is done (spec C3 T1-on-seed).
	created bool
	// snapshotCount: the strict-mode current_snapshot_count of an
	// errUnvouchedRetryable result, for the refusal's log line.
	snapshotCount int
	// lastModified belongs to the bytes fetched by this singleflight call.
	lastModified string
	// notModified: the fetch was the check of a cached copy and upstream
	// answered 304 (revalidate_file.go). blobHash and lastModified are the
	// cached copy's, nothing was stored, and the response is a hit.
	notModified bool
	// wwwAuthenticate: upstream's WWW-Authenticate values on a 401/403
	// download (fetch.StatusError); serveCacheMiss passes them on only in a
	// client_auth scope. Shared by every waiter: read, never modified.
	wwwAuthenticate []string
}

// sfCall is a single in-flight singleflight call. The leader populates
// res and signals wg; waiters block on wg.Wait then read res.
//
// waiters counts the number of joiners (shared==true returns) — read by
// the leader after fn returns, in forget and so under the group's mutex, to
// emit the SPEC §10 coalescing log line.
type sfCall struct {
	wg      sync.WaitGroup
	res     sfResult
	waiters int
}

// sfGroup coalesces concurrent calls for the same key into one execution
// of fn. The first caller (leader) runs fn; subsequent callers (waiters)
// block until fn returns and then receive the same result.
//
// AIDEV-NOTE: this is a tiny local implementation rather than a
// dependency on x/sync/singleflight. The only specialization we need
// over that package is sfResult — a typed, struct-shaped return that
// carries the blob hash, size, and upstream status. ~30 lines of code
// is not worth a module dependency.
type sfGroup struct {
	mu    sync.Mutex
	calls map[string]*sfCall
}

func newSFGroup() *sfGroup {
	return &sfGroup{calls: make(map[string]*sfCall)}
}

// sfTestHookAfterDone, if non-nil, is invoked between the leader's
// wg.Done and the map-entry deletion. Tests use this to deterministically
// exercise the cleanup window: a caller arriving during this hook proves
// that delete-before-Done would cause a duplicate fetch. Production code
// pays one nil check per leader call.
var sfTestHookAfterDone func()

// Do runs fn under key. If another call is already in flight for the
// same key, it blocks for the in-flight result and returns it with
// shared=true. Otherwise it runs fn, returns its result with
// shared=false (and waiters set to the number of joiners), and removes
// the call from the in-flight map so the next caller can lead.
//
// Do is DoAfter without a previous call; the two AIDEV-NOTEs on DoAfter
// (Done before delete, a panicking leader) describe both.
func (g *sfGroup) Do(key string, fn func() sfResult) (res sfResult, shared bool, waiters int) {
	res, shared, waiters, _ = g.DoAfter(key, nil, fn)
	return res, shared, waiters
}

// DoAfter is Do for a caller that may ask again: it also returns the call
// whose result it returned, and takes the call the caller already has the
// result of (prev; nil for a first attempt). A caller with a prev is never
// handed prev's result again: when prev is still the key's entry, the
// caller leads a new call in its place. Callers retrying the same prev
// coalesce on that new call, as do plain callers arriving later.
//
// AIDEV-NOTE: ordering matters. We must signal wg.Done before deleting
// the map entry, not after. The previous order (delete first, Done
// second) had a race: a caller arriving between delete and Done would
// see no in-flight call and run fn a second time — defeating the
// coalescing guarantee. With Done first, that same caller still finds
// the (just-finished) call in the map, joins it via wg.Wait (which
// returns immediately), and reads the same result.
//
// AIDEV-NOTE: that ordering is why a retry needs prev. A waiter that
// retries at once (serveCacheMiss does, for a result that was the leader's
// alone) can run before the leader has deleted the entry; a plain Do would
// then re-join the finished call and read the result it is retrying. A
// call handed out as prev is finished (a waiter gets it after wg.Wait, the
// leader after wg.Done), so replacing it in the map strands nobody: a
// caller still holding it returns from wg.Wait at once. The leader's late
// cleanup removes the entry only while it is still its own (forget), or it
// would delete the retry's call and let the next caller download twice.
//
// AIDEV-NOTE: a leader whose fn panics completes its call in the deferred
// func below (final review, concurrency M1): its waiters get
// errSFLeaderPanicked, the key is deleted so the next caller leads, and
// the panic continues — unrecovered here, so its original stack reaches
// net/http's recover. Without it every waiter, and every later caller of
// the key, would block in wg.Wait for good, and Handler.Close
// (activeWG.Wait) would hang at shutdown.
func (g *sfGroup) DoAfter(key string, prev *sfCall, fn func() sfResult) (res sfResult, shared bool, waiters int, call *sfCall) {
	g.mu.Lock()
	if c, ok := g.calls[key]; ok && c != prev {
		c.waiters++
		g.mu.Unlock()
		c.wg.Wait()
		return c.res, true, 0, c
	}
	c := &sfCall{}
	c.wg.Add(1)
	g.calls[key] = c
	g.mu.Unlock()

	returned := false
	defer func() {
		if returned {
			return
		}
		c.res = sfResult{err: errSFLeaderPanicked}
		c.wg.Done()
		g.forget(key, c)
	}()
	c.res = fn()
	returned = true
	c.wg.Done()
	if hook := sfTestHookAfterDone; hook != nil {
		hook()
	}
	return c.res, false, g.forget(key, c), c
}

// forget removes c from the map if it is still key's entry (a retry may
// have replaced it, see DoAfter) and returns how many callers joined c.
func (g *sfGroup) forget(key string, c *sfCall) (waiters int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.calls[key] == c {
		delete(g.calls, key)
	}
	return c.waiters
}
