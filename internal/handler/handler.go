// Package handler is the http.Handler that wires proxy + fetch + cache.
//
// SPEC §6.1 (cache hit fast path) and §6.2 (singleflight miss path) live
// here. Every other internal package — proxy for canonicalization, cache
// for storage, fetch for upstream I/O — is composed at this layer into
// the request behavior an apt client sees.
package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/aptpath"
	"github.com/linsomniac/apt-cacher-ultra/internal/cache"
	"github.com/linsomniac/apt-cacher-ultra/internal/clientaddr"
	"github.com/linsomniac/apt-cacher-ultra/internal/config"
	"github.com/linsomniac/apt-cacher-ultra/internal/fetch"
	"github.com/linsomniac/apt-cacher-ultra/internal/flipgate"
	"github.com/linsomniac/apt-cacher-ultra/internal/hostsem"
	"github.com/linsomniac/apt-cacher-ultra/internal/integrity"
	"github.com/linsomniac/apt-cacher-ultra/internal/observability"
	"github.com/linsomniac/apt-cacher-ultra/internal/proxy"
	"github.com/linsomniac/apt-cacher-ultra/internal/upstreamauth"
	"github.com/linsomniac/apt-cacher-ultra/internal/usage"
	"github.com/linsomniac/apt-cacher-ultra/internal/wallclock"
)

// Compile-time assertion: *cache.BlobWriter satisfies fetch.FetchDst.
// The handler relies on this — runFetch hands the BlobWriter directly
// to fetch.Fetch as the destination — so an interface drift in either
// package surfaces here at build time rather than as a runtime panic.
var _ fetch.FetchDst = (*cache.BlobWriter)(nil)

// Fetcher is the subset of *fetch.Client the handler uses; an interface
// so virtual-clock simulations can drive the handler with an in-memory
// upstream — the real client does not advance testing/synctest time.
type Fetcher interface {
	HostAllowed(host string) bool
	Fetch(ctx context.Context, target *fetch.Target, dst fetch.FetchDst) (*fetch.FetchResult, error)
}

// Compile-time assertion: *fetch.Client satisfies Fetcher. Production
// wiring (cmd/apt-cacher-ultra/main.go) keeps passing a *fetch.Client
// unchanged; this assertion catches an interface drift at build time.
var _ Fetcher = (*fetch.Client)(nil)

// FreshnessChecker is the subset of *freshness.Checker the handler uses
// to fire SPEC §7.1 T1 triggers. Defined as an interface so handler
// tests can supply a recorder without spinning up the real freshness
// package.
type FreshnessChecker interface {
	Check(ctx context.Context, scheme, host, suitePath string)
}

// Revalidator is the freshness checker's side of request-time
// revalidation (freshness.revalidate_wait; *freshness.Checker implements
// it). Before the handler serves a suite's anchor it runs the suite's
// check and waits, within its bound, for the check and for the adoption of
// a new release (revalidateAnchor).
type Revalidator interface {
	// CheckNow runs the suite's freshness check as Check does and returns
	// how it ended: the freshness_check result, or busy, skipped or failed.
	CheckNow(ctx context.Context, scheme, host, suitePath string) string
	// AwaitSuite waits while a check of the suite, or the adoption a check
	// started, is in flight — at most until start + wait, and not at all
	// for one already wait old — and reports that check's result, whether
	// its adoption published a new snapshot, and whether it had ended.
	AwaitSuite(ctx context.Context, scheme, host, suitePath string, start time.Time, wait time.Duration) (check string, published, settled bool)
}

// AdoptionWaiter is strict mode's view of the freshness checker's signed
// adoptions in flight (spec C10, D10; *freshness.Checker implements it).
// nil (adoption disabled) refuses at once, as before.
type AdoptionWaiter interface {
	// AdoptionsInFlight reports whether a signed adoption is in flight on
	// the canonical host.
	AdoptionsInFlight(host string) bool
	// WaitHostAdoptions waits until none is — at most min(15 s, 25 s −
	// the time since the request started at start) — and reports whether
	// to re-run the lookup once: false when 64 requests already wait on
	// the host or less than 1 s of the budget is left, and false too when
	// ctx ended during the wait (the caller answers client_canceled).
	WaitHostAdoptions(ctx context.Context, host string, start time.Time) bool
}

// Config carries handler dependencies. All non-pointer fields are
// optional and defaulted in New.
type Config struct {
	Usage  *usage.Collector
	Parser *proxy.Parser
	Cache  *cache.Cache
	Fetch  Fetcher
	Logger *slog.Logger

	// HostLimiter bounds concurrent upstream connections to a single
	// canonical host. SPEC §9.3. Required; New returns an error on a
	// nil value. Sharing one limiter with the freshness checker
	// keeps both code paths under the same per-host budget.
	HostLimiter *hostsem.Sem

	// Freshness is the SPEC §7 checker. Optional: when nil, T1
	// triggers are disabled (tests, or operators who explicitly
	// disabled freshness in config).
	Freshness FreshnessChecker

	// Adoptions lets strict mode wait for adoptions in flight on the
	// request's host before refusing an unvouched .deb (spec C10). nil:
	// no wait.
	Adoptions AdoptionWaiter

	// Revalidator and RevalidateWait are request-time revalidation
	// (freshness.revalidate_wait): how long a request for a suite's
	// InRelease or Release may wait for the cache to ask upstream and to
	// publish a new release before it is answered from the current
	// snapshot. A nil Revalidator or a zero wait is off: anchors are
	// served at once and the check runs after the response, as before.
	Revalidator    Revalidator
	RevalidateWait time.Duration

	// Serve is the SPEC §6.4 / §8 stale-serve policy. Zero value is
	// safe (both flags off): the handler will always 502 on a metadata
	// miss with upstream down rather than serving a stale cached copy,
	// and likewise when the upstream check of a cached file
	// (revalidate_file.go) cannot be made.
	// Production goes through config.Load, which pre-seeds both flags
	// to the SPEC §5.1 defaults (true) before the TOML decode — see
	// config.defaultConfig — so an operator's omitted [serve] section
	// keeps the documented SPEC behavior. Callers building a Config
	// programmatically (e.g. tests) must seed the bools by hand.
	Serve config.ServeConfig

	// RefuseUnvouchedDebs is the SPEC3 §6.1 strict-mode flag. See
	// integrity.refuse_unvouched_debs in SPEC3 §5.1.
	RefuseUnvouchedDebs bool

	// AdoptionEnabled is read from config.Adoption.Enabled. The
	// strict-mode predicate explicitly checks this — flipping the
	// master switch off is a deliberate operator return to
	// trust-upstream posture, and strict mode honors that even when
	// stale current_snapshot_id rows persist from prior runs (SPEC3
	// §6.1 / Q17).
	AdoptionEnabled bool

	// AdoptionArchitectures is the adoption allowlist. It is used only to
	// explain missing indexes excluded by the current configuration.
	AdoptionArchitectures []string

	// FlipGate is the spec C8 flip barrier, shared with the adopter
	// (freshness.Adopter.FlipGate). nil, or a gate with a zero quiet
	// period, never holds or tracks anything (the pre-C8 behaviour).
	FlipGate *flipgate.Gate

	// KeepDisplaced is gc.keep_displaced. Spec C8 retained by-hash serves
	// a by-hash request the current snapshot lacks from the suite's newest
	// KeepDisplaced+1 displaced, non-retired snapshots; 0 disables it.
	KeepDisplaced int

	// MaxSuites is freshness.max_suites: the spec C3 suite-row caps (this
	// many rows in all, a tenth of it per canonical host). 0 is unbounded
	// (tests); production configs validate it to at least 10.
	MaxSuites int

	// SuiteGuard holds a suite's in-memory mutex for cap eviction (spec
	// C3); production passes the freshness checker. nil evicts without
	// holding one (no checker, so no in-memory suite state).
	SuiteGuard cache.SuiteGuard

	// UpstreamAuth is the [[upstream_auth]] rule set. nil, or a set
	// without a client_auth rule, means no client check (client_auth.go):
	// not one extra upstream request. With a client_auth rule, New requires
	// Prober, CheckLimiter and a positive CheckTimeout.
	UpstreamAuth *upstreamauth.Set
	// Prober asks upstream whether a client may have a URL (production:
	// the fetch client).
	Prober Prober
	// CheckLimiter is the per-host limit of client checks, separate from
	// HostLimiter so a check never waits behind downloads.
	CheckLimiter *hostsem.Sem
	// CheckTimeout is the deadline of one check.
	CheckTimeout time.Duration
}

// Prober is the fetch client's side of the client check (client_auth.go).
type Prober interface {
	Probe(ctx context.Context, target *fetch.Target) (*fetch.ProbeResult, error)
}

// Compile-time assertion: *fetch.Client satisfies Prober.
var _ Prober = (*fetch.Client)(nil)

// ConnectHandler is the SPEC6 §2.2 CONNECT pipeline contract.
// internal/proxy.ConnectHandler implements it. The handler.Handler
// invokes ServeCONNECT when a CONNECT request arrives AND a
// non-nil connect handler is installed (`tls_mitm.enabled = true`
// path); otherwise CONNECT falls into the existing 405 branch.
//
// Defined here as an interface rather than imported as a concrete
// type to keep the handler→proxy dependency direction clean — the
// handler already imports proxy for *proxy.Parser, and the
// interface keeps the test seam minimal.
type ConnectHandler interface {
	ServeCONNECT(w http.ResponseWriter, r *http.Request)
}

// Handler is the apt-cacher-ultra http.Handler. Construct via New.
//
// Close drains in-flight fetches at shutdown — see SPEC §9.5 step 3. The
// handler keeps a lifecycle ctx (lifecycleCtx) that miss fetches are
// rooted at instead of the request ctx, so a leader's client disconnect
// does not abort an in-flight fetch that other waiters are still
// blocked on. Close cancels that lifecycle ctx and waits on activeWG
// for currently-running ServeHTTP invocations to complete.
type Handler struct {
	usage     *usage.Collector
	parser    *proxy.Parser
	cache     *cache.Cache
	fetch     Fetcher
	sf        *sfGroup
	sem       *hostsem.Sem
	freshness FreshnessChecker
	adoptions AdoptionWaiter
	// revalidator and revalidateWait: request-time revalidation
	// (revalidate.go). nil or zero: off.
	revalidator    Revalidator
	revalidateWait time.Duration
	serve          config.ServeConfig
	logger         *slog.Logger

	// SPEC3 §6.1 strict-mode flags. refuseUnvouchedDebs gates the
	// 502-on-unvouched-deb behavior; adoptionEnabled is checked
	// explicitly so flipping the master adoption switch off
	// deactivates strict mode regardless of stale current_snapshot_id
	// rows.
	refuseUnvouchedDebs   bool
	adoptionEnabled       bool
	adoptionArchitectures []string

	// flipGate is the spec C8 barrier (see anchorStart); nil or disabled
	// when off.
	flipGate *flipgate.Gate

	// keepDisplaced bounds retained by-hash (see tryDisplacedByHash).
	keepDisplaced int

	// Spec C3 suite rows: the caps, the eviction guard, the cap-rejection
	// cache and suite_seed_rejected's rate limiter.
	maxSuites  int
	suiteGuard cache.SuiteGuard
	rejections seedRejections
	seedWarn   observability.LogLimiter

	// flatRoot is flat_host_root_unsupported's rate limiter (spec C2).
	flatRoot observability.LogLimiter

	// The client check (client_auth.go): the rule set, and how a check
	// asks upstream. upstreamAuth nil: no rules.
	upstreamAuth *upstreamauth.Set
	prober       Prober
	checkLimiter *hostsem.Sem
	checkTimeout time.Duration

	// cachedAnchorsHook, when set (tests only), runs right after
	// cachedAnchors' read: the window in which a changed anchor row makes
	// a creation unproven.
	cachedAnchorsHook func()

	// backstopHook, when set (tests only), runs at the top of
	// markCachedSignedAnchors with the backstop's bounded context: a hook
	// that waits on it stands in for a pool or writer that never answers
	// (TestServeHTTP_BackstopIsBoundedBeforeTheBody).
	backstopHook func(ctx context.Context)

	// strictLookupHook, when set (tests only), runs on the hit path between
	// its two strict-mode lookups — after DeclaredHashesForPath found no row
	// for a .deb, before the host's coverage read — the one window in which
	// the request's context can end with the first lookup done
	// (TestServeHTTP_StrictCanceledBetweenTheLookups, deferred minor E-71).
	strictLookupHook func()

	// existsReads counts anchorStart's registration reads (tests: deferred
	// minor C-23, no read while the barrier is off); suiteExistsForTest,
	// when set (tests only), answers them instead of the cache.
	existsReads        atomic.Int64
	suiteExistsForTest func(cache.SuiteKey) (bool, error)

	// unvouchedPassthroughLog rate-limits the
	// unvouched_deb_passthrough_no_coverage event to once per (host,
	// path, hour) so steady incomplete-coverage traffic doesn't flood
	// the journal. Map keys are "host|path|hourBucket"; values are
	// the unix timestamp of the bucket's first hit (used only for
	// debugging — presence in the map is what gates emission).
	unvouchedPassthroughLog   map[string]int64
	unvouchedPassthroughLogMu sync.Mutex

	lifecycleCtx    context.Context
	lifecycleCancel context.CancelFunc
	activeWG        sync.WaitGroup

	// connect is the SPEC6 §2.2 CONNECT pipeline. nil when
	// tls_mitm.enabled = false; ServeHTTP falls through to the
	// existing 405-method-not-allowed branch in that case. Set
	// once at startup before the listener accepts traffic, so no
	// locking is required for reads from ServeHTTP.
	connect ConnectHandler
}

// New constructs a Handler from validated dependencies. Returns an error
// if any required dependency is nil.
func New(cfg Config) (*Handler, error) {
	if cfg.Parser == nil {
		return nil, errors.New("handler: nil Parser")
	}
	if cfg.Cache == nil {
		return nil, errors.New("handler: nil Cache")
	}
	// AIDEV-NOTE: Fetch is an interface: a typed-nil *fetch.Client passes
	// this check and panics on first use. Callers pass a constructed
	// client (main.go) or a test fake.
	if cfg.Fetch == nil {
		return nil, errors.New("handler: nil Fetch")
	}
	if cfg.HostLimiter == nil {
		return nil, errors.New("handler: nil HostLimiter")
	}
	if cfg.KeepDisplaced < 0 {
		return nil, errors.New("handler: negative KeepDisplaced")
	}
	if cfg.MaxSuites < 0 {
		return nil, errors.New("handler: negative MaxSuites")
	}
	if hasClientAuth(cfg.UpstreamAuth) {
		switch {
		case cfg.Prober == nil:
			return nil, errors.New("handler: a client_auth rule needs a Prober")
		case cfg.CheckLimiter == nil:
			return nil, errors.New("handler: a client_auth rule needs a CheckLimiter")
		case cfg.CheckTimeout <= 0:
			return nil, errors.New("handler: a client_auth rule needs a positive CheckTimeout")
		}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	lifecycleCtx, lifecycleCancel := context.WithCancel(context.Background())
	h := &Handler{
		parser:                  cfg.Parser,
		cache:                   cfg.Cache,
		fetch:                   cfg.Fetch,
		sf:                      newSFGroup(),
		sem:                     cfg.HostLimiter,
		freshness:               cfg.Freshness,
		adoptions:               cfg.Adoptions,
		revalidator:             cfg.Revalidator,
		revalidateWait:          cfg.RevalidateWait,
		serve:                   cfg.Serve,
		logger:                  logger,
		refuseUnvouchedDebs:     cfg.RefuseUnvouchedDebs,
		adoptionEnabled:         cfg.AdoptionEnabled,
		adoptionArchitectures:   slices.Clone(cfg.AdoptionArchitectures),
		usage:                   cfg.Usage,
		flipGate:                cfg.FlipGate,
		keepDisplaced:           cfg.KeepDisplaced,
		maxSuites:               cfg.MaxSuites,
		suiteGuard:              cfg.SuiteGuard,
		upstreamAuth:            cfg.UpstreamAuth,
		prober:                  cfg.Prober,
		checkLimiter:            cfg.CheckLimiter,
		checkTimeout:            cfg.CheckTimeout,
		unvouchedPassthroughLog: make(map[string]int64),
		lifecycleCtx:            lifecycleCtx,
		lifecycleCancel:         lifecycleCancel,
	}
	h.rejections.onPanic = func(v any) {
		h.logGoroutinePanic("handler_goroutine_panicked", &rejectionPanicStackLogged, v, "where", "seed_rejections")
	}
	return h, nil
}

// rejectionPanicStackLogged limits the cap-rejection sweep's panic stack to
// one per process.
var rejectionPanicStackLogged atomic.Bool

// allowHeader returns the SPEC6 §2.5 Allow header for a 405
// response: "GET, HEAD, CONNECT" when MITM is enabled, "GET, HEAD"
// otherwise. The CONNECT branch in ServeHTTP also emits this on
// the rare in-transit-disabled case (connect handler nil despite
// the spec-listed wire form), preserving the documented contract
// that an inappropriate method response always names every
// supported method.
func (h *Handler) allowHeader() string {
	if h.connect != nil {
		return "GET, HEAD, CONNECT"
	}
	return "GET, HEAD"
}

// SetConnectHandler installs the SPEC6 §2.2 CONNECT pipeline.
// MUST be called BEFORE the http.Server starts accepting traffic
// — there is no internal locking on h.connect because the field
// is read concurrently from ServeHTTP and writing it after the
// listener is up would race those reads. Pass nil to detach
// (only useful in tests).
//
// main.go's wiring sequence is:
//
//	h, _ := handler.New(...)        // h.connect == nil
//	if cfg.TlsMitm.Enabled {
//	    ch, _ := proxy.NewConnectHandler(... Dispatch: h.ServeHTTP ...)
//	    h.SetConnectHandler(ch)     // BEFORE Server.Serve
//	}
//	srv.Serve(ln)
func (h *Handler) SetConnectHandler(c ConnectHandler) {
	h.connect = c
}

// Close implements SPEC §9.5 step 3: cancel any in-flight upstream
// fetches and wait for active ServeHTTP invocations to return. Safe to
// call multiple times; lifecycleCancel is idempotent and Wait is too.
//
// Contract: Close MUST be called only after the embedding *http.Server
// has been Shutdown (or otherwise stopped accepting new requests).
// Otherwise activeWG.Add(1) at the top of ServeHTTP can race
// activeWG.Wait() here, which is undefined behavior. Calling Close
// after Server.Shutdown returns guarantees no new ServeHTTP starts.
func (h *Handler) Close() {
	h.lifecycleCancel()
	h.rejections.close()
	h.activeWG.Wait()
}

// X-Cache outcome strings written to the response. SPEC §2.7.
const (
	cacheHit         = "HIT"
	cacheMiss        = "MISS"
	cacheHitStale    = "HIT-STALE"
	cacheCoalesced   = "HIT-COALESCED"
	hdrXCache        = "X-Cache"
	hdrXCacheAge     = "X-Cache-Age"
	hdrXUpstreamStat = "X-Upstream-Status"
	// hdrXCacheSnapshot identifies the suite_snapshot.snapshot_id under
	// which a metadata response was resolved. SPEC2 §3 mandates this
	// diagnostic header on every Phase 2 snapshot-scoped hit so operators
	// (and the e2e test harness) can confirm that the response came from
	// the verified set rather than the trust-upstream Phase 1 path.
	hdrXCacheSnapshot = "X-Cache-Snapshot"
)

// SPEC2 §6.2 .deb miss-path validation sentinels. The handler maps
// these onto the same fail-closed shape (502 + Retry-After: 60) the
// hit-path uses, but with separate identities so respondError can log
// the right outcome string and operators can grep for either category.
var (
	// ErrPackageHashMismatch fires when a successful fetch's bytes
	// disagree with the *single* declared hash recorded by some current
	// snapshot's package_hash. Mirrors the "hash_validation_failure"
	// log keyword from SPEC2 §6.2.
	ErrPackageHashMismatch = errors.New("handler: fetched .deb hash disagrees with package_hash declaration")
	// ErrPackageHashConflict fires when two or more current snapshots
	// disagree on the declared hash for the same .deb path. Cache cannot
	// safely pick one; surfaces as 502 with the SPEC2 §6.1 step 6 log
	// keyword "package_hash_conflict".
	ErrPackageHashConflict = errors.New("handler: snapshots disagree on .deb declared hash")

	// ErrSnapshotMemberMismatch fires when SPEC2 §6.2 metadata recovery
	// (re-fetch of an adopted-suite metadata path whose pool blob is
	// missing) returns bytes whose sha256 disagrees with the
	// snapshot_member.declared_sha256. Indicates upstream has rolled
	// forward and the snapshot is stale; the next adoption flips
	// forward to the new InRelease and the path becomes serveable
	// again. respondError emits 502 + Retry-After: 30 (the same shape
	// writeFailClosed would have used had recovery not been attempted).
	ErrSnapshotMemberMismatch = errors.New("handler: re-fetched snapshot metadata hash disagrees with declared hash")

	// ErrUpstreamNoContent fires when upstream answers 204 No Content
	// on a miss of a path proxy.IsMetadata does not classify as an
	// index or metadata (a .deb or any other package file), or of an
	// anchor (InRelease, Release, Release.gpg): the maintainer's rulings
	// of 2026-11-05 make that an upstream error, as before commit
	// 3a6d5ba (the history is in runFetch's AIDEV-NOTE). respondError
	// emits 502 + Retry-After (outcome bad_gateway, upstream_status
	// 204); nothing is cached.
	ErrUpstreamNoContent = errors.New("handler: upstream answered 204 No Content for a package file or an anchor")

	// ErrUnvouchedDebRefused fires when the SPEC3 §6.1/§6.2 strict-mode
	// predicate refuses an unvouched .deb on the miss path. respondError
	// maps this to 502 + Retry-After: 60 with outcome
	// "unvouched_deb_refused" — distinct from package_hash_mismatch
	// (Phase 2 declared-hash failure) and bad_gateway (Phase 1 fetch
	// failure) so operators can grep for the strict-mode contribution.
	ErrUnvouchedDebRefused = errors.New("handler: unvouched .deb refused (strict mode)")

	// errUnvouchedRetryable: strict mode would refuse a missed .deb while
	// a signed adoption is in flight on its host (spec C10). runFetch
	// returns it inside singleflight; serveCacheMiss waits and retries
	// once, and turns a second one into ErrUnvouchedDebRefused.
	errUnvouchedRetryable = errors.New("handler: unvouched .deb, an adoption is in flight on the host")
)

// ServeHTTP routes one apt request through the cache.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// SPEC §9.5: track this invocation so Close() can wait for the
	// drain before main returns and the cache is torn down. Add
	// happens at entry so by the time Server.Shutdown returns there
	// is no goroutine that could still call Add later.
	h.activeWG.Add(1)
	defer h.activeWG.Done()

	// SPEC5 §10.4.1 inflight gauge — pair with the WaitGroup so the
	// metric matches what the §9.5 drain is actually waiting on.
	inflightRequests.Inc()
	defer inflightRequests.Dec()

	start := time.Now()

	// SPEC6 §2.2 / §2.5: CONNECT goes to the MITM pipeline when
	// installed; without it, the pre-Phase-6 "405 method not
	// allowed" behavior is preserved. The CONNECT handler emits
	// its own mitm_connect log line, so we DO NOT call logRequest
	// here for CONNECT — that would double-log every tunneled
	// request.
	if r.Method == http.MethodConnect {
		if h.connect != nil {
			h.connect.ServeCONNECT(w, r)
			return
		}
		w.Header().Set("Allow", h.allowHeader())
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		h.logRequest(r, "", "", "method_not_allowed", http.StatusMethodNotAllowed, 0, false, 0, start)
		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", h.allowHeader())
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		h.logRequest(r, "", "", "method_not_allowed", http.StatusMethodNotAllowed, 0, false, 0, start)
		return
	}

	// CONNECT framing is excluded; each tunneled GET/HEAD comes back through
	// this handler. Count actual successful writes, including partial serves.
	if h.usage != nil {
		cw := &countingWriter{ResponseWriter: w}
		w = cw
		defer func() {
			status := cw.statusCode()
			bytes := cw.bytes
			if r.Method == http.MethodHead || status < 200 || status >= 300 {
				bytes = 0
			}
			cacheStatus := cw.Header().Get(hdrXCache)
			hit := (status >= 200 && status < 300 || status == http.StatusNotModified) &&
				(cacheStatus == cacheHit || cacheStatus == cacheHitStale || cacheStatus == cacheCoalesced)
			h.usage.RecordServe(bytes, time.Since(start), hit)
		}()
	}

	req, err := h.parser.Parse(r.RequestURI, r.Host)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		h.logRequest(r, "", "", "bad_request", http.StatusBadRequest, 0, false, 0, start)
		return
	}
	// Spec C2: a flat repository at the host root gets no suite; say so
	// (rate-limited) and serve the request as before. A host the allowlist
	// forbids never takes the minute's one line: its miss is refused below,
	// and the line's canonical_host and detail would be wrong.
	if req.IsMetadata && req.SuitePath == "" && aptpath.IsFlatHostRootPath(req.Path) && h.fetch.HostAllowed(req.CanonicalHost) {
		h.noteFlatHostRoot(req)
	}

	// [[upstream_auth]]: on a host with any rule, a path with a dot-dot
	// segment, or an upstream URL on another port than the rules', is
	// refused outright.
	//
	// AIDEV-NOTE: security-relevant; must stay before checkClient, the flip
	// barrier, anchor revalidation and every cache lookup (hit, by-hash pool
	// fallback, miss). Scope is decided on the literal path
	// ("/public/../private/x" or "/private/..;/open/…" matches its first
	// prefix) while the upstream resolves the dots, so such a request could
	// pass a check on another URL than the one it names, be served a pooled
	// blob through gate 5 of tryByHashContentAddressed (which trusts
	// sr.rule), or get the cache's credentials outside its scope. apt never
	// sends such a path. Likewise the cache key has no port while the
	// upstream URL keeps the client's (final review F1): a request for
	// another port of the host would be checked by, and download from,
	// whatever answers there, and then be served what was cached through the
	// rule's port. Hosts without rules and http requests are unchanged
	// (TestDotDot_* in client_auth_dotdot_test.go, TestPort_* in
	// client_auth_port_test.go). The predicates are
	// upstreamauth.HasDotDotSegment and upstreamauth.EffectivePort of
	// req.UpstreamURL (the URL the check and the download use), each the one
	// definition.
	if port, ok := h.upstreamAuth.HostPort(req.CanonicalScheme, req.CanonicalHost); ok {
		if upstreamauth.HasDotDotSegment(req.Path) {
			http.Error(w, "path has a dot-dot segment", http.StatusBadRequest)
			h.logRequest(r, req.CanonicalHost, req.Path, "bad_request", http.StatusBadRequest, 0, false, 0, start)
			return
		}
		if !upstreamURLOnPort(req.UpstreamURL, port) {
			http.Error(w, "this host is served on port "+strconv.Itoa(port)+" only", http.StatusBadRequest)
			h.logRequest(r, req.CanonicalHost, req.Path, "bad_request", http.StatusBadRequest, 0, false, 0, start)
			return
		}
	}

	// [[upstream_auth]] client_auth scopes: ask upstream whether this
	// client may have this URL (client_auth.go). Out of every such scope it
	// does nothing.
	//
	// AIDEV-NOTE: the check must stay before anchor revalidation, the flip
	// barrier and the hit path: a refused client must not be served a cached
	// copy, nor start a freshness check or hold a barrier registration. It
	// must also stay after Parse (scope is decided on the canonical host and
	// path) and keep failing closed without a stale serve.
	rule, authHdr, ok := h.checkClient(w, r, req, start)
	if !ok {
		return
	}
	if rule != nil && rule.ClientAuth {
		r = withAuthCheck(r, authCheckAllowed)
	}

	// Spec C3: what this request knows about its suite's row, threaded
	// through the hit, miss and stale paths. Its barrier token's Done runs
	// once the response has been written, also for a token registered
	// after the request created the suite's row.
	sr := newSuiteReq(req)
	sr.rule, sr.auth = rule, authHdr
	defer func() { sr.tok.Done() }()

	// An anchor request carries a trace for its request line, and — with
	// freshness.revalidate_wait — first asks upstream, waiting within that
	// bound for the answer and for a new release's adoption
	// (revalidate.go). Before the barrier registration below: a request
	// waiting for an adoption must not count as a serve of the old anchor.
	if isAnchor(req) {
		sr.anchor = &anchorTrace{checkedAgo: -1, behind: -1}
		r = r.WithContext(context.WithValue(r.Context(), anchorTraceKey{}, sr.anchor))
		h.revalidateAnchor(r, req, start, sr)
		if clientLeft(w, r) {
			h.logRequest(r, req.CanonicalHost, req.Path, "client_canceled", http.StatusServiceUnavailable, 0, false, 0, start)
			return
		}
	}

	// Spec C8: register an anchor serve with the flip barrier before
	// anything reads the snapshot pointer (it may wait here while the
	// suite's flip holds anchors) and before host-slot acquisition and
	// singleflight.
	if t := h.anchorStart(r, req); t != nil {
		sr.tok = t
		if r = heldContext(r, t); clientLeft(w, r) {
			h.logRequest(r, req.CanonicalHost, req.Path, "client_canceled", http.StatusServiceUnavailable, 0, false, 0, start)
			return
		}
	}

	// Fast path: SPEC §6.1.
	if served, outcome, status, body, validation := h.tryCacheHit(w, r, req, start, sr); served {
		if outcome == "" {
			outcome = "hit"
		}
		// A hit's late registration (onboarding, or a row created after
		// anchorStart's read) may have waited too (heldContext of the entry
		// token again is harmless).
		h.logRequestWithValidation(heldContext(r, sr.tok), req.CanonicalHost, req.Path, outcome, status, body, false, 0, start, validation)
		return
	}

	// SPEC §6.6 short-circuit: reject disallowed hosts before allocating
	// per-host bookkeeping (singleflight entry, semaphore slot). The
	// fetch layer would also reject this host once we got there, but
	// without this pre-check an attacker could send requests for many
	// distinct disallowed hostnames and grow handler-side maps before
	// the fetch path's allowlist fires.
	if !h.fetch.HostAllowed(req.CanonicalHost) {
		http.Error(w, "forbidden", http.StatusForbidden)
		h.logRequest(r, req.CanonicalHost, req.Path, "forbidden", http.StatusForbidden, 0, false, 0, start)
		return
	}

	// Miss: SPEC §6.2.
	h.serveCacheMiss(w, r, req, start, sr)
}

// tryCacheHit attempts to serve from disk. Returns served=true if the
// response was sent (success, snapshot 404, package_hash conflict 502, or
// a 5xx during streaming). status and bytesWritten are best-effort for
// logging — http.ServeContent does the real header writes.
//
// SPEC2 §6.1 splits the lookup based on whether the request is metadata
// under a Phase-2-adopted suite. Four regimes flow out of this method:
//
//  1. Metadata under a suite with current_snapshot_id != NULL: lookup
//     goes through suite_freshness → snapshot_member, with NO Phase 1
//     url_path fallback. A miss in snapshot_member returns 404 — once
//     a suite is adopted, the snapshot is the contract. The one
//     exception is a by-hash member one of the suite's displaced
//     snapshots declared (spec C8 retained by-hash).
//  2. Metadata without a snapshot pointer (pre-Phase-2 / never-adopted):
//     Phase 1 url_path lookup, identical to SPEC §6.1 — except in a
//     client-only [[upstream_auth]] scope, where a found copy is not served
//     as it is but handed to the miss path for a conditional download with
//     the client's header (copyToCheck, revalidate_file.go).
//  3. Non-metadata (.deb, etc.): Phase 1 url_path lookup, then
//     defense-in-depth check against package_hash. SPEC2 §6.1 step 5
//     evicts a stale row whose hash disagrees with the snapshot's
//     declared hash. A file that is neither metadata nor immutable (the
//     release upgrader's files, a repository key) is not served from
//     here: its cached copy goes to the miss path, which asks upstream
//     with the copy's validators (revalidate_file.go).
//  4. SPEC2 §0 #4 by-hash content-addressed fallback (last-resort):
//     when the path is `…/by-hash/SHA256/<hex>` AND the standard
//     lookups all missed AND the suite is *not* adopted, serve from
//     pool/<hex> directly when it exists. The URL's hash IS the content
//     hash, so this is safe by construction — see tryByHashContentAddressed.
//
// The fast path on every successful return is one DB read, one stat, one
// open(2), and one ServeContent — order-of-microseconds.
func (h *Handler) tryCacheHit(w http.ResponseWriter, r *http.Request, req *proxy.Request, start time.Time, sr *suiteReq) (served bool, outcome string, status int, bytesWritten int64, validation packageValidation) {
	if req.IsMetadata && req.SuitePath != "" {
		served, status, body, handled, displaced := h.trySnapshotHit(w, r, req, start, sr)
		if !handled {
			// Spec C8 (final review R4 #1): an anchor of a suite whose row
			// appeared after ServeHTTP's anchorStart read it absent — another
			// request's miss or onboarding created it in between — registers
			// now, before its suite's snapshot pointer is read again or its
			// url_path anchor is served, and re-dispatches through the
			// snapshot path as a late registration always does (FW-4 (c)).
			// registerLate does nothing for a registered serve, an untracked
			// suite or a file the barrier does not hold.
			if t := h.registerLate(r, req, sr); t != nil {
				if clientLeft(w, r) {
					return true, "client_canceled", http.StatusServiceUnavailable, 0, packageValidation{}
				}
				served, status, body, handled, displaced = h.trySnapshotHit(w, r, req, start, sr)
			}
		}
		if handled {
			return served, "", status, body, packageValidation{SnapshotDisplaced: displaced}
		}
	}
	if served, outcome, status, body, v := h.tryURLPathHit(w, r, req, start, sr); served {
		return served, outcome, status, body, v
	}
	// SPEC2 §0 #4: when both lookups missed for a non-adopted metadata
	// path of the form .../by-hash/SHA256/<hex>, the existing pool/
	// content-addressed store may already hold the right bytes (cross-
	// suite dedup, or a prior fetch under a different URL). Serve them
	// directly — pool's content addressing makes this safe without a
	// snapshot_member row, but the gate above ensures we never bypass
	// an adopted suite's §6.1 contract.
	if req.IsMetadata {
		served, status, body := h.tryByHashContentAddressed(w, r, req, sr)
		return served, "", status, body, packageValidation{}
	}
	return false, "", 0, 0, packageValidation{}
}

// trySnapshotHit is the SPEC2 §6.1 metadata fast path. Returns
// handled=true when the request was satisfied (served from a snapshot —
// with displaced=true when that was one of the suite's displaced
// snapshots, spec C8 retained by-hash — 404 not-in-snapshot, or 502
// fail-closed). Returns handled=false when the suite has not been
// adopted (no suite_freshness row, or current_snapshot_id IS NULL), in
// which case the caller falls through to the Phase 1 url_path lookup, and
// for an anchor serve of a tracked suite that is not registered with the
// flip barrier yet, which tryCacheHit registers and calls it again for.
//
// AIDEV-NOTE: every failure mode after a suite has been confirmed
// adopted (DB error on snapshot_member, etc.) must fail closed with a
// 502 — never drop into serveCacheMiss. The miss path does not
// validate metadata against snapshot_member, so any fall-through
// would let unverified upstream bytes masquerade as the adopted
// snapshot's content. SPEC2 §6.1 / §6.2: "the snapshot is the
// contract." A SuiteFreshness DB error is the one ambiguous case —
// we don't know whether the suite is adopted, so we fail closed too;
// the realistic failure mode is "DB is broken everywhere", and a 502
// across the board is the right operator signal. The one exception: a
// DB error in retained by-hash's displaced-snapshot lookup answers the
// pre-C8 404 (logged WARN, phase C design note 15) — the current
// snapshot lacks the member either way, and the miss path stays shut.
//
// The "blob missing" case is the one place we *can* recover safely:
// snapshot_member.declared_sha256 is itself a trust anchor, so a
// re-fetch validated against that hash is as safe as the original
// adoption fetch. SPEC2 §6.2 names this as the local-fault recovery
// path. serveSnapshotMemberMiss owns it.
func (h *Handler) trySnapshotHit(w http.ResponseWriter, r *http.Request, req *proxy.Request, start time.Time, sr *suiteReq) (served bool, status int, bytesWritten int64, handled, displaced bool) {
	suite, err := h.cache.GetSuiteFreshness(r.Context(),
		req.CanonicalScheme, req.CanonicalHost, req.SuitePath)
	switch {
	case errors.Is(err, cache.ErrNotFound):
		// Suite has never been seen — pre-Phase-2 regime. Falling through
		// to url_path is safe because no §6.1 contract has been
		// established for this (host, suite).
		sr.tracked = false
		return false, 0, 0, false, false
	case err != nil:
		h.logger.Warn("suite_freshness lookup failed",
			"err", err,
			"canonical_host", req.CanonicalHost,
			"suite_path", req.SuitePath,
		)
		return h.writeFailClosed(w, "suite lookup failed"), http.StatusBadGateway, 0, true, false
	}
	sr.tracked = true
	// Spec C8 (final review R4 #1): an anchor serve of a tracked suite with
	// no registration — the row appeared after ServeHTTP's anchorStart read
	// it absent — must not use the pointer read before it registers: hand
	// it back unhandled, and tryCacheHit registers it and re-dispatches.
	//
	// AIDEV-NOTE: every caller but tryCacheHit's first call registered the
	// serve before it calls (the late registrations re-dispatch only with a
	// token), so this returns unhandled once per request at most. Without
	// it, a suite created and adopted in that window served its snapshot
	// anchor unregistered, invisible to the next flip's barrier
	// (TestServeHTTP_HitOfASuiteTrackedAfterAnchorStartRegistersLate).
	if sr.tok == nil && h.barrierAnchor(req) {
		return false, 0, 0, false, false
	}
	if suite.CurrentSnapshotID == nil {
		// Suite known but never adopted — pre-Phase-2 regime.
		return false, 0, 0, false, false
	}
	snapshotID := *suite.CurrentSnapshotID
	noteAnchorServe(sr, suite, snapshotID)

	memberPath := suiteRelativePath(req.SuitePath, req.Path)
	mem, err := h.cache.GetSnapshotMember(r.Context(), snapshotID, memberPath)
	switch {
	case errors.Is(err, cache.ErrNotFound):
		if ok, st, n := h.tryInlineRelease(w, r, req, snapshotID, memberPath, start, sr.auth); ok {
			if st >= 200 && st < 300 || st == http.StatusNotModified {
				go h.touchAsync(req, true, servedSuite(sr, st))
				h.maybeFireFreshness(req, sr)
			}
			return true, st, n, true, false
		}
		// Spec C8 retained by-hash: a by-hash member the current snapshot
		// lacks may be one a displaced snapshot declared — a client that
		// fetched an earlier anchor asks for exactly those bytes.
		if ok, st, n := h.tryDisplacedByHash(w, r, req, snapshotID, memberPath); ok {
			go h.touchAsync(req, true, nil)
			h.maybeFireFreshness(req, sr)
			return true, st, n, true, true
		}
		// SPEC2 §6.1: snapshot is the contract. Path not in the snapshot
		// → 404. No Phase 1 fallback would be allowed to satisfy this
		// request, regardless of whether url_path has a row for it.
		//
		// SPEC6_8: if the missing path is an apt IndexTarget (a per-arch
		// Packages* / per-component Sources*), this 404 breaks the client's
		// `apt update` against the current snapshot — raise the dedicated,
		// cause-agnostic alert (the 2026-06-14 binary-all incident surfaced
		// ONLY through this kind of 404; we want a first-class signal, not a
		// request-log archaeology dig). by-hash / pdiff / optional members
		// are excluded — apt has fallbacks, so they are not on their own a
		// broken update.
		message := "not in snapshot"
		if isIndexTargetPath(req.SuitePath, memberPath) {
			arch := indexTargetArch(req.SuitePath, memberPath)
			attrs := []any{
				"canonical_host", req.CanonicalHost,
				"suite_path", req.SuitePath,
				"path", req.Path,
				"architecture", arch,
				"snapshot_id", snapshotID,
			}
			if h.adoptionEnabled && len(h.adoptionArchitectures) > 0 {
				if filteredArch, filtered := aptpath.FilteredArchitecture(req.SuitePath, memberPath); filtered && !slices.Contains(h.adoptionArchitectures, filteredArch) {
					hint := fmt.Sprintf("include %q in adoption.architectures, restart, and reconcile this suite", filteredArch)
					attrs = append(attrs, "reason", "arch_not_in_allowlist", "hint", hint)
					message += ": " + hint
				}
			}
			h.logger.Warn("snapshot_index_target_404", attrs...)
			serveSnapshotIndexTarget404Total.Inc(boundedArchLabel(arch))
		}
		http.Error(w, message, http.StatusNotFound)
		return true, http.StatusNotFound, 0, true, false
	case err != nil:
		h.logger.Warn("snapshot_member lookup failed",
			"err", err,
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
			"snapshot_id", snapshotID,
		)
		return h.writeFailClosed(w, "snapshot lookup failed"), http.StatusBadGateway, 0, true, false
	}

	served, status, bytesWritten = h.serveBlobWithHeaders(w, r, req, mem.BlobHash, snapshotMeta{
		snapshotID:    snapshotID,
		lastFetchedAt: nil, // snapshot rows don't carry per-blob last-fetched
	})
	if !served {
		// Pool blob is missing for a known snapshot member (operator
		// deletion, disk corruption removed by the integrity scanner).
		// SPEC2 §6.2 metadata recovery: hash-validated re-fetch against
		// snapshot_member.declared_sha256. Bytes whose sha256 disagrees
		// with the declaration are 502'd (upstream rolled forward; next
		// adoption flips us to the new InRelease).
		h.logger.Warn("snapshot_member_blob_missing",
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
			"snapshot_id", snapshotID,
			"blob_hash", mem.BlobHash,
		)
		served, status, bytesWritten = h.serveSnapshotMemberMiss(w, r, req, mem, snapshotID, start, sr.auth, sr.rule.ClientOnly())
		if suites := servedSuite(sr, status); served && suites != nil {
			go h.touchAsync(req, false, suites)
		}
		return served, status, bytesWritten, true, false
	}
	go h.touchAsync(req, true, servedSuite(sr, status))
	h.maybeFireFreshness(req, sr)
	return true, status, bytesWritten, true, false
}

// writeFailClosed writes a 502 + Retry-After: 30 response for an
// adopted-suite metadata request that cannot be served safely. Always
// returns true so the caller can fold it into the served-bool of
// trySnapshotHit's return tuple. SPEC2 §6.1 invariant: never drop into
// the unverified miss path on adopted suites.
func (h *Handler) writeFailClosed(w http.ResponseWriter, reason string) bool {
	w.Header().Set("Retry-After", "30")
	http.Error(w, reason, http.StatusBadGateway)
	return true
}

// tryURLPathHit is the Phase 1 / non-metadata url_path lookup. It also
// runs the SPEC2 §6.1 defense-in-depth package_hash check for .deb hits:
//
//   - 0 declared rows  → trust-upstream serve.
//   - 1 declared row matching url_path.blob_hash → serve.
//   - 1 declared row mismatching → evict url_path + decrement refcount,
//     log hit_path_hash_evicted, return false (caller falls through to
//     §6.2 miss path).
//   - 2+ distinct declared hashes → 502 + Retry-After 60, log
//     package_hash_conflict.
func (h *Handler) tryURLPathHit(w http.ResponseWriter, r *http.Request, req *proxy.Request, start time.Time, sr *suiteReq) (served bool, outcome string, status int, bytesWritten int64, validation packageValidation) {
	row, err := h.cache.LookupURL(r.Context(), req.CanonicalScheme, req.CanonicalHost, req.Path)
	switch {
	case errors.Is(err, cache.ErrNotFound):
		return false, "", 0, 0, packageValidation{}
	case err != nil:
		h.logger.Warn("cache lookup failed",
			"err", err,
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
		)
		return false, "", 0, 0, packageValidation{}
	}
	if row.BlobHash == nil || *row.BlobHash == "" {
		return false, "", 0, 0, packageValidation{}
	}

	var v packageValidation
	if !req.IsMetadata {
		if served, outcome, status, body, fellThrough, gotV := h.checkPackageHash(w, r, req, *row.BlobHash, start); fellThrough {
			return false, "", 0, 0, packageValidation{}
		} else if served {
			return true, outcome, status, body, gotV
		} else {
			v = gotV
		}
	}

	// A file that is neither apt metadata nor immutable, and metadata in a
	// client-only [[upstream_auth]] scope, is not served on the cache's word
	// alone: the miss path asks upstream with this copy's validators (and,
	// in the scope, the client's header) and serves it after a 304
	// (revalidate_file.go).
	//
	// AIDEV-NOTE: such a metadata hit returns here, before the legacy
	// onboarding below, and a 304 on the miss path creates no suite row
	// (runFetch stores, and so creates rows, only on a 200). In a
	// client-only scope a suite whose anchor was cached before suite rows
	// existed is therefore onboarded only when its anchor next changes.
	// Rare (a pre-phase-C cache with a rule added later); accepted in Task 6.
	if c := h.copyToCheck(req, row, v.Validated, sr); c != nil {
		sr.cached = c
		return false, "", 0, 0, packageValidation{}
	}

	// Spec C3 legacy onboarding: a cached anchor (or flat index) of a suite
	// without a row creates the row before its body is served, and the
	// serve registers with the flip barrier right after.
	if req.IsMetadata {
		if t := h.onboard(r, req, sr, *row.BlobHash); t != nil {
			if clientLeft(w, r) {
				return true, "client_canceled", http.StatusServiceUnavailable, 0, packageValidation{}
			}
			// A late registration serves what is current now: a flip may
			// have committed a snapshot (design note 9).
			//
			// AIDEV-NOTE: always re-dispatch, never only when t.Held() > 0
			// (final fix wave FW-4 (c)). Held() is the wait measured by the
			// clock: a hold released at the reading the request joined it
			// (a coarse clocksource; one instant in a synctest bubble)
			// reads 0, and a flip that committed just before the
			// registration held nothing at all — either way the request
			// served the bytes it read before the commit, a C8 straddle
			// (TestServeHTTP_LateRegistrationAfterACommitServesTheNewSnapshot).
			// Cost: one snapshot-pointer read per onboarding serve.
			if served, status, body, handled, displaced := h.trySnapshotHit(w, r, req, start, sr); handled {
				return served, "", status, body, packageValidation{SnapshotDisplaced: displaced}
			}
		}
	}

	served, status, bytesWritten = h.serveBlobWithHeaders(w, r, req, *row.BlobHash, snapshotMeta{
		lastFetchedAt: row.LastFetchedAt,
		lastModified:  urlLastModified(row),
	})
	if !served {
		return false, "", 0, 0, packageValidation{}
	}
	go h.touchAsync(req, true, append(servedSuite(sr, status), vouchedSuites(req, v, status)...))
	// T1 only for a tracked suite (ruling PD-11, design review M18:
	// onboarding above tracks it first); an untracked suite's check would
	// only read its absent row and skip (I-4). The other T1 sites serve
	// snapshot or known-suite content.
	if sr.tracked {
		h.maybeFireFreshness(req, sr)
	}
	return true, "", status, bytesWritten, v
}

// byHashSuffixRegex matches the trailing "/by-hash/SHA256/<64hex>" of a
// request path. apt's Acquire-By-Hash mode appends this suffix under each
// component directory; the trailing 64-char hex segment IS the SHA256 of
// the file. Compiled once at package init.
//
// AIDEV-NOTE: SPEC2 §0 #4 by-hash content-addressed serve — pool's
// content addressing makes this safe without a snapshot_member row, but
// ONLY for non-adopted suites; adopted suites must keep going through
// trySnapshotHit per SPEC2 §6.1. Since phase D only known suites (with a
// suite_freshness row) get it (I-4, spec C3).
var byHashSuffixRegex = regexp.MustCompile(`/by-hash/SHA256/([0-9a-f]{64})$`)

// tryByHashContentAddressed is the SPEC2 §0 #4 last-resort fast path: a
// metadata request of the form .../by-hash/SHA256/<hex> served from
// pool/<hex> when the blob exists, even with no url_path or
// snapshot_member row. The URL is content-addressed by definition — its
// hash IS the file's SHA256 — so a pool blob whose filename matches is,
// by content addressing, the bytes any honest upstream would deliver.
//
// Caller contract: only invoke for metadata requests AND only after
// trySnapshotHit returned handled=false (i.e. the suite is *not*
// Phase-2-adopted) AND tryURLPathHit returned served=false. The §6.1
// "snapshot is the contract" invariant must not be bypassed; gating on
// non-adoption upholds it.
//
// Five security gates apply *before* a serve (deferred minor D-33; the fifth
// since [[upstream_auth]]):
//
//  1. SuitePath != "" — by-hash URLs are only meaningful under
//     /dists/<suite>/. A request without a suite path is not a legitimate
//     apt by-hash request; reject without consulting the pool.
//  2. A known suite (sr.tracked: the suite has a row, I-4, spec C3) — a
//     minted suite name falls through to the miss path.
//  3. HostAllowed — ServeHTTP delays the §6.6 allowlist check until after
//     tryCacheHit (lines 213/225). For Phase 1/2 hits that's safe because
//     url_path rows are host-scoped — only previously-allowed hosts have
//     them. The pool is *not* host-scoped, so the fallback explicitly
//     re-runs the allowlist check; otherwise a client could request a
//     known SHA256 under a disallowed host and bypass §6.6.
//  4. Same-host provenance (HostHasBlob) — the blob must have been
//     fetched under this host before. Without this, a caller who learns
//     a SHA256 from one cached host could request it under any other
//     allowlisted host and receive content that host has never vouched
//     for. The dedup benefit is preserved (same-host cross-suite by-hash
//     paths still hit), only cross-host promiscuous serving is denied.
//  5. On a host with a [[upstream_auth]] client_auth rule, only a request
//     in a client_auth scope (checked by checkClient for this URL) — see
//     the gate's AIDEV-NOTE.
//
// On success, materializes a url_path row pointing at the existing pool
// blob so subsequent requests skip the regex+stat dance and reuse the
// faster tryURLPathHit path. Failure to insert the row is non-fatal —
// the response was already served; the next request will repeat the
// fallback.
func (h *Handler) tryByHashContentAddressed(w http.ResponseWriter, r *http.Request, req *proxy.Request, sr *suiteReq) (served bool, status int, bytesWritten int64) {
	if req.SuitePath == "" {
		return false, 0, 0
	}
	// I-4, handler side (spec C3): only a known suite (one with a row) is
	// served from the pool by hash; a minted suite name falls through to
	// the miss path and creates nothing here.
	if !sr.tracked {
		return false, 0, 0
	}
	// Gate 5 ([[upstream_auth]]): on a host with a client_auth rule only a
	// request in such a rule's scope — one the client check just let
	// through for this very URL — gets the pool fallback.
	//
	// AIDEV-NOTE: security-relevant. HostHasBlob is host-wide, not
	// scope-wide: without this gate a by-hash URL under an unchecked suite
	// (/public/…/by-hash/SHA256/<hash of a /private/ index>) would be served
	// a checked scope's file without any check
	// (TestClientAuth_ByHashOutsideScope). Such a request goes to the miss
	// path and gets upstream's own answer for its URL.
	if h.upstreamAuth.HostHasClientAuth(req.CanonicalScheme, req.CanonicalHost) && (sr.rule == nil || !sr.rule.ClientAuth) {
		return false, 0, 0
	}
	if !h.fetch.HostAllowed(req.CanonicalHost) {
		// Let ServeHTTP's existing post-tryCacheHit allowlist branch
		// emit the 403 + log line (line 224). Returning false here
		// keeps the rejection on its single canonical code path.
		return false, 0, 0
	}
	m := byHashSuffixRegex.FindStringSubmatch(req.Path)
	if m == nil {
		return false, 0, 0
	}
	hash := m[1]
	exists, err := h.cache.BlobExists(hash)
	if err != nil || !exists {
		return false, 0, 0
	}
	// Same-host provenance: the blob must already be associated with
	// this host via some prior fetch. Defense-in-depth against the
	// cross-host SHA256-probe attack. A DB error fails closed (no
	// serve) because we can't establish provenance.
	hasIt, err := h.cache.HostHasBlob(r.Context(), req.CanonicalScheme, req.CanonicalHost, hash)
	if err != nil {
		h.logger.Debug("by-hash provenance lookup failed",
			"err", err,
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
		)
		return false, 0, 0
	}
	if !hasIt {
		return false, 0, 0
	}
	served, status, bytesWritten = h.serveBlobWithHeaders(w, r, req, hash, snapshotMeta{
		// snapshotID = 0 suppresses X-Cache-Snapshot — accurate signaling
		// that this came from content-addressed dedup, not a snapshot.
	})
	if !served {
		return false, 0, 0
	}
	// Best-effort: persist a url_path row so the next request hits
	// tryURLPathHit instead of repeating the regex match. Use a fresh
	// short-deadline ctx — the response is already on the wire and the
	// client doesn't care if this write slips.
	go h.recordByHashURLPath(req, hash)
	h.maybeFireFreshness(req, sr)
	return true, status, bytesWritten
}

// byHashMemberRE matches a suite-relative by-hash member path, SHA256 or
// SHA512, capturing the hex when the algorithm is SHA256.
//
// AIDEV-NOTE: the leading (?:^|/) is load-bearing, not defensive: the ^
// alternative matches aliases directly under the suite root — the dists
// root's Contents-* aliases today, every flat suite's indexes from phase
// G (TestServeHTTP_RetainedByHashServesASuiteRootAlias).
var byHashMemberRE = regexp.MustCompile(`(?:^|/)by-hash/(?:SHA256/([0-9a-f]{64})|SHA512/[0-9a-f]{128})$`)

// tryDisplacedByHash is spec C8's retained by-hash: a by-hash member the
// current snapshot lacks is served from one of the suite's displaced,
// non-retired snapshots — the newest of the newest keep_displaced+1 that
// holds it — with that snapshot's X-Cache-Snapshot. A SHA256 alias is
// served only when its blob is the hash the URL names; a SHA512 alias
// relies on the snapshot_member binding verified at adoption. There is no
// recovery fetch: a displaced member whose blob is gone stays a 404.
// keep_displaced = 0 disables it.
//
// AIDEV-NOTE: the one place a non-current snapshot serves. It is limited
// to content-addressed paths (a client holding an earlier anchor asks for
// exactly those bytes) and to the snapshots GC still keeps. A lookup
// failure answers the pre-C8 404 (logged), never the unverified miss path.
func (h *Handler) tryDisplacedByHash(w http.ResponseWriter, r *http.Request, req *proxy.Request, currentID int64, memberPath string) (served bool, status int, bytesWritten int64) {
	if h.keepDisplaced <= 0 {
		return false, 0, 0
	}
	m := byHashMemberRE.FindStringSubmatch(memberPath)
	if m == nil {
		return false, 0, 0
	}
	rows, err := h.cache.DisplacedSnapshotMembers(r.Context(), req.CanonicalScheme, req.CanonicalHost,
		req.SuitePath, memberPath, currentID, h.keepDisplaced+1)
	if err != nil {
		h.logger.Warn("displaced_snapshot_lookup_failed",
			"err", err,
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
		)
		return false, 0, 0
	}
	for _, row := range rows {
		if m[1] != "" && row.BlobHash != m[1] {
			continue // a SHA256 alias must be the bytes its URL names
		}
		if served, status, bytesWritten = h.serveBlobWithHeaders(w, r, req, row.BlobHash, snapshotMeta{snapshotID: row.SnapshotID}); served {
			serveByHashDisplacedTotal.Inc(req.CanonicalHost)
			return true, status, bytesWritten
		}
		// Deferred minor C-25: no recovery fetch for a displaced member,
		// but its missing blob is logged like a current member's.
		h.logger.Warn("snapshot_member_blob_missing",
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
			"snapshot_id", row.SnapshotID,
			"blob_hash", row.BlobHash,
			"snapshot_displaced", true,
		)
	}
	return false, 0, 0
}

// recordByHashURLPath inserts the url_path row for a successful by-hash
// content-addressed serve. Best-effort: a write failure here just means
// the next request repeats the fallback path. Mirrors the row shape
// runFetch produces for the analogous miss-path success.
func (h *Handler) recordByHashURLPath(req *proxy.Request, hash string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	now := wallclock.Unix()
	row := cache.URLPath{
		CanonicalScheme: req.CanonicalScheme,
		CanonicalHost:   req.CanonicalHost,
		Path:            req.Path,
		BlobHash:        &hash,
		UpstreamURL:     req.UpstreamURL,
		IsMetadata:      req.IsMetadata,
		LastRequestedAt: &now,
		RequestCount:    1,
		LastFetchedAt:   &now,
	}
	if err := h.cache.PutURLPath(ctx, row); err != nil {
		h.logger.Debug("by-hash url_path insert failed",
			"err", err,
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
			"blob_hash", hash,
		)
	}
}

// logUnvouchedRefused logs the miss path's strict-mode refusal.
func (h *Handler) logUnvouchedRefused(req *proxy.Request, count int) {
	h.logger.Info("unvouched_deb_refused",
		"canonical_host", req.CanonicalHost,
		"path", req.Path,
		"current_snapshot_count", count,
	)
}

// checkPackageHash runs the SPEC2 §6.1 defense-in-depth on a .deb hit.
//
// Returns served=true when the function wrote a 502 (conflict or strict-
// mode refusal) directly. The outcome string is set to a non-empty
// per-request label whenever the response is *not* a normal "hit" —
// SPEC3 §10.1 requires the strict-mode hit path to log
// outcome=unvouched_deb_refused, mirroring the miss-path
// ErrUnvouchedDebRefused branch. Returns fellThrough=true when the row
// was evicted and the caller should drop to the miss path. Returns all
// zero/empty when the hash check passed (or no rows exist) and the
// caller should serve normally.
//
// SPEC6_5 §2.3: when the hit was validated against a package_hash row
// (case len(distinct)==1 && distinct[0]==blobHash), validation captures
// the matching row's Package name so logRequest can surface
// validated_hash=true + package_name=<name>. The mismatch + conflict
// branches also increment acu_serve_hash_validated_total{outcome=mismatch}.
func (h *Handler) checkPackageHash(w http.ResponseWriter, r *http.Request, req *proxy.Request, blobHash string, start time.Time) (served bool, outcome string, status int, bytesWritten int64, fellThrough bool, validation packageValidation) {
	return h.checkPackageHashWait(w, r, req, blobHash, start, true)
}

// checkPackageHashWait is checkPackageHash; mayWait lets a strict-mode
// refusal first wait for the host's signed adoptions in flight and run
// the lookup once more (spec C10: at most 15 s and at most 25 s since the
// request started at start, at most 64 waiters per host, beyond which the
// refusal is immediate) — with none in flight, read the declared hashes
// once more at once (recheckRefusal, final review R1 #2). A request whose
// context ended during the wait is answered 503 with outcome
// client_canceled (design note 31).
func (h *Handler) checkPackageHashWait(w http.ResponseWriter, r *http.Request, req *proxy.Request, blobHash string, start time.Time, mayWait bool) (served bool, outcome string, status int, bytesWritten int64, fellThrough bool, validation packageValidation) {
	rows, err := h.cache.DeclaredHashesForPath(r.Context(),
		req.CanonicalScheme, req.CanonicalHost, req.Path)
	if err != nil {
		// AIDEV-NOTE: a lookup that failed because the request's context
		// ended is no database fault: answer client_canceled (503), never
		// the .deb (final fix wave FW-5 (a), final spec review M1). For a
		// MITM client the tunnel manager's Drain cancels the inner
		// request's context while the tunnel's writer stays live, so the
		// fail-open below delivered an unvouched .deb at shutdown — the
		// class the Task 9 fix closed only after the strict wait.
		if clientLeft(w, r) {
			return true, "client_canceled", http.StatusServiceUnavailable, 0, false, packageValidation{}
		}
		h.logger.Warn("package_hash lookup failed",
			"err", err,
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
		)
		// Fall through to a normal serve — the on-disk url_path row is
		// our best Phase-1-grade answer. A hard fail-closed here would
		// turn a transient SQLite hiccup into a global .deb 502 storm
		// (documented in configuration.md: strict mode fails open on a
		// database error).
		return false, "", 0, 0, false, packageValidation{}
	}
	distinct := distinctDeclared(rows)
	switch len(distinct) {
	case 0:
		// No snapshot covers this .deb (Phase 1 trust-upstream regime,
		// or this .deb's Packages member did not list it). SPEC3 §6.1
		// strict-mode predicate fires here: refuse the row outright
		// when every current snapshot on the host has full coverage.
		// Predicate is .deb-only — udebs, source tarballs, and other
		// non-.deb non-metadata fetches are not in package_hash by
		// design and must fall through.
		if !isDebPath(req.Path) {
			return false, "", 0, 0, false, packageValidation{}
		}
		if h.strictLookupHook != nil {
			h.strictLookupHook()
		}
		switch sm, snapID, count := h.classifyStrictMode(r.Context(),
			req.CanonicalScheme, req.CanonicalHost); sm {
		case strictCanceled:
			// The coverage lookup failed on the request's ended context:
			// client_canceled, never the .deb (FW-5 (a)).
			clientLeft(w, r)
			return true, "client_canceled", http.StatusServiceUnavailable, 0, false, packageValidation{}
		case strictRefuse:
			if mayWait && h.adoptions != nil {
				if !h.adoptions.AdoptionsInFlight(req.CanonicalHost) {
					// Final review R1 #2: nothing to wait for (E-59), but
					// an adoption may have committed the rows that vouch
					// for this .deb and ended since the lookup above: look
					// once more, at once, before refusing.
					return h.recheckRefusal(w, r, req, blobHash, count)
				}
				waited := h.adoptions.WaitHostAdoptions(r.Context(), req.CanonicalHost, start)
				// A client that left during the wait gets no retry, as on
				// the miss path (design note 31): 503, client_canceled.
				//
				// AIDEV-NOTE: check the context before any re-run. The
				// re-run lookup with a dead context fails, and a lookup
				// error fails open — the unvouched .deb was served, and a
				// MITM tunnel's writer (alive while Drain cancels the inner
				// request's context) delivered it (review fix round 1,
				// Task 9). Whatever the wait reports.
				if clientLeft(w, r) {
					return true, "client_canceled", http.StatusServiceUnavailable, 0, false, packageValidation{}
				}
				// AIDEV-NOTE: the re-run after the wait decides afresh,
				// both reads included, so a database fault in it fails
				// open, as on a first lookup (phase E as built). The
				// re-check with nothing in flight (recheckRefusal) does
				// not: there a fault keeps the refusal (final review R1
				// re-review #1, which left this re-run as it is).
				if waited {
					return h.checkPackageHashWait(w, r, req, blobHash, start, false)
				}
			}
			st, body := h.refuseUnvouchedDeb(w, req.CanonicalHost, req.Path, count)
			return true, "unvouched_deb_refused", st, body, false, packageValidation{}
		case strictPassthrough:
			h.logUnvouchedPassthrough(req.CanonicalHost, req.Path, snapID)
			fallthrough
		default:
			return false, "", 0, 0, false, packageValidation{}
		}
	default:
		return h.checkDeclared(w, req, blobHash, rows)
	}
}

// checkDeclared is checkPackageHash's answer for a .deb hit whose path
// current snapshots declare (rows holds at least one declaration): the
// hit served validated, the row evicted for the miss path on a mismatch,
// or a 502 on a conflict.
func (h *Handler) checkDeclared(w http.ResponseWriter, req *proxy.Request, blobHash string, rows []cache.DeclaredHash) (served bool, outcome string, status int, bytesWritten int64, fellThrough bool, validation packageValidation) {
	distinct := distinctDeclared(rows)
	if len(distinct) == 1 {
		if distinct[0] == blobHash {
			// SPEC6_5 §10.3: serve-time validation match. Capture the
			// matching row's package_name (Phase 3 v3) for the §2.3
			// per-request log line.
			serveHashValidatedTotal.Inc(classifyPath(req.Path), "match")
			return false, "", 0, 0, false, packageValidation{
				Validated:   true,
				PackageName: firstPackageName(rows, distinct[0]),
				Suites:      vouchingSuites(rows, distinct[0]),
			}
		}
		// One row mismatches: stale Phase 1 row covered by a Phase 2
		// snapshot has diverged. Evict + drop into miss path.
		serveHashValidatedTotal.Inc(classifyPath(req.Path), "mismatch")
		evictCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if eerr := h.cache.EvictURLPath(evictCtx,
			req.CanonicalScheme, req.CanonicalHost, req.Path); eerr != nil {
			h.logger.Warn("evict url_path failed",
				"err", eerr,
				"canonical_host", req.CanonicalHost,
				"path", req.Path,
			)
		}
		h.logger.Info("hit_path_hash_evicted",
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
			"row_blob_hash", blobHash,
			"declared_sha256", distinct[0],
			"snapshot_id", rows[0].SnapshotID,
		)
		return false, "", 0, 0, true, packageValidation{}
	}
	// Two or more distinct hashes: snapshots disagree. SPEC2 §6.1
	// step 6 / §6.2 share fail-closed behavior — 502 + Retry-After
	// 60 + log package_hash_conflict. Serving an arbitrary one of
	// the conflicting hashes is worse than refusing.
	serveHashValidatedTotal.Inc(classifyPath(req.Path), "mismatch")
	w.Header().Set("Retry-After", "60")
	http.Error(w, "package hash conflict", http.StatusBadGateway)
	h.logger.Error("package_hash_conflict",
		"canonical_host", req.CanonicalHost,
		"path", req.Path,
		"row_blob_hash", blobHash,
		"declared", declaredAttrs(rows),
	)
	return true, "package_hash_conflict", http.StatusBadGateway, 0, false, packageValidation{}
}

// recheckRefusal is the hit path's second look before a strict-mode
// refusal with no signed adoption in flight on the host (final review
// R1 #2): one more package_hash read, at once. Rows it finds are checked as
// on any hit (checkDeclared): an adoption committed them and ended since
// the first read. Anything else keeps the refusal already decided — count
// is its current_snapshot_count — and the host's coverage is not read
// again. A request whose context ended is answered client_canceled.
//
// AIDEV-NOTE: this relies on an adoption's in-flight count ending after its
// commit (freshness inflight.go), so a count that reads zero comes after
// any commit it covered. A read fault here keeps the refusal, logged WARN:
// re-running the whole check (as R1 #2's fix first did) failed open on a
// fault of either read and served the .deb the first look had refused
// (final review R1 re-review #1). One more read per such refusal.
func (h *Handler) recheckRefusal(w http.ResponseWriter, r *http.Request, req *proxy.Request, blobHash string, count int) (served bool, outcome string, status int, bytesWritten int64, fellThrough bool, validation packageValidation) {
	rows, err := h.cache.DeclaredHashesForPath(r.Context(),
		req.CanonicalScheme, req.CanonicalHost, req.Path)
	switch {
	case err != nil && clientLeft(w, r):
		return true, "client_canceled", http.StatusServiceUnavailable, 0, false, packageValidation{}
	case err != nil:
		h.logger.Warn("package_hash lookup failed",
			"err", err,
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
		)
	case len(rows) > 0:
		return h.checkDeclared(w, req, blobHash, rows)
	}
	st, body := h.refuseUnvouchedDeb(w, req.CanonicalHost, req.Path, count)
	return true, "unvouched_deb_refused", st, body, false, packageValidation{}
}

// firstPackageName returns the PackageName of the first DeclaredHash
// row whose declared SHA256 equals match. Used by the SPEC6_5 §2.3
// log-field plumbing: at the validation match site we know the hash,
// and want the row that vouched for it. The row order from
// DeclaredHashesForPath is undefined; if multiple snapshots agree on
// the same hash AND disagree on package_name (rare but possible in
// renamed-package edge cases), we pick the first match — operators can
// follow up via the package_hash table directly. Returns "" when no
// row matches (defensive — should not occur given the caller checks
// distinct[0]==blobHash before calling us).
func firstPackageName(rows []cache.DeclaredHash, match string) string {
	for _, r := range rows {
		if r.DeclaredSHA256 == match {
			return r.PackageName
		}
	}
	return ""
}

// snapshotMeta carries response metadata. A nil lastModified reads the
// URL-and-hash-specific record; a non-nil value comes from the served URL row.
type snapshotMeta struct {
	snapshotID    int64
	lastFetchedAt *int64
	lastModified  *string
}

// serveBlobWithHeaders opens pool/<blobHash>, sets the SPEC2 §3 headers,
// and streams the file via http.ServeContent. Returns served=false on
// any prerequisite failure (blob missing on disk, open or stat error)
// so the caller can drop into the miss path.
func (h *Handler) serveBlobWithHeaders(w http.ResponseWriter, r *http.Request, req *proxy.Request, blobHash string, meta snapshotMeta) (served bool, status int, bytesWritten int64) {
	exists, err := h.cache.BlobExists(blobHash)
	if err != nil || !exists {
		if err != nil {
			h.logger.Warn("blob existence check failed",
				"err", err,
				"hash", blobHash,
			)
		}
		return false, 0, 0
	}
	path := h.cache.BlobPath(blobHash)
	f, err := os.Open(path)
	if err != nil {
		h.logger.Warn("blob open failed", "err", err, "hash", blobHash)
		return false, 0, 0
	}
	defer func() { _ = f.Close() }()
	_, err = f.Stat()
	if err != nil {
		h.logger.Warn("blob stat failed", "err", err, "hash", blobHash)
		return false, 0, 0
	}

	w.Header().Set(hdrXCache, cacheHit)
	if meta.snapshotID > 0 {
		w.Header().Set(hdrXCacheSnapshot, strconv.FormatInt(meta.snapshotID, 10))
	}
	if meta.lastFetchedAt != nil {
		age := wallclock.Unix() - *meta.lastFetchedAt
		if age < 0 {
			age = 0
		}
		w.Header().Set(hdrXCacheAge, strconv.FormatInt(age, 10))
	}

	cw := &countingWriter{ResponseWriter: w}
	h.serveContent(cw, r, req, blobHash, meta.lastModified, f)
	return true, cw.statusCode(), cw.bytes
}

// suiteRelativePath strips a suitePath prefix from a request path,
// returning the suite-relative form snapshot_member.path uses
// (e.g. "/ubuntu/dists/noble" + "/ubuntu/dists/noble/InRelease" →
// "InRelease"). Defensive against the no-trailing-slash case where the
// request matches the suite path itself; that path is not metadata
// anyway and would not reach this function via tryCacheHit's gate.
func suiteRelativePath(suitePath, fullPath string) string {
	prefix := suitePath + "/"
	if strings.HasPrefix(fullPath, prefix) {
		return strings.TrimPrefix(fullPath, prefix)
	}
	// Path doesn't share the suite prefix — return as-is so the caller
	// sees a well-defined "not in snapshot" miss rather than a partial
	// match.
	return fullPath
}

// distinctDeclared collapses a DeclaredHash slice down to its unique
// declared_sha256 values, in stable insertion order. Used by the §6.1
// step 4/5/6 dispatch — the *count* of unique hashes is what drives the
// outcome, regardless of how many snapshots independently agreed on a
// hash.
func distinctDeclared(rows []cache.DeclaredHash) []string {
	if len(rows) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(rows))
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		if _, dup := seen[r.DeclaredSHA256]; dup {
			continue
		}
		seen[r.DeclaredSHA256] = struct{}{}
		out = append(out, r.DeclaredSHA256)
	}
	return out
}

// declaredAttrs renders a DeclaredHash slice as a structured
// log-attribute value for the package_hash_conflict log line. The
// repeated (declared_sha256, snapshot_id, suite_path) tuples let an
// operator trace which specific snapshots — and suites: a flat suite and
// its ./ twin, two channels a fallback ties — disagreed (ruling PG-33).
func declaredAttrs(rows []cache.DeclaredHash) []map[string]any {
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		out = append(out, map[string]any{
			"declared_sha256": r.DeclaredSHA256,
			"snapshot_id":     r.SnapshotID,
			"suite_path":      r.SuitePath,
		})
	}
	return out
}

// maybeFireFreshness fires the SPEC §7.1 T1 trigger after a metadata
// cache hit. Runs the check off the request goroutine — it has its own
// in-memory TryLock + cooldown gate, so spawning unconditionally is
// safe, but the request has already been served and there is no value
// in blocking the response goroutine on a slow upstream conditional GET.
//
// The goroutine registers with activeWG so Handler.Close drains it on
// shutdown; lifecycleCtx is what the goroutine carries, so cancel
// propagates through fetch.Conditional.
//
// A request whose check already ran before its response (request-time
// revalidation, sr.revalidated) fires none: it would only be turned away
// by the cooldown, or ask upstream a second time where there is none.
func (h *Handler) maybeFireFreshness(req *proxy.Request, sr *suiteReq) {
	if h.freshness == nil || !req.IsMetadata || req.SuitePath == "" {
		return
	}
	if sr != nil && sr.revalidated {
		return
	}
	// Increment must happen here (synchronously, before the goroutine
	// is spawned) so Handler.Close — which is contracted to run after
	// Server.Shutdown stops new ServeHTTP — never observes a counter
	// of zero while a freshness check is still in flight.
	h.activeWG.Add(1)
	go func() {
		defer h.activeWG.Done()
		// AIDEV-NOTE: I-1. A panic in the T1 check must not kill the
		// daemon. This recover runs before Done, so Close still drains.
		defer func() {
			if r := recover(); r != nil {
				// The same suite fields as internal/freshness's logPanic,
				// which logs every other freshness_check_panicked line.
				h.logGoroutinePanic("freshness_check_panicked", &t1PanicStackLogged, r,
					"where", "t1", "canonical_scheme", req.CanonicalScheme, "canonical_host", req.CanonicalHost,
					"suite_path", req.SuitePath)
			}
		}()
		h.freshness.Check(h.lifecycleCtx, req.CanonicalScheme, req.CanonicalHost, req.SuitePath)
	}()
}

// t1PanicStackLogged limits the T1 panic stack to one per process (spec C5).
var t1PanicStackLogged atomic.Bool

// logGoroutinePanic logs a recovered panic of a handler goroutine as
// event, with the stack the first time stackOnce is claimed in this
// process (one flag per where: the T1 check, the cap-rejection sweep, the
// touch goroutine).
func (h *Handler) logGoroutinePanic(event string, stackOnce *atomic.Bool, v any, attrs ...any) {
	attrs = append(attrs, "panic", fmt.Sprint(v))
	if stackOnce.CompareAndSwap(false, true) {
		attrs = append(attrs, "stack", string(debug.Stack()))
	}
	h.logger.Error(event, attrs...)
}

// flipHeldKey carries, in a request's context, how long it waited in a
// spec C8 flip hold (a time.Duration); heldContext sets it, the request
// line logs it as flip_held_ms.
type flipHeldKey struct{}

// heldContext records a flip-barrier registration's wait in a hold in r's
// context, for the request line's flip_held_ms (no wait, or a nil token:
// r unchanged).
func heldContext(r *http.Request, t *flipgate.Token) *http.Request {
	if held := t.Held(); held > 0 {
		return r.WithContext(context.WithValue(r.Context(), flipHeldKey{}, held))
	}
	return r
}

// clientLeft answers a request whose context ended — its client left
// while it waited in a flip hold, or during anchorStart's registration
// read; the gate did not register it — as a client abort (503) and
// reports it; the caller logs client_canceled.
// Serving it would only fail its snapshot read: a WARN and a 502 "hit"
// line (design review M1, for the entry and the late registrations).
func clientLeft(w http.ResponseWriter, r *http.Request) bool {
	if r.Context().Err() == nil {
		return false
	}
	w.Header().Set("Retry-After", "5")
	http.Error(w, "service unavailable", http.StatusServiceUnavailable)
	return true
}

// anchorStart is spec C8's handler side. For <suite>/InRelease and
// <suite>/Release of a suite with a suite_freshness row it registers the
// serve with the flip barrier and returns its token; while a flip of the
// suite holds anchors it first waits — at most flipgate.HoldMax, and no
// longer than the request or the handler lives. It returns nil otherwise:
// Release.gpg is never held, and untracked suites create no gate state.
//
// AIDEV-NOTE: the registration must precede every read of the snapshot
// pointer (trySnapshotHit re-reads it), or a flip could commit between the
// read and the registration and hand the client the old anchor after the
// flip. The row check before it — which is what decides whether a suite is
// tracked — therefore costs one indexed EXISTS read (HasSuiteRow; deferred
// minor C-21) per <suite>/InRelease and <suite>/Release request, tracked or
// not, while the barrier is on (none when it is off; existsReads counts
// them). A failed read registers anyway (deferred minor C-22): an
// unneeded registration only delays a flip by this serve, a missed one
// could hand the client the old anchor after the flip. The wait's end on
// h.lifecycleCtx is defence in depth: the daemon closes the gate at the
// shutdown signal (design note 18), so no hold is left when the handler
// closes. A request whose own context ends while it waits, or during the
// read (final review R4 #3), comes back unregistered — a token whose Done
// does nothing — and its caller answers it as a client abort. An HTTPS
// request through the MITM pipeline keeps its inner context when its
// client disconnects (internal/proxy/connect.go), so such a waiter stays
// until the hold ends (at most HoldMax) and counts against the waiter cap
// meanwhile (design note 3).
func (h *Handler) anchorStart(r *http.Request, req *proxy.Request) *flipgate.Token {
	if !h.barrierAnchor(req) {
		return nil
	}
	h.existsReads.Add(1)
	exists, err := h.suiteExists(r.Context(), suiteKeyOf(req))
	switch {
	case err == nil && !exists:
		return nil // an untracked suite creates no gate state
	case err != nil && r.Context().Err() != nil:
		// The client left during the read: an unregistered token, as
		// AnchorStart returns for one that leaves while it waits, so the
		// caller answers it as a client abort (final review R4 #3).
		return &flipgate.Token{}
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(h.lifecycleCtx, cancel)
	defer stop()
	return h.flipGate.AnchorStart(ctx, flipgate.Key(req.CanonicalScheme, req.CanonicalHost, req.SuitePath))
}

// barrierAnchor reports whether req is an anchor serve spec C8's barrier
// registers: <suite>/InRelease or <suite>/Release while the barrier is on
// (Release.gpg is never held).
func (h *Handler) barrierAnchor(req *proxy.Request) bool {
	if !h.flipGate.Enabled() || !req.IsMetadata || req.SuitePath == "" {
		return false
	}
	return req.Path == req.SuitePath+inReleaseSuffix || req.Path == req.SuitePath+releaseSuffix
}

// suiteExists is anchorStart's registration read: one indexed EXISTS
// (suiteExistsForTest replaces it in tests).
func (h *Handler) suiteExists(ctx context.Context, key cache.SuiteKey) (bool, error) {
	if h.suiteExistsForTest != nil {
		return h.suiteExistsForTest(key)
	}
	return h.cache.HasSuiteRow(ctx, key)
}

// refusedShare reports a result this request must not take as its own: it
// waited on another request's download (shared) in a client-only
// [[upstream_auth]] scope, and upstream refused that download (401, 403),
// which carried the other client's header.
//
// AIDEV-NOTE: nothing else is retried. Any other failure (404, 5xx, a
// transport error) does not depend on whose header was sent, and outside a
// client-only scope every download carries the same credentials (the
// cache's, or none), so its refusal is the same for every client.
func refusedShare(clientOnly, shared bool, res sfResult) bool {
	if !clientOnly || !shared {
		return false
	}
	var se *fetch.StatusError
	return errors.As(res.err, &se) && (se.Code == http.StatusUnauthorized || se.Code == http.StatusForbidden)
}

// logRefusedShareRetry logs that a request downloads again after
// refusedShare. Never a header: the line names the URL and the status.
func (h *Handler) logRefusedShareRetry(req *proxy.Request, res sfResult) {
	h.logger.Info("upstream_auth_refused_share_retry",
		"canonical_host", req.CanonicalHost,
		"path", req.Path,
		"upstream_status", res.status,
	)
}

// serveCacheMiss runs the singleflight fetch and serves the cached file
// (or an error response) afterward.
func (h *Handler) serveCacheMiss(w http.ResponseWriter, r *http.Request, req *proxy.Request, start time.Time, sr *suiteReq) {
	key := req.CanonicalScheme + "|" + req.CanonicalHost + "|" + req.Path

	file, trackedAtStart, cached := sr.file, sr.tracked, sr.cached
	// AIDEV-NOTE: security-relevant. auth is this request's client header in
	// a client-only [[upstream_auth]] scope ("" otherwise). It goes only into
	// this download's fetch.Target.Authorization: never into the
	// singleflight key, a log line or an error. Only the leader's fetchOnce
	// runs, so the leader's header is the one sent; every waiter passed its
	// own check first, and gets the leader's result — except upstream's
	// refusal of the leader's header, which is the leader's alone (below).
	// With auth "" the fetch client's Authorizer adds the cache's own
	// credentials when the URL is in a rule with credentials_file.
	auth := sr.auth
	fetchOnce := func() sfResult {
		// Use the handler's lifecycle ctx, not the request ctx. Two
		// goals: (1) a leader who disconnects must not kill the fetch
		// for waiters that are still connected, and (2) on graceful
		// shutdown (SPEC §9.5 step 3) the lifecycle ctx is cancelled,
		// which lets fetch return promptly instead of riding out
		// fetch.TotalTimeout. Without this, a hung upstream would
		// keep the cache from closing for several minutes after the
		// drain budget elapses.
		return h.runFetch(h.lifecycleCtx, req, file, trackedAtStart, cached, auth)
	}
	res, shared, waiters, call := h.sf.DoAfter(key, nil, fetchOnce)
	// AIDEV-NOTE: security-relevant. In a client-only scope a download
	// carries its leader's header, so a 401/403 answers the leader, not a
	// request that waited on it (the leader's credential may have been
	// revoked between its check and the download). Such a waiter downloads
	// once more, as one more singleflight call: waiters that retry together
	// coalesce again, and one of them leads with its own header. One retry
	// only: a second refusal is passed on even when it, too, was another
	// client's (two clients refused in one window). DoAfter(call) keeps the
	// retry from reading the refused call again while it is still mapped.
	// This comes before the strict-mode wait below, so that a retry that
	// ends errUnvouchedRetryable still gets that wait. The other order is
	// an accepted residual: a waiter whose strict-mode retry joins a call
	// that upstream refuses for its leader's header takes that refusal (it
	// needs strict mode, an adoption in flight and a revocation in one
	// window; review 2026-12-08, M1).
	if refusedShare(sr.rule.ClientOnly(), shared, res) {
		if err := r.Context().Err(); err != nil {
			res.err = err // the client left: client_canceled, and no download for it
		} else {
			h.logRefusedShareRetry(req, res)
			res, shared, waiters, call = h.sf.DoAfter(key, call, fetchOnce)
		}
	}
	if errors.Is(res.err, errUnvouchedRetryable) {
		// Spec C10: strict mode would refuse this .deb while a signed
		// adoption runs on its host. Wait for it here — outside
		// singleflight and the host slot — at most 15 s, then retry the
		// miss once; a second "retryable" is the refusal.
		//
		// AIDEV-NOTE: the retry is one more singleflight call: requests
		// that waited together coalesce again, and a waiter over the
		// 64-per-host cap, or with less than 1 s of its 25 s budget left,
		// is refused at once. A client that left while it waited gets no
		// retry (it ends client_canceled). The refusal is logged once per
		// fetch, by the singleflight leader (design review O1), as
		// runFetch logged it before phase E. The retry names the call it
		// retries (DoAfter), so it does not re-join that call while its
		// leader — which signals Done before it deletes the key,
		// deliberately — still has it mapped, and read its stale
		// errUnvouchedRetryable (deferred minor E-57, closed with the
		// client-only retry above). One accepted residual: the retry's
		// call replaces shared and waiters, so the first call's
		// "singleflight coalesced" line is not logged and a joiner
		// refused off the first call logs no unvouched_deb_refused of its
		// own (log attribution only; deferred minor E-60).
		waited := h.adoptions != nil && h.adoptions.WaitHostAdoptions(r.Context(), req.CanonicalHost, start)
		switch {
		case r.Context().Err() != nil:
			res.err = r.Context().Err()
		case waited:
			res, shared, waiters, _ = h.sf.DoAfter(key, call, fetchOnce)
		}
		if errors.Is(res.err, errUnvouchedRetryable) {
			if !shared {
				h.logUnvouchedRefused(req, res.snapshotCount)
			}
			res.err = ErrUnvouchedDebRefused
		}
	}

	// SPEC §10: leader emits a structured log line whenever waiters
	// joined the call (i.e. coalescing actually occurred). A leader
	// running solo gets no log line — the per-request line is enough.
	if !shared && waiters > 0 {
		h.logger.Info("singleflight coalesced",
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
			"waiters", waiters,
		)
	}

	if res.err != nil {
		// Upstream's challenges reach the client only in a client_auth
		// scope; outside one the answer is what it always was.
		if sr.rule == nil || !sr.rule.ClientAuth {
			res.wwwAuthenticate = nil
		}
		h.respondError(w, r, req, res, start)
		return
	}
	// Spec C3 T1-on-seed (phase D plan, design note 2): a miss that created
	// its suite's row fires T1 once its response is done, so the new
	// suite's eager first adoption (spec C4 Dispatch 3) starts at first
	// contact. Only the creating request fires (a coalesced waiter shares
	// its result), and only with adoption enabled: without it a created
	// row is the Phase 1 observation seed (TestServeHTTP_AdoptionDisabledSeedParity).
	// The hit path fires T1 after onboarding already (ruling PD-11). A
	// creating miss whose late registration finds a snapshot current (it
	// waited in a hold, or a flip committed just before it) is served
	// through trySnapshotHit, which fires T1 too: the seed T1 then is a
	// cooldown skip, one mutex peek (deferred minor E-64).
	if res.created && !shared && h.adoptionEnabled {
		defer h.maybeFireFreshness(req, sr)
	}
	outcome, logOutcome := cacheMiss, "miss"
	switch {
	case shared:
		outcome, logOutcome = cacheCoalesced, "hit_coalesced"
	case res.notModified:
		// The check of a cached copy, answered 304: a hit, whose line
		// carries the upstream status (revalidate_file.go).
		outcome, logOutcome = cacheHit, "hit"
	}
	if res.suiteTracked {
		sr.tracked = true
	}
	// Phase C carry-forward: the serve of an anchor whose suite row this
	// miss created (or found created by a concurrent request) registers
	// with the flip barrier right after the creation, before anything else
	// (ruling PD-5). The registration then serves what is current now — a
	// flip may have committed a snapshot (design note 9; whether or not it
	// waited in a hold, FW-4 (c)) — and its line keeps the miss's outcome,
	// fetch and upstream status; a client that left while it waited is a
	// client abort (design review M1).
	t := h.registerLate(r, req, sr)
	if res.unproven && !shared {
		// The creation's transaction could not prove a cached anchor that
		// changed after it was sniffed, or that cachedAnchors could not
		// read: mark it now (the backstop), right after the registration
		// and before either early return below, so no path skips it (final
		// review, concurrency M5).
		//
		// AIDEV-NOTE: the body waits on the backstop, so backstopTimeout
		// (5 s) bounds its database steps (Task 9 review, controller
		// addition d; TestServeHTTP_BackstopIsBoundedBeforeTheBody); its
		// pool reads (readHead, at most HeadBytes of a local file) take no
		// context (deferred minor D-37). Before it the body may also wait
		// in a flip's hold of the just-created suite (at most
		// flipgate.HoldMax): reachable since eager first adoption — so the
		// deadline also counts from the request's start (design review
		// M-15, missBackstopDeadline): at most missBodyBudget (25 s) after
		// it, under apt's 30 s inactivity timeout.
		// On a timeout or any other failure markCachedSignedAnchors logs
		// WARN and the body is served anyway: the body in hand was marked in
		// the creating transaction when it earns a marker, and the startup
		// marker pass marks the other cached anchors at the next start —
		// the one residual (spec C3).
		bctx, cancel := context.WithDeadline(h.lifecycleCtx, missBackstopDeadline(start))
		h.markCachedSignedAnchors(bctx, sr.key, req.Path)
		cancel()
	}
	if t != nil {
		if r = heldContext(r, t); clientLeft(w, r) {
			h.logRequest(r, req.CanonicalHost, req.Path, "client_canceled", http.StatusServiceUnavailable, 0, true, res.status, start)
			return
		}
		// AIDEV-NOTE: always re-dispatch through the snapshot path, never
		// only when t.Held() > 0 (final fix wave FW-4 (c)): a hold released
		// at the clock reading the request joined it reads 0, and a flip
		// that committed just before the registration held nothing — the
		// miss then served the bytes it fetched before the commit, a C8
		// straddle. With no current snapshot the fetched body is what is
		// current (the miss just stored it), so only the snapshot path is
		// tried: no second url_path read, touch or T1 per creating miss.
		// Cost: one snapshot-pointer read per creating miss of an anchor.
		if served, status, body, handled, displaced := h.trySnapshotHit(w, r, req, start, sr); handled && served {
			h.logRequestWithValidation(r, req.CanonicalHost, req.Path, logOutcome, status, body, true, res.status, start,
				packageValidation{SnapshotDisplaced: displaced})
			return
		}
	}

	hash := res.blobHash
	path := h.cache.BlobPath(hash)
	// AIDEV-NOTE: SPEC5 §10.4.1 marks the request outcome enum
	// exhaustive; an open/stat failure on a freshly-finalized blob
	// is a local-disk fault, mapped to cache_write_failed (the
	// same label the write-side faults emit). There is no
	// dedicated cache_read_failed outcome and adding one would
	// require a spec amendment.
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "cache read failed", http.StatusInternalServerError)
		h.logRequest(r, req.CanonicalHost, req.Path, "cache_write_failed", http.StatusInternalServerError, 0, true, res.status, start)
		return
	}
	defer func() { _ = f.Close() }()

	_, err = f.Stat()
	if err != nil {
		http.Error(w, "cache stat failed", http.StatusInternalServerError)
		h.logRequest(r, req.CanonicalHost, req.Path, "cache_write_failed", http.StatusInternalServerError, 0, true, res.status, start)
		return
	}

	w.Header().Set(hdrXCache, outcome)
	w.Header().Set(hdrXCacheAge, "0")
	if res.status > 0 {
		w.Header().Set(hdrXUpstreamStat, strconv.Itoa(res.status))
	}

	cw := &countingWriter{ResponseWriter: w}
	h.serveContent(cw, r, req, hash, &res.lastModified, f)
	v := packageValidation{Validated: res.validatedHash, PackageName: res.packageName, Suites: res.vouchingSuites}
	// A copy served after a 304 was requested like any hit: its row is
	// touched (a stored miss's row carries the request already), or GC's
	// url_path_ttl would reap a file clients keep asking for.
	if suites := append(servedSuite(sr, cw.statusCode()), vouchedSuites(req, v, cw.statusCode())...); res.notModified || len(suites) > 0 {
		go h.touchAsync(req, res.notModified, suites)
	}
	h.logRequestWithValidation(r, req.CanonicalHost, req.Path, logOutcome, cw.statusCode(), cw.bytes, true, res.status, start, v)
}

// serveSnapshotMemberMiss runs the SPEC2 §6.2 metadata recovery: an
// adopted-suite snapshot_member exists, but the pool blob it references
// has gone missing (operator deletion, integrity-scanner removal of
// at-rest corruption). Fetch from upstream, validate the bytes against
// snapshot_member.declared_sha256, and on match serve from pool/. No
// url_path row is inserted — snapshot_member is the trust anchor for
// adopted metadata, and a Phase 1 row would reintroduce the unverified
// path.
//
// On hash mismatch (upstream rolled forward, our snapshot is stale)
// the response is 502 + Retry-After: 30. The next adoption flip
// updates snapshot_member to the new declared hash; that is the
// recovery, not this miss path.
//
// Singleflight-coalesced under a separate key namespace so it cannot
// collide with the regular miss path. Use the handler lifecycle ctx
// for the inner fetch — same rationale as serveCacheMiss: a leader's
// client disconnect must not kill the fetch for waiters.
//
// Returns (served, status, bytesWritten) so the trySnapshotHit caller
// can fold the result into its own return tuple. The access-log line
// is emitted upstream by ServeHTTP under the existing tryCacheHit
// path.
func (h *Handler) serveSnapshotMemberMiss(
	w http.ResponseWriter, r *http.Request, req *proxy.Request,
	mem *cache.SnapshotMember, snapshotID int64, start time.Time, auth string, clientOnly bool,
) (served bool, status int, bytesWritten int64) {
	cw := &countingWriter{ResponseWriter: w}

	// AIDEV-NOTE: the key embeds mem.DeclaredSHA256 so two requests
	// arriving for the same path under different snapshots — e.g. an
	// adoption flip occurred between the two GetSnapshotMember reads
	// and the new snapshot declares a different hash for the same
	// path — cannot coalesce. Without this, the leader's fetch would
	// validate against one declared_sha256 while the waiter expected
	// the other; the waiter would receive bytes that pass the
	// leader's hash check but not its own, with X-Cache-Snapshot
	// reflecting the waiter's snapshot id (read separately by
	// trySnapshotHit). Including snapshotID would also work; the
	// declared hash is more conservative — two snapshots that *agree*
	// on a path's hash safely coalesce.
	key := "snapshot:" + req.CanonicalScheme + "|" + req.CanonicalHost + "|" + req.Path + "|" + mem.DeclaredSHA256
	refetch := func() sfResult {
		// The leader's header (client-only scope), as serveCacheMiss.
		return h.runSnapshotMemberFetch(h.lifecycleCtx, req, mem, snapshotID, auth)
	}
	res, shared, waiters, call := h.sf.DoAfter(key, nil, refetch)
	// A refusal of the leader's header is the leader's alone, as in
	// serveCacheMiss (its AIDEV-NOTE): a waiter recovers once more, with its
	// own header. A waiter whose client left keeps the shared result.
	if refusedShare(clientOnly, shared, res) && r.Context().Err() == nil {
		h.logRefusedShareRetry(req, res)
		res, shared, waiters, _ = h.sf.DoAfter(key, call, refetch)
	}
	if !shared && waiters > 0 {
		h.logger.Info("singleflight coalesced",
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
			"waiters", waiters,
		)
	}

	if res.err != nil {
		h.respondRecoveryError(cw, r, req, res, start)
		return true, cw.statusCode(), cw.bytes
	}

	// Open the freshly-finalized blob and stream it via ServeContent
	// directly, with X-Cache: MISS (recovery just fetched the bytes)
	// and X-Cache-Snapshot identifying the trust anchor. Avoids
	// serveBlobWithHeaders, which always emits X-Cache: HIT and is
	// the wrong surface here.
	path := h.cache.BlobPath(res.blobHash)
	f, err := os.Open(path)
	if err != nil {
		// Vanishingly unlikely: blob just finalized and now the file is
		// gone. The at-rest scanner running mid-request between
		// Finalize and Open is the only realistic cause. Treat as a
		// local fault and 502.
		h.logger.Warn("post-recovery blob open failed",
			"err", err, "hash", res.blobHash, "path", req.Path)
		cw.Header().Set("Retry-After", "30")
		http.Error(cw, "post-fetch blob missing", http.StatusBadGateway)
		return true, http.StatusBadGateway, 0
	}
	defer func() { _ = f.Close() }()
	_, err = f.Stat()
	if err != nil {
		h.logger.Warn("post-recovery blob stat failed",
			"err", err, "hash", res.blobHash)
		cw.Header().Set("Retry-After", "30")
		http.Error(cw, "post-fetch blob stat failed", http.StatusBadGateway)
		return true, http.StatusBadGateway, 0
	}

	cw.Header().Set(hdrXCache, cacheMiss)
	cw.Header().Set(hdrXCacheSnapshot, strconv.FormatInt(snapshotID, 10))
	cw.Header().Set(hdrXCacheAge, "0")
	if res.status > 0 {
		cw.Header().Set(hdrXUpstreamStat, strconv.Itoa(res.status))
	}
	h.serveContent(cw, r, req, res.blobHash, &res.lastModified, f)
	return true, cw.statusCode(), cw.bytes
}

// fetchSnapshotMember performs the direct fetch for SPEC2 §6.2
// metadata recovery. Fetches the upstream URL into a temp blob,
// finalizes into pool/, and verifies the resulting hash against
// mem.DeclaredSHA256. On mismatch the file is discarded and
// ErrSnapshotMemberMismatch is returned; respondError converts it to
// 502 + Retry-After: 30.
//
// No url_path row is written — snapshot_member already references the
// blob, and a Phase 1 url_path row would let an unverified Phase 1
// hit-path serve this metadata for non-adopted suites that share the
// same canonical (host, path) (rare but legal).
//
// blob row is upserted (PutBlob is INSERT OR IGNORE) so that a missing
// blob row from any earlier abnormal teardown becomes consistent
// again. The size comes from the bytes written, including for chunked
// responses whose Content-Length is unknown.
//
// auth is the requesting client's header in a client-only [[upstream_auth]]
// scope (suiteReq.auth), "" otherwise: it goes into this download's
// fetch.Target.Authorization and nowhere else.
func (h *Handler) fetchSnapshotMember(ctx context.Context, req *proxy.Request, mem *cache.SnapshotMember, snapshotID int64, maxBytes int64, auth string) sfResult {
	release, err := h.sem.Acquire(ctx, req.CanonicalHost)
	if err != nil {
		return sfResult{err: fmt.Errorf("handler: acquire host slot: %w", err)}
	}
	defer release()

	bw, err := h.cache.NewTempBlob()
	if err != nil {
		return sfResult{err: fmt.Errorf("handler: open temp blob: %w", err)}
	}

	target := &fetch.Target{CanonicalHost: req.CanonicalHost, URL: req.UpstreamURL, MaxBytes: maxBytes, Authorization: auth}
	fres, ferr := h.fetch.Fetch(fetch.WithPurpose(ctx, "client"), target, bw)
	if ferr != nil {
		_ = bw.Abort()
		status := 0
		var se *fetch.StatusError
		if errors.As(ferr, &se) {
			status = se.Code
		}
		return sfResult{err: ferr, status: status}
	}

	// FinalizeExpectingHash gates on declared_sha256 *before* the
	// rename into pool/. A mismatch removes the temp without touching
	// pool/, so an upstream serving bytes whose hash collides with an
	// unrelated cached blob (real-world: misrouted Remap, mirror
	// confusion) cannot cause the unrelated blob to be deleted.
	hash, err := bw.FinalizeExpectingHash(mem.DeclaredSHA256, fres.ContentLength)
	if errors.Is(err, cache.ErrHashMismatch) {
		// SPEC2 §10.2 names adoption_member_mismatch as the keyword for
		// adoption-time mismatches; for the post-adoption recovery
		// surface we use a sibling keyword so operators can distinguish
		// the two.
		h.logger.Error("snapshot_member_refetch_mismatch",
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
			"declared_sha256", mem.DeclaredSHA256,
			"observed_sha256", hash,
			"snapshot_id", snapshotID,
		)
		return sfResult{err: ErrSnapshotMemberMismatch, status: fres.UpstreamStatus()}
	}
	if err != nil {
		return sfResult{err: fmt.Errorf("handler: finalize blob: %w", err), status: fres.UpstreamStatus()}
	}

	size := bw.Written()
	dbCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := h.cache.PutBlob(dbCtx, hash, size); err != nil {
		return sfResult{err: fmt.Errorf("handler: put blob row: %w", err), status: fres.UpstreamStatus()}
	}
	if err := h.cache.PutRepresentation(dbCtx, req.CanonicalScheme, req.CanonicalHost, req.Path, hash, fres.LastModified); err != nil {
		return sfResult{err: fmt.Errorf("handler: store response metadata: %w", err), status: fres.UpstreamStatus()}
	}
	return sfResult{blobHash: hash, size: size, status: fres.UpstreamStatus(), lastModified: fres.LastModified}
}

// respondRecoveryError handles fetch errors from a SPEC2 §6.2 metadata
// recovery (serveSnapshotMemberMiss). Unlike respondError, every error
// flow lands at 502 + Retry-After: 30 — never as 4xx-passthrough,
// never with a stale URL-path fallback. The §6.1 invariant
// "snapshot is the contract" forbids satisfying an adopted-suite
// metadata request with anything other than bytes validated against
// snapshot_member.declared_sha256, so:
//
//   - upstream 4xx during recovery would otherwise pass through as
//     404/410 etc., letting the client see a stale "not found" for a
//     path the snapshot still vouches for. Surface as 502.
//   - upstream-unreachable would otherwise route through
//     respondUpstreamUnreachable, which can serve HIT-STALE from
//     url_path. The url_path row may not even exist for adopted-suite
//     metadata (snapshot_member is the trust anchor); even if it did
//     exist, serving it would substitute Phase 1 trust-upstream bytes
//     for Phase 2 verified bytes. Surface as 502.
//
// The outcome string distinguishes the failure category for ops
// dashboards while the wire response is uniform.
func (h *Handler) respondRecoveryError(w http.ResponseWriter, r *http.Request, req *proxy.Request, res sfResult, start time.Time) {
	if res.status > 0 {
		w.Header().Set(hdrXUpstreamStat, strconv.Itoa(res.status))
	}
	err := res.err
	outcome := "snapshot_recovery_failed"
	switch {
	case errors.Is(err, ErrSnapshotMemberMismatch):
		outcome = "snapshot_member_refetch_mismatch"
	case errors.Is(err, fetch.ErrUpstreamStatus):
		outcome = "snapshot_recovery_upstream_status"
	case errors.Is(err, fetch.ErrUpstreamUnavailable),
		errors.Is(err, fetch.ErrUpstreamServerError),
		errors.Is(err, context.DeadlineExceeded):
		outcome = "snapshot_recovery_upstream_unreachable"
	case errors.Is(err, fetch.ErrCacheWriteFailed):
		outcome = "snapshot_recovery_cache_write_failed"
	case errors.Is(err, fetch.ErrHostNotAllowed),
		errors.Is(err, fetch.ErrTargetDenied):
		outcome = "snapshot_recovery_target_denied"
	}
	w.Header().Set("Retry-After", "30")
	http.Error(w, "snapshot member recovery failed", http.StatusBadGateway)
	h.logRequest(r, req.CanonicalHost, req.Path, outcome, http.StatusBadGateway, 0, true, res.status, start)
}

// runFetch is the body of the singleflight call. Acquires the per-host
// semaphore, opens a temp blob, fetches into it, finalizes into pool/,
// and inserts the url_path/blob rows. Returns sfResult with the cached
// blob hash on success.
//
// SPEC2 §6.2 .deb miss-path validation: the authoritative declared-
// hash query happens AFTER the fetch and BEFORE promotion (per
// SPEC2.md §6.2). A pre-fetch query is also performed, as a bandwidth
// optimization for the conflict case (≥ 2 distinct declared hashes) and
// as strict mode's check (prefetchCheck): it makes the strict refusal
// before the download, and its result decides whether the 0-rows case
// below consults strict mode. The post-fetch result is what drives the
// Finalize variant.
//
// Why post-fetch is authoritative: if adoption flips
// current_snapshot_id while the fetch is in flight, the pre-fetch
// declared hash may no longer be the contract by the time the temp is
// ready to promote. Validating against the post-fetch result keeps
// the leader's promotion in lockstep with the snapshot that is
// current at promotion time, and any waiters coalesced onto the
// leader receive bytes validated against that current contract.
//
// Dispatch (post-fetch):
//
//   - 0 declared rows  → Phase 1 trust-upstream regime, unconstrained
//     Finalize — except a .deb whose check before the download could not
//     read its vouching or found it vouched: strict mode decides
//     (strictAfterDownload).
//   - 1 declared row, observed matches → FinalizeExpectingHash
//     promotes (defense-in-depth even though the hashes already
//     agree).
//   - 1 declared row, observed mismatches → log
//     hash_validation_failure with declared/observed/snapshot list,
//     return ErrPackageHashMismatch. The deferred Abort drops the
//     temp without touching pool/.
//   - ≥ 2 distinct rows → log package_hash_conflict with all
//     (declared_sha256, snapshot_id) pairs and the observed hash,
//     return ErrPackageHashConflict.
//
// Metadata paths skip this entirely — §6.2 metadata validation uses
// snapshot_member.declared_sha256 keyed by suite-relative path, and
// trySnapshotHit fails closed before metadata can reach runFetch on an
// adopted suite. Metadata on non-adopted suites is the Phase 1 trust-
// upstream path with no snapshot to validate against.
//
// auth is the singleflight leader's Authorization for this download
// (suiteReq.auth: a client-only [[upstream_auth]] scope), "" otherwise. It
// goes into fetch.Target.Authorization and nowhere else.
func (h *Handler) runFetch(ctx context.Context, req *proxy.Request, file aptpath.SuiteFile, trackedAtStart bool, cached *cachedCopy, auth string) sfResult {
	var generation *cache.MetadataGeneration
	if !h.adoptionEnabled && req.IsMetadata && req.SuitePath != "" && !strings.Contains(req.Path, "/by-hash/") {
		g, err := h.cache.MetadataGeneration(ctx, suiteKeyOf(req))
		if err != nil {
			return sfResult{err: err}
		}
		generation = &g
	}
	release, err := h.sem.Acquire(ctx, req.CanonicalHost)
	if err != nil {
		return sfResult{err: fmt.Errorf("handler: acquire host slot: %w", err)}
	}
	defer release()

	// SPEC6_5 §2.3: surfaced via the success-path sfResult so the
	// post-runFetch logRequest in serveCacheMiss can emit
	// validated_hash + package_name. Set in the post-fetch case-1
	// match branch below; remain zero on Phase 1 trust-upstream paths
	// (no package_hash row) and on metadata paths.
	var (
		validatedHash bool
		packageName   string
		vouchers      []string
	)

	// Pre-fetch bandwidth optimization: refuse the conflict case
	// (≥ 2 distinct declared hashes) without contacting upstream — no
	// observed bytes can resolve a snapshot-level conflict, and the
	// post-fetch dispatch would fail closed anyway. The single-
	// declared and zero-declared cases fall through; the post-fetch
	// re-query below is what drives their Finalize variant.
	//
	// SPEC3 §6.2: zero-declared in strict mode also refuses upfront
	// (the predicate is checked here so an unvouched .deb miss never
	// consumes upstream bandwidth). The §6.1 hit-path predicate is in
	// checkPackageHash; this is its miss-path twin.
	//
	// AIDEV-NOTE: this gate runs AFTER h.sem.Acquire and BEFORE the
	// h.fetch.Fetch call below. SPEC3 §6.1/§6.2's "upfront" / "before
	// fetch initiation" contract is about the upstream HTTP fetch, not
	// about all concurrency control — placing the gate here keeps the
	// per-host semaphore as the DoS boundary on concurrent SQLite
	// reads from many distinct .deb misses on one allowed host. A
	// strict-mode refusal that has to wait for a host slot is fine:
	// strict mode is opt-in and the 502 carries Retry-After: 60.
	//
	// prefetchUnread: this check could not read the vouching hashes, so
	// strict mode decides on the read after the download (final review
	// R4 #2). prefetchVouched: it found the path vouched, so strict mode
	// decides on that read too when it finds no row (ruling HD-6).
	prefetchUnread, prefetchVouched := false, false
	if !req.IsMetadata {
		res, end, unread, vouched := h.prefetchCheck(ctx, req)
		if end {
			return res
		}
		prefetchUnread, prefetchVouched = unread, vouched
	}

	bw, err := h.cache.NewTempBlob()
	if err != nil {
		return sfResult{err: fmt.Errorf("handler: open temp blob: %w", err)}
	}
	// Defensive temp-blob cleanup. Idempotent: a successful
	// Finalize/FinalizeExpectingHash sets w.finished=true, so this
	// becomes a no-op on the happy path. Catches any future early
	// return added below — and the FinalizeExpectingHash invalid-hash
	// branch (cache/blob.go ErrInvalidHash) which intentionally
	// leaves the temp on disk.
	defer func() { _ = bw.Abort() }()

	upstreamURL := req.UpstreamURL
	target := &fetch.Target{
		CanonicalHost: req.CanonicalHost,
		URL:           upstreamURL,
		Authorization: auth,
	}
	if cached != nil {
		// The check of a cached copy (revalidate_file.go): a conditional
		// download with the validators upstream sent with it. A copy that
		// has none is downloaded whole.
		target.IfNoneMatch, target.IfModifiedSince = cached.etag, cached.lastmod
	}
	fres, ferr := h.fetch.Fetch(fetch.WithPurpose(ctx, "client"), target, bw)
	if ferr != nil {
		// A failed download (a 401/403 included) stores nothing and touches
		// no row: the cached copy, if any, stays as it was.
		res := sfResult{err: ferr}
		var se *fetch.StatusError
		if errors.As(ferr, &se) {
			res.status, res.wwwAuthenticate = se.Code, se.WWWAuthenticate
		}
		return res
	}
	if fres.NotModified {
		if cached == nil {
			// The fetch client answers 304 only to validators; none were sent.
			return sfResult{err: errors.New("handler: 304 Not Modified to a download without validators"), status: fres.UpstreamStatus()}
		}
		// The cached copy is current: nothing to store (the deferred Abort
		// drops the empty temp), and the caller serves the copy as a hit.
		return sfResult{blobHash: cached.hash, status: fres.UpstreamStatus(), lastModified: cached.lastmod, notModified: true}
	}

	// AIDEV-NOTE: HTTP 204 acceptance — the history, and a rule not to flip.
	// History: PR #22 by Laurent Corbes (@lcaflc): GitLab's Debian
	// registry serves zero-byte index files, such as an empty
	// main/debian-installer/binary-all/Packages, as 204. The maintainer
	// implemented it on 2026-11-01 (main 2e987d1, this branch 3a6d5ba),
	// accepting a 204 on every path. Narrowing: on 2026-11-05 the
	// maintainer limited it to indexes, metadata and declared-size-0
	// downloads (adoption members, whose declared size and hashes decide).
	// A 204 for a package file is an upstream error (final review 2,
	// F2-I1, D2-M2), and so is a 204 for an anchor, InRelease, Release or
	// Release.gpg, dists or flat (F2-R1-M1). Measured with apt 3.0.3
	// (debian:13), 2.8.3 (ubuntu:24.04) and 2.2.4 (debian:11): an empty
	// or 204 InRelease or Release.gpg is a hard error (NOSPLIT/NODATA,
	// exit 100), a 502 only warns (exit 0, old lists kept), and of a 404,
	// 502, 204 and an empty 200, only the 404 makes apt fall back to
	// Release + Release.gpg (no other status was measured). Refused here:
	// 502 + Retry-After (ErrUpstreamNoContent), nothing finalized (the
	// deferred Abort drops the temp), so the next request fetches again.
	// Do not widen 204 acceptance to anchors or package files without
	// re-measuring apt and asking the maintainer. Do not narrow it below
	// empty indexes without asking the maintainer: that breaks PR #22's
	// GitLab case. Pinned by
	// TestServeHTTP_NoContent{PackageFile,Anchor}IsAnUpstreamError,
	// TestServeHTTP_NoContentMetadataIsAnEmptySuccess and
	// TestAdopter_NoContentHTTP (internal/freshness).
	// The three anchor classes, not file.Marks(), which leaves out Release.
	anchor := file == aptpath.FileInRelease || file == aptpath.FileRelease || file == aptpath.FileReleaseGPG
	if fres.NoContent && (!req.IsMetadata || anchor) {
		return sfResult{err: ErrUpstreamNoContent, status: fres.UpstreamStatus()}
	}

	// Metadata paths bypass §6.2 .deb validation entirely.
	var hash string
	if req.IsMetadata {
		var ferr2 error
		hash, ferr2 = bw.Finalize(fres.ContentLength)
		if ferr2 != nil {
			return sfResult{err: fmt.Errorf("handler: finalize blob: %w", ferr2), status: fres.UpstreamStatus()}
		}
	} else {
		// Authoritative post-fetch dispatch (SPEC2.md §6.2).
		rows, derr := h.cache.DeclaredHashesForPath(ctx,
			req.CanonicalScheme, req.CanonicalHost, req.Path)
		if derr != nil {
			// Fail open on transient SQLite errors, same posture as
			// the hit-path checkPackageHash helper. A blanket fail-
			// closed would turn a SQLite hiccup into a global .deb
			// 502 storm.
			h.logger.Warn("package_hash validate lookup failed",
				"err", derr,
				"canonical_host", req.CanonicalHost,
				"path", req.Path,
			)
			var ferr2 error
			hash, ferr2 = bw.Finalize(fres.ContentLength)
			if ferr2 != nil {
				return sfResult{err: fmt.Errorf("handler: finalize blob: %w", ferr2), status: fres.UpstreamStatus()}
			}
		} else {
			distinct := distinctDeclared(rows)
			switch len(distinct) {
			case 0:
				// SPEC2 §6.2 keyword package_hash_miss is Debug-level
				// diagnostic for monitoring coverage gaps.
				h.logger.Debug("package_hash_miss",
					"canonical_host", req.CanonicalHost,
					"path", req.Path,
				)
				// Final review R4 #2 and ruling HD-6: strict mode's decision is
				// made here when the check before the download could not read
				// the vouching hashes, or when it found the path vouched and the
				// vouching is gone now (its snapshot retired, or displaced by one
				// that does not list it, during the download) — a .deb that was
				// vouched is not served unchecked on a strict host because its
				// vouching ended (a read that fails still fails open, logged
				// WARN).
				if (prefetchUnread || prefetchVouched) && isDebPath(req.Path) {
					if res, end := h.strictAfterDownload(ctx, req); end {
						res.status = fres.UpstreamStatus()
						return res
					}
				}
				var ferr2 error
				hash, ferr2 = bw.Finalize(fres.ContentLength)
				if ferr2 != nil {
					return sfResult{err: fmt.Errorf("handler: finalize blob: %w", ferr2), status: fres.UpstreamStatus()}
				}
			case 1:
				observed := bw.HashSum()
				if distinct[0] != observed {
					// declared list (with snapshot_ids) preserves
					// the "which snapshots agreed" diagnostic that
					// SPEC2.md §6.2 calls for; redundant with
					// declared_sha256 in the single-row case but
					// load-bearing when multiple snapshots agree on
					// one hash (declaredAttrs lists each).
					h.logger.Error("hash_validation_failure",
						"canonical_host", req.CanonicalHost,
						"path", req.Path,
						"declared_sha256", distinct[0],
						"observed_sha256", observed,
						"declared", declaredAttrs(rows),
					)
					integrity.IncHashValidationFailureFetch()
					serveHashValidatedTotal.Inc(classifyPath(req.Path), "mismatch")
					return sfResult{
						err: fmt.Errorf("%w: declared %s, observed %s",
							ErrPackageHashMismatch, distinct[0], observed),
						status: fres.UpstreamStatus(),
					}
				}
				// Defense in depth: bytes already match the declared
				// hash, but FinalizeExpectingHash re-validates before
				// rename and gates the dedup branch on the same
				// hash. If for any reason (clock skew on disk, write
				// barriers) the temp's content diverged from what
				// the running hasher believes, we'd catch it here.
				var ferr2 error
				hash, ferr2 = bw.FinalizeExpectingHash(distinct[0], fres.ContentLength)
				if ferr2 != nil {
					return sfResult{err: fmt.Errorf("handler: finalize blob: %w", ferr2), status: fres.UpstreamStatus()}
				}
				// SPEC6_5 §10.3 / §2.3: capture the validation
				// outcome so the post-fetch logRequest can surface
				// validated_hash=true + package_name. firstPackageName
				// resolves the row by hash (the row order from
				// DeclaredHashesForPath is undefined).
				serveHashValidatedTotal.Inc(classifyPath(req.Path), "match")
				validatedHash = true
				packageName = firstPackageName(rows, distinct[0])
				vouchers = vouchingSuites(rows, distinct[0])
			default:
				// Conflict surfaced post-fetch — most often during an
				// adoption flip while the fetch was in flight.
				// Mirrors the hit-path checkPackageHash conflict log:
				// ≥ 2 distinct declared rows, all (declared_sha256,
				// snapshot_id) pairs included.
				observed := bw.HashSum()
				h.logger.Error("package_hash_conflict",
					"canonical_host", req.CanonicalHost,
					"path", req.Path,
					"fetched", true,
					"observed_sha256", observed,
					"declared", declaredAttrs(rows),
				)
				serveHashValidatedTotal.Inc(classifyPath(req.Path), "mismatch")
				return sfResult{err: ErrPackageHashConflict, status: fres.UpstreamStatus()}
			}
		}
	}

	// Persist blob + url_path with a small budget. ctx here is the
	// handler lifecycle ctx (see serveCacheMiss), so a leader's client
	// disconnect does not propagate — but a shutdown cancel does, which
	// is intentional: if the cache is closing we'd rather abandon the
	// row (leaving an orphan blob in pool/, recoverable on the next
	// fetch) than ride out the 30s budget past the SPEC §9.5 drain.
	dbCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if err := h.cache.PutBlob(dbCtx, hash, fres.ContentLength); err != nil {
		return sfResult{err: fmt.Errorf("handler: put blob row: %w", err), status: fres.UpstreamStatus()}
	}

	// AIDEV-NOTE: ruling R-G3. The row's stamp is read here, after the pool
	// file is final: record the local fetch time separately from HTTP dates.
	now := wallclock.Unix()
	row := cache.URLPath{
		CanonicalScheme: req.CanonicalScheme,
		CanonicalHost:   req.CanonicalHost,
		Path:            req.Path,
		BlobHash:        &hash,
		UpstreamURL:     upstreamURL,
		IsMetadata:      req.IsMetadata,
		LastRequestedAt: &now,
		RequestCount:    1,
		LastFetchedAt:   &now,
	}
	if fres.ETag != "" {
		etag := fres.ETag
		row.UpstreamETag = &etag
	}
	if fres.LastModified != "" {
		lm := fres.LastModified
		row.UpstreamLastMod = &lm
	}
	// Spec C3: one writer operation stores the url_path row and, for a
	// suite file whose body passes its sniff, creates the suite's row
	// (InRelease and Release always; flat indexes with an adopter wired)
	// with the markers its cached signed anchors earn (ruling PD-5),
	// re-stamps it on an adoption-disabled refresh miss (ruling PD-6), and
	// writes the signed-seen marker of a signed anchor (InRelease,
	// Release.gpg) — before the body is served. A failed operation fails
	// the miss (502, no body) as a url_path write failure always has, so a
	// signed anchor body is never served before its base has a marker.
	// A suite row created here — the scheduler scans suite_freshness —
	// replaces the old InRelease seed.
	//
	// AIDEV-NOTE: the sniff reads the finalized pool file (SniffReleaseGPG
	// requires a binary signature's version byte: ruling PD-10). T1-on-seed
	// keys on stored.Create.Outcome == cache.SuiteCreated (sfResult.created);
	// stored.Tracked is what the late flip-barrier registration uses.
	// A pool file that cannot be read back (a local disk fault) is logged
	// WARN: for a signed anchor (file.Marks()) the miss fails like a failed
	// writer operation — 502, no body, nothing stored — because its sniff
	// decides its marker; any other suite file is stored and served with no
	// row creation or re-stamp (Task 9 review, ruling a).
	sr := &suiteReq{key: suiteKeyOf(req), file: file}
	fetched := cache.FetchedRow{Row: row, Suite: sr.key, Generation: generation}
	if file != aptpath.NotSuiteFile {
		head, herr := readHead(h.cache.BlobPath(hash), file.HeadBytes())
		if herr != nil {
			h.logger.Warn("suite_file_head_read_failed",
				"err", herr, "canonical_host", req.CanonicalHost, "suite_path", req.SuitePath, "path", req.Path)
			if file.Marks() {
				// A local disk fault, labelled like every other one
				// (cache_write_failed; deferred minor D-38).
				return sfResult{err: fmt.Errorf("handler: read suite file head: %w: %w", fetch.ErrCacheWriteFailed, herr), status: fres.UpstreamStatus()}
			}
		}
		if herr == nil && file.Sniff(req.Path, head) {
			if file.Marks() {
				fetched.MarkSeenAt = now
			}
			seed := h.suiteSeed(sr, true, fres.ETag, fres.LastModified, now) // deferred minor D-32: built once
			if !trackedAtStart && file.CreatesRow(h.adoptionEnabled) && !h.rejections.rejected(sr.key) {
				create := *seed
				create.Cached = h.cachedAnchors(dbCtx, sr.key, req.Path)
				fetched.Create = &create
			}
			if (file == aptpath.FileInRelease || file == aptpath.FileRelease) && !h.adoptionEnabled {
				fetched.Restamp = seed
			}
		}
	}
	stored, err := h.cache.StoreFetched(dbCtx, fetched, h.suiteCaps(), h.suiteGuard)
	if err != nil {
		return sfResult{err: fmt.Errorf("handler: put url row: %w", err), status: fres.UpstreamStatus()}
	}
	if fetched.Create != nil {
		h.noteCreate(sr.key, stored.Create)
	}

	return sfResult{
		blobHash:       hash,
		size:           fres.ContentLength,
		status:         fres.UpstreamStatus(),
		validatedHash:  validatedHash,
		packageName:    packageName,
		vouchingSuites: vouchers,
		suiteTracked:   stored.Tracked,
		created:        stored.Create.Outcome == cache.SuiteCreated,
		unproven:       stored.Create.Outcome == cache.SuiteCreated && stored.Create.Unproven,
		lastModified:   fres.LastModified,
	}
}

// prefetchCheck is runFetch's check before the download of a non-metadata
// file: it ends the attempt (end, with res) on a package_hash conflict, or
// when strict mode refuses an unvouched .deb. As on the hit path
// (checkPackageHashWait), a refusal first ends the attempt
// errUnvouchedRetryable while a signed adoption is in flight on the host,
// for serveCacheMiss to wait for outside singleflight (spec C10), or, with
// none in flight, takes a second look at once (prefetchRecheck, final
// review R1 #2). runFetch's read after the download makes strict mode's
// decision for a .deb (strictAfterDownload) in two cases: unread, the
// vouching hashes could not be read (logged WARN; final review R4 #2); and
// vouched, this read or prefetchRecheck's second look found the path
// vouched (one declared hash), when the read after the download finds no
// row — the vouching snapshot was retired, or displaced by one that does
// not list the path, during the download (ruling HD-6).
func (h *Handler) prefetchCheck(ctx context.Context, req *proxy.Request) (res sfResult, end, unread, vouched bool) {
	rows, derr := h.cache.DeclaredHashesForPath(ctx,
		req.CanonicalScheme, req.CanonicalHost, req.Path)
	if derr != nil {
		// Final review R4 #2: logged, as every read strict mode fails open
		// on is (this one was silent, and with the read after the download
		// finding no row an unvouched .deb was served on a strict host
		// with nothing above DEBUG). The download goes ahead; the read
		// after it validates the bytes and decides strict mode.
		h.logger.Warn("package_hash_prefetch_lookup_failed",
			"err", derr,
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
		)
		return sfResult{}, false, true, false
	}
	distinct := distinctDeclared(rows)
	if len(distinct) >= 2 {
		h.logger.Error("package_hash_conflict",
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
			"fetched", false,
			"declared", declaredAttrs(rows),
		)
		return sfResult{err: ErrPackageHashConflict}, true, false, false
	}
	// SPEC3 §6.1 strict mode fires only on .deb paths; the predicate must
	// not refuse source tarballs, udebs, etc. that legitimately have no
	// package_hash row.
	if len(distinct) != 0 || !isDebPath(req.Path) {
		return sfResult{}, false, false, len(distinct) == 1
	}
	switch sm, snapID, count := h.classifyStrictMode(ctx,
		req.CanonicalScheme, req.CanonicalHost); sm {
	case strictRefuse:
		if h.adoptions != nil {
			// Spec C10: with a signed adoption in flight on the host, end
			// this attempt (releasing the host slot) and let serveCacheMiss
			// wait outside singleflight.
			if h.adoptions.AdoptionsInFlight(req.CanonicalHost) {
				return sfResult{err: errUnvouchedRetryable, snapshotCount: count}, true, false, false
			}
			// Final review R1 #2: an adoption that committed the rows
			// vouching for this .deb may have ended since the lookup above
			// (its count ends after its commit): look once more, at once.
			// Rows it finds vouch the path as the first look's would
			// (ruling HD-6).
			res, end, vouched = h.prefetchRecheck(ctx, req, count)
			return res, end, false, vouched
		}
		h.logUnvouchedRefused(req, count)
		return sfResult{err: ErrUnvouchedDebRefused}, true, false, false
	case strictPassthrough:
		h.logUnvouchedPassthrough(req.CanonicalHost, req.Path, snapID)
	}
	return sfResult{}, false, false, false
}

// prefetchRecheck is the miss path's second look before a strict-mode
// refusal with no signed adoption in flight on the host, recheckRefusal's
// twin (final review R1 #2): one more package_hash read, at once. Rows that
// agree let the download go ahead (end false, vouched): the read after it
// validates the bytes, or makes strict mode's decision if no row vouches
// the path by then (ruling HD-6). Rows that disagree are refused here,
// before the download, as prefetchCheck refuses them. Anything else keeps
// the refusal already decided — count is its current_snapshot_count — and
// nothing is downloaded; the host's coverage is not read again.
//
// AIDEV-NOTE: a read fault here keeps the refusal, logged WARN. Re-running
// the whole check (as R1 #2's fix first did) failed open on a coverage-read
// fault and deferred a package_hash-read fault to the reads after the
// download, which could fail open too (final review R1 re-review #1). A
// conflict is refused here for the same reason: left to the read after
// the download, a fault of that read served the file unchecked (the D4/D5
// re-review).
func (h *Handler) prefetchRecheck(ctx context.Context, req *proxy.Request, count int) (res sfResult, end, vouched bool) {
	rows, err := h.cache.DeclaredHashesForPath(ctx,
		req.CanonicalScheme, req.CanonicalHost, req.Path)
	switch {
	case err != nil:
		h.logger.Warn("package_hash_prefetch_lookup_failed",
			"err", err,
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
		)
	case len(distinctDeclared(rows)) >= 2:
		h.logger.Error("package_hash_conflict",
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
			"fetched", false,
			"declared", declaredAttrs(rows),
		)
		return sfResult{err: ErrPackageHashConflict}, true, false
	case len(rows) > 0:
		return sfResult{}, false, true
	}
	h.logUnvouchedRefused(req, count)
	return sfResult{err: ErrUnvouchedDebRefused}, true, false
}

// strictAfterDownload is strict mode's decision for a downloaded .deb no
// current snapshot vouches for, in two cases: prefetchCheck could not read
// the vouching hashes (final review R4 #2), or it found the .deb vouched
// and the vouching is gone after the download — the snapshot retired, or
// displaced by one that does not list the .deb, while it downloaded
// (ruling HD-6). It is the decision prefetchCheck makes, on runFetch's read
// after the download — the attempt ends (end, with res) refused, or
// errUnvouchedRetryable while a signed adoption is in flight on the host
// (serveCacheMiss waits and retries the miss once; the retry checks before
// its download again). Where strict mode would not refuse an unvouched
// .deb, the downloaded one is served unchecked, as before.
//
// AIDEV-NOTE: no second look here (prefetchRecheck, R1 #2): the
// race it closes — an adoption committing and ending between the lookup
// and the in-flight check — would need the read before the download to
// have failed too, or (HD-6) the vouching it found to have ended during
// the download; its cost is one refusal, Retry-After 60. A failure of
// both reads fails open: the post-download read's WARN path serves. So
// does a failed post-download read after one before it that found the
// .deb vouched: HD-6 decides a read after the download that finds no
// row, not one that fails.
func (h *Handler) strictAfterDownload(ctx context.Context, req *proxy.Request) (res sfResult, end bool) {
	switch sm, snapID, count := h.classifyStrictMode(ctx,
		req.CanonicalScheme, req.CanonicalHost); sm {
	case strictRefuse:
		if h.adoptions != nil && h.adoptions.AdoptionsInFlight(req.CanonicalHost) {
			return sfResult{err: errUnvouchedRetryable, snapshotCount: count}, true
		}
		h.logUnvouchedRefused(req, count)
		return sfResult{err: ErrUnvouchedDebRefused}, true
	case strictPassthrough:
		h.logUnvouchedPassthrough(req.CanonicalHost, req.Path, snapID)
	}
	return sfResult{}, false
}

// inReleaseSuffix is the path suffix that identifies the InRelease
// file under a suite path (anchorStart's anchor test).
const inReleaseSuffix = "/InRelease"

// releaseSuffix is the detached form's anchor under a suite path; spec C8
// holds it like InRelease (and never Release.gpg).
const releaseSuffix = "/Release"

// respondError maps a fetch error to an HTTP response.
//
// SPEC §6.6: allowlist + deny CIDR rejections → 403.
// SPEC §6.4: upstream unreachable on a miss → HIT-STALE if eligible,
// otherwise 502 + Retry-After (30s for metadata, 60s for blobs).
// Upstream 4xx (e.g. apt probing for an index variant that does not
// exist) → passthrough. Any other failure → 502.
func (h *Handler) respondError(w http.ResponseWriter, r *http.Request, req *proxy.Request, res sfResult, start time.Time) {
	err := res.err
	if errors.Is(err, cache.ErrMetadataChanged) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "repository changed during download; retry", http.StatusServiceUnavailable)
		h.logRequest(r, req.CanonicalHost, req.Path, "bad_gateway", http.StatusServiceUnavailable, 0, true, res.status, start)
		return
	}
	if res.status > 0 {
		w.Header().Set(hdrXUpstreamStat, strconv.Itoa(res.status))
	}

	switch {
	case errors.Is(err, fetch.ErrHostNotAllowed):
		// Pre-flight allowlist rejection — no dial happened. Match
		// the convention used by the handler-level pre-flight host
		// check at line 192 (fetchAttempted=false): operators reading
		// audit logs see "no upstream attempt" presence-of-field for
		// every host-rejected request, regardless of which layer
		// fired the rejection.
		http.Error(w, "forbidden", http.StatusForbidden)
		h.logRequest(r, req.CanonicalHost, req.Path, "forbidden", http.StatusForbidden, 0, false, 0, start)
		return
	case errors.Is(err, fetch.ErrTargetDenied):
		// Deny-CIDR rejection fires *during* the dial — DNS resolved,
		// connect attempted, dialer rejected the post-resolution IP.
		// fetchAttempted=true so operators can distinguish this from
		// the pre-flight host rejection above.
		http.Error(w, "forbidden", http.StatusForbidden)
		h.logRequest(r, req.CanonicalHost, req.Path, "forbidden", http.StatusForbidden, 0, true, res.status, start)
		return
	case errors.Is(err, fetch.ErrUpstreamStatus):
		// SPEC §6.4: upstream 4xx is a "client said no" passthrough
		// (apt probes for index variants the archive does not
		// publish — 404 must reach the client so apt moves on).
		// StatusError.Is(ErrUpstreamStatus) is now narrowed to 4xx,
		// so 5xx exhaustion routes to ErrUpstreamServerError below
		// instead of falling through this case.
		//
		// In a client_auth scope a 401/403 carries upstream's
		// WWW-Authenticate (serveCacheMiss leaves res.wwwAuthenticate empty
		// outside one), as the client check's refusal does. Nothing is
		// deleted or marked: in a scope a refusal means "this client may
		// not", not "the file is gone".
		if res.status == http.StatusUnauthorized || res.status == http.StatusForbidden {
			for _, v := range res.wwwAuthenticate {
				w.Header().Add("WWW-Authenticate", v)
			}
		}
		http.Error(w, fmt.Sprintf("upstream status %d", res.status), res.status)
		h.logRequest(r, req.CanonicalHost, req.Path, "upstream_status", res.status, 0, true, res.status, start)
		return
	case errors.Is(err, fetch.ErrUpstreamUnavailable),
		errors.Is(err, fetch.ErrUpstreamServerError),
		errors.Is(err, context.DeadlineExceeded):
		h.respondUpstreamUnreachable(w, r, req, res.status, start)
		return
	case errors.Is(err, fetch.ErrCacheWriteFailed):
		// SPEC §11 row 14: a cache-side write failure (disk full, I/O
		// error) is operationally distinct from an upstream outage —
		// re-fetch will fail identically until the disk is healed. Log
		// loudly so the operator sees the actual condition rather than
		// chasing a phantom upstream issue, and emit the same 502 +
		// Retry-After the upstream-down path uses (the client behavior
		// is the same; only the server-side signal differs).
		h.logger.Error("cache write failed",
			"err", err,
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
		)
		w.Header().Set("Retry-After", retryAfterForRequest(req))
		http.Error(w, "bad gateway", http.StatusBadGateway)
		h.logRequest(r, req.CanonicalHost, req.Path, "cache_write_failed", http.StatusBadGateway, 0, true, res.status, start)
		return
	case errors.Is(err, ErrPackageHashMismatch):
		// SPEC2 §6.2: fetched .deb bytes disagree with the snapshot's
		// declared hash. 502 + Retry-After: 60. The detailed
		// hash_validation_failure log line was already emitted in
		// runFetch where the declared/observed pair is in scope.
		w.Header().Set("Retry-After", "60")
		http.Error(w, "package hash mismatch", http.StatusBadGateway)
		h.logRequest(r, req.CanonicalHost, req.Path, "package_hash_mismatch", http.StatusBadGateway, 0, true, res.status, start)
		return
	case errors.Is(err, ErrPackageHashConflict):
		// SPEC2 §6.1 step 6 / §6.2: snapshots disagree. 502 + Retry-After: 60.
		w.Header().Set("Retry-After", "60")
		http.Error(w, "package hash conflict", http.StatusBadGateway)
		h.logRequest(r, req.CanonicalHost, req.Path, "package_hash_conflict", http.StatusBadGateway, 0, true, res.status, start)
		return
	case errors.Is(err, ErrSnapshotMemberMismatch):
		// SPEC2 §6.2 metadata recovery hash mismatch: re-fetched bytes
		// don't match the snapshot's declared hash. Upstream rolled
		// forward; the next adoption flips us forward. 502 + Retry-After: 30
		// (local-fault category, same shape as writeFailClosed).
		w.Header().Set("Retry-After", "30")
		http.Error(w, "snapshot member hash mismatch", http.StatusBadGateway)
		h.logRequest(r, req.CanonicalHost, req.Path, "snapshot_member_refetch_mismatch", http.StatusBadGateway, 0, true, res.status, start)
		return
	case errors.Is(err, ErrUpstreamNoContent):
		// The ruling of 2026-11-05: a 204 for a package file is an
		// upstream error. 502 + Retry-After like any other bad upstream
		// answer; the request line's upstream_status (204) says why, so
		// no "unclassified fetch error" ERROR is logged.
		w.Header().Set("Retry-After", retryAfterForRequest(req))
		http.Error(w, "bad gateway", http.StatusBadGateway)
		h.logRequest(r, req.CanonicalHost, req.Path, "bad_gateway", http.StatusBadGateway, 0, true, res.status, start)
		return
	case errors.Is(err, ErrUnvouchedDebRefused):
		// SPEC3 §6.1 / §6.2 strict mode: refuse-with-Retry-After:60
		// matches the conflict-case shape; outcome
		// "unvouched_deb_refused" pivots in the per-request line. The
		// detailed log was already emitted in runFetch where the
		// strict-mode predicate fired. A refusal decided after a download
		// (strictAfterDownload) carries its upstream status.
		w.Header().Set("Retry-After", "60")
		http.Error(w, "unvouched .deb refused (strict mode)", http.StatusBadGateway)
		h.logRequest(r, req.CanonicalHost, req.Path, "unvouched_deb_refused", http.StatusBadGateway, 0, res.status > 0, res.status, start)
		return
	case errors.Is(err, fetch.ErrInvalidURL):
		// URL parse / scheme / host-mismatch failure — fired before
		// any network I/O. fetchAttempted=false (no upstream dial
		// occurred). HIT-STALE would mask the real config bug; fail
		// loud with 502 so the operator sees the malformed URL.
		w.Header().Set("Retry-After", retryAfterForRequest(req))
		http.Error(w, "bad gateway", http.StatusBadGateway)
		h.logRequest(r, req.CanonicalHost, req.Path, "bad_gateway", http.StatusBadGateway, 0, false, 0, start)
		return
	case errors.Is(err, fetch.ErrRedirectBlocked):
		// Upstream emitted a 3xx that we refuse to follow. A response
		// *was* received (the 3xx) — fetchAttempted=true with the
		// upstream's redirect status preserved by fetch.doAttempt's
		// StatusError-wrap. HIT-STALE would mask an upstream that
		// moved; fail loud so the operator configures a Remap rule.
		w.Header().Set("Retry-After", retryAfterForRequest(req))
		http.Error(w, "bad gateway", http.StatusBadGateway)
		h.logRequest(r, req.CanonicalHost, req.Path, "bad_gateway", http.StatusBadGateway, 0, true, res.status, start)
		return
	case errors.Is(err, context.Canceled):
		// Client almost certainly disconnected. 499 is non-standard;
		// 503 with Retry-After is the closest sensible response.
		w.Header().Set("Retry-After", "5")
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		h.logRequest(r, req.CanonicalHost, req.Path, "client_canceled", http.StatusServiceUnavailable, 0, true, res.status, start)
		return
	default:
		w.Header().Set("Retry-After", retryAfterForRequest(req))
		http.Error(w, "bad gateway", http.StatusBadGateway)
		h.logger.Error("unclassified fetch error",
			"err", err,
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
		)
		h.logRequest(r, req.CanonicalHost, req.Path, "bad_gateway", http.StatusBadGateway, 0, true, res.status, start)
		return
	}
}

// respondUpstreamUnreachable resolves a "couldn't talk to upstream" error.
// SPEC §6.4: when policy allows AND the request is for metadata, or for a
// file whose hit is checked with upstream (revalidate_file.go), serve a
// stale cached copy with X-Cache: HIT-STALE; otherwise 502 with the
// SPEC-mandated Retry-After (30s for metadata, 60s for blobs — apt
// retries metadata aggressively, so a longer cool-off on blobs spreads
// the load when upstream comes back).
func (h *Handler) respondUpstreamUnreachable(w http.ResponseWriter, r *http.Request, req *proxy.Request, upstreamStatus int, start time.Time) {
	if h.tryServeStale(w, r, req, upstreamStatus, start) {
		return
	}
	h.writeBadGateway(w, r, req, "bad_gateway", upstreamStatus, start)
}

// writeBadGateway is the answer to "upstream could not be asked" without a
// stale serve: 502 with the SPEC §6.4 Retry-After, logged as outcome with
// upstreamStatus (a fetch, or a client check, was attempted). The client
// check (client_auth.go) uses it directly: a check that failed must never
// serve a cached copy.
func (h *Handler) writeBadGateway(w http.ResponseWriter, r *http.Request, req *proxy.Request, outcome string, upstreamStatus int, start time.Time) {
	w.Header().Set("Retry-After", retryAfterForRequest(req))
	http.Error(w, "bad gateway", http.StatusBadGateway)
	h.logRequest(r, req.CanonicalHost, req.Path, outcome, http.StatusBadGateway, 0, true, upstreamStatus, start)
}

// tryServeStale serves the cached blob for req with X-Cache: HIT-STALE
// when one is available, returning true if it wrote the response.
//
// SPEC §6.4 + §8: metadata is stale-eligible, and so is a file whose
// hit is checked with upstream (proxy.Request.Revalidate,
// revalidate_file.go): the check that failed was the only reason its
// cached copy was not served. .deb fetches are not (apt verifies index
// hashes against InRelease, so a hash-mismatched .deb would reach the
// client and fail loudly — better to 502 and let apt retry). Returns
// false on any error or missing prerequisite (no row, no blob, blob
// open/stat fails) so the caller falls through to 502.
//
// Note: for metadata, tryServeStale runs after the singleflight fetch
// returned an error, which means tryCacheHit was already consulted at
// request entry and either (a) returned false because the row was
// missing, or (b) returned false because the row pointed at a blob no
// longer on disk.
// Case (b) cannot recover here — the blob is still missing — so the
// only way this method actually serves is if a row+blob materialized
// between the two lookups (a benign race with a concurrent successful
// fetch under a different singleflight key, or an operator-restored
// blob). In Phase 2 this method becomes the centerpiece of "served from
// frozen consistent set during freshness divergence."
func (h *Handler) tryServeStale(w http.ResponseWriter, r *http.Request, req *proxy.Request, upstreamStatus int, start time.Time) bool {
	if !req.IsMetadata && !req.Revalidate {
		return false
	}
	if !h.serve.ServeStaleWhenUpstreamDown {
		return false
	}
	row, err := h.cache.LookupURL(r.Context(), req.CanonicalScheme, req.CanonicalHost, req.Path)
	if err != nil || row.BlobHash == nil || *row.BlobHash == "" {
		return false
	}
	hash := *row.BlobHash
	exists, err := h.cache.BlobExists(hash)
	if err != nil || !exists {
		return false
	}
	f, err := os.Open(h.cache.BlobPath(hash))
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	_, err = f.Stat()
	if err != nil {
		return false
	}

	w.Header().Set(hdrXCache, cacheHitStale)
	if row.LastFetchedAt != nil {
		age := wallclock.Unix() - *row.LastFetchedAt
		if age < 0 {
			age = 0
		}
		w.Header().Set(hdrXCacheAge, strconv.FormatInt(age, 10))
	}

	cw := &countingWriter{ResponseWriter: w}
	h.serveContent(cw, r, req, hash, urlLastModified(row), f)
	// Spec C3: a stale anchor serve records client interest too. Whether
	// the suite has a row is not known here; TouchSuite is UPDATE-only, so
	// an untracked suite costs one no-op write per stale serve.
	stale := &suiteReq{key: suiteKeyOf(req), file: aptpath.ClassifySuiteFile(req.SuitePath, req.Path), tracked: true}
	// A file whose upstream check failed (revalidate_file.go) was requested
	// like any hit, and its row is touched: before the check existed every
	// such request was a hit that touched it, and without the touch an
	// upstream outage longer than gc.url_path_ttl would have GC reap a file
	// clients still ask for. Stale metadata keeps what it did (the suite's
	// touch only).
	if suites := servedSuite(stale, cw.statusCode()); req.Revalidate || suites != nil {
		go h.touchAsync(req, req.Revalidate, suites)
	}

	if h.serve.LogStaleServes {
		h.logger.Info("stale_serve",
			"canonical_host", req.CanonicalHost,
			"path", req.Path,
			"blob_hash", hash,
		)
	}
	h.logRequest(r, req.CanonicalHost, req.Path, "hit_stale", cw.statusCode(), cw.bytes, true, upstreamStatus, start)
	return true
}

// retryAfterForRequest returns the SPEC §6.4 Retry-After value: 30s for
// metadata, 60s for everything else. The differentiation matters because
// apt retries metadata fetches with much shorter delays than blob
// fetches, so a single Retry-After value either hammers the cache during
// metadata recovery or wastes minutes of clock time on a transient blob
// failure.
func retryAfterForRequest(req *proxy.Request) string {
	if req.IsMetadata {
		return "30"
	}
	return "60"
}

// packageValidation carries the SPEC6_5 §2.3 validated_hash +
// package_name signal from a hash-validation site (hit-path
// checkPackageHash or miss-path post-fetch dispatch) back to logRequest,
// and spec C8's snapshot provenance flag (SnapshotDisplaced) from
// trySnapshotHit.
//
// Validated is true iff the served bytes were matched against a
// package_hash row's declared SHA256. PackageName is the matching row's
// Phase 3 v3 package_name column — empty when the row has no package
// name (pdiff patches, legacy pre-v3 rows). The zero value
// (`packageValidation{}`) means "no validation occurred for this
// request, served from no displaced snapshot" and emits none of the
// three fields.
type packageValidation struct {
	Validated   bool
	PackageName string

	// SnapshotDisplaced marks a spec C8 retained by-hash serve (from a
	// displaced snapshot); logged as snapshot_displaced=true.
	SnapshotDisplaced bool

	// Suites are the suite paths whose current snapshots vouched the
	// served bytes (spec C3: a vouched .deb serve touches them). Not
	// logged.
	Suites []string
}

// logRequest emits the per-request slog line. SPEC §10.
//
// Pure delegation to logRequestWithValidation — the caller has no §2.3
// validation signal to surface (e.g. method_not_allowed, bad_request,
// allowlist refusals). Most call sites use this form.
func (h *Handler) logRequest(r *http.Request, canonHost, path, outcome string, status int, bytesWritten int64, fetchAttempted bool, upstreamStatus int, start time.Time) {
	h.logRequestWithValidation(r, canonHost, path, outcome, status, bytesWritten, fetchAttempted, upstreamStatus, start, packageValidation{})
}

// logRequestWithValidation is the SPEC6_5 §2.3 variant: also emits
// validated_hash + package_name when the caller's validation argument
// indicates a hash-validated serve, snapshot_displaced for a spec C8
// retained by-hash serve, and flip_held_ms (from the request context)
// for an anchor request that waited in a flip hold. Fields are emitted
// only when meaningful — the false / empty / zero cases are omitted to
// match the existing field-presence-as-signal pattern (`mitm`,
// `upstream_status`).
//
// AIDEV-NOTE: never log r.RequestURI directly — proxy-form requests can
// (in principle) carry userinfo like http://user:pass@host/path. The
// parser rejects userinfo before it reaches the success path, but the
// 400/405 log calls fire before the parser has run, so we route the
// URL through urlForLog which strips userinfo unconditionally.
//
// SPEC §10: upstream_status is logged "when a fetch was attempted",
// including 0 when no upstream response arrived (timeout, connection
// refused, dial denied). Field presence is the operator's signal for
// "did this request reach upstream"; the value distinguishes "got a
// response" (status code) from "fetch attempted but no response" (0).
// Use fetchAttempted=false only on pre-fetch outcomes (hit, 400, 405,
// pre-fetch allowlist 403); use true for every miss-path outcome,
// including HIT-STALE (which fired after a fetch failed).
func (h *Handler) logRequestWithValidation(r *http.Request, canonHost, path, outcome string, status int, bytesWritten int64, fetchAttempted bool, upstreamStatus int, start time.Time, validation packageValidation) {
	duration := time.Since(start)
	addr := clientaddr.FromRequest(r)
	attrs := []any{
		"method", r.Method,
		"url", urlForLog(r),
		"canonical_host", canonHost,
		"path", path,
		"outcome", outcome,
		"status", status,
		"bytes_sent", bytesWritten,
		"duration_ms", duration.Milliseconds(),
		"client_addr", addr.Client,
	}
	if addr.Client != addr.Peer {
		attrs = append(attrs, "peer_addr", addr.Peer)
	}
	// SPEC6_5 §2.3: per-request path_class + architecture fields.
	// Empty path (the pre-canonicalize bad_request / method_not_allowed
	// outcomes) skips both — neither field is meaningful before the
	// path is parsed.
	if path != "" {
		attrs = append(attrs,
			"path_class", classifyPath(path),
		)
		if arch := archFromPath(path); arch != "" {
			attrs = append(attrs, "architecture", arch)
		}
	}
	// SPEC6_5 §2.3: validated_hash is a bool — true iff the served
	// bytes matched a package_hash row's declared SHA256. Emitted only
	// when true so absence == "not validated" (matching the mitm
	// field's presence-as-signal style); operators alarm on
	// acu_serve_hash_validated_total{outcome=mismatch} for the
	// negative case rather than false-valued log lines.
	if validation.Validated {
		attrs = append(attrs, "validated_hash", true)
		// package_name is documented (docs/log-fields.md) as gated on
		// validated_hash=true; the Validated guard here enforces the
		// invariant in code rather than only by call-site convention.
		if validation.PackageName != "" {
			attrs = append(attrs, "package_name", validation.PackageName)
		}
	}
	// Spec C8: snapshot_displaced marks a retained by-hash serve (from a
	// displaced snapshot, which X-Cache-Snapshot names); emitted only when
	// true.
	if validation.SnapshotDisplaced {
		attrs = append(attrs, "snapshot_displaced", true)
	}
	// Spec C8: flip_held_ms is how long an anchor request waited in a flip
	// hold (it is part of duration_ms); emitted only when positive.
	if held, _ := r.Context().Value(flipHeldKey{}).(time.Duration); held.Milliseconds() > 0 {
		attrs = append(attrs, "flip_held_ms", held.Milliseconds())
	}
	if fetchAttempted {
		attrs = append(attrs, "upstream_status", upstreamStatus)
	}
	// An anchor request's line says which snapshot was served, how long
	// ago upstream was last asked, whether the cache knew of newer content
	// it had not published, and what request-time revalidation did
	// (revalidate.go). Each field only when it says something.
	attrs = append(attrs, anchorLogAttrs(r.Context())...)
	// A request in a client_auth scope says how its client check ended
	// (client_auth.go): auth_check = allowed, denied or failed.
	attrs = append(attrs, authCheckLogAttrs(r.Context())...)
	// SPEC6 §6.2.1 / §10.1: when the synthetic *http.Request was
	// dispatched by the CONNECT pipeline, mark the request log line
	// so operators can grep for MITM-tunneled requests. A plain
	// (non-MITM) request never carries the marker.
	if proxy.IsMITMContext(r.Context()) {
		attrs = append(attrs, "mitm", true)
	}
	h.logger.Info("request", attrs...)

	// SPEC5 §10.4.1: every logRequest emit drives one observation
	// of each request-path metric. Pre-host outcomes
	// (method_not_allowed, bad_request) carry host="" — the empty
	// string is a stable label value, NOT a missing label.
	requestsTotal.Inc(outcome, canonHost)
	requestDurationSeconds.Observe(duration.Seconds(), outcome, canonHost)
	responseBytes.Observe(float64(bytesWritten), outcome, canonHost)
}

// urlForLog returns a sanitized representation of the request URL
// suitable for inclusion in a log line. Userinfo (which Go's
// http.Server faithfully parses out of an absolute-form request line,
// as well as credentials embedded in the `http://HTTPS///user:pass@host`
// magic form) is stripped — never leak credentials into
// operator-readable output.
func urlForLog(r *http.Request) string {
	u := r.URL
	if u == nil {
		// Defensive: net/http always populates r.URL, but if a future
		// caller hands us a hand-built request without one, parse
		// RequestURI so credentials are still redacted.
		parsed, err := url.Parse(r.RequestURI)
		if err != nil {
			return ""
		}
		u = parsed
	}
	needsCopy := u.User != nil
	redactedPath, pathChanged := redactHTTPSMagicPath(u)
	if !needsCopy && !pathChanged {
		return u.String()
	}
	cp := *u
	cp.User = nil
	if pathChanged {
		cp.Path = redactedPath
		cp.RawPath = ""
	}
	return cp.String()
}

// redactHTTPSMagicPath strips any userinfo (`...@`) from the authority
// segment of an `http(s)://HTTPS///<authority>/<path>` URL. Returns the
// sanitized decoded path and true if credentials were removed.
func redactHTTPSMagicPath(u *url.URL) (string, bool) {
	if !strings.EqualFold(u.Hostname(), "HTTPS") {
		return "", false
	}
	// Prefer RawPath when present so percent-encoded slashes in userinfo
	// (e.g. `HTTPS///user%2Fpass:secret@host/path`) cannot split the
	// authority early and leave credentials in the path remainder.
	if rest, ok := trimMagicPrefix(u.RawPath); ok {
		rawAuth := rest
		rawSuffix := ""
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			rawAuth = rest[:slash]
			rawSuffix = rest[slash:]
		}
		decodedAuth, err := url.PathUnescape(rawAuth)
		if err != nil {
			decodedAuth = rawAuth
		}
		if at := strings.LastIndexByte(decodedAuth, '@'); at >= 0 {
			decodedSuffix, err := url.PathUnescape(rawSuffix)
			if err != nil {
				decodedSuffix = rawSuffix
			}
			return "///" + decodedAuth[at+1:] + decodedSuffix, true
		}
		return "", false
	}
	if !strings.HasPrefix(u.Path, "///") {
		return "", false
	}
	rest := strings.TrimPrefix(u.Path, "///")
	auth := rest
	suffix := ""
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		auth = rest[:slash]
		suffix = rest[slash:]
	}
	at := strings.LastIndexByte(auth, '@')
	if at < 0 {
		return "", false
	}
	return "///" + auth[at+1:] + suffix, true
}

func trimMagicPrefix(raw string) (string, bool) {
	s := raw
	for range 3 {
		switch {
		case strings.HasPrefix(s, "/"):
			s = s[1:]
		case len(s) >= 3 && s[0] == '%' && s[1] == '2' && (s[2] == 'F' || s[2] == 'f'):
			s = s[3:]
		default:
			return "", false
		}
	}
	return s, true
}

// pathClassPdiffPatchRE matches the SPEC6_5 §6.1 pdiff-patch shape: a
// path component containing Packages.diff/ or Sources.diff/ followed
// by a digit/dot/dash filename ending in `.gz`. Loose by design —
// historical apt-ftparchive variants name patches differently
// (e.g. 2026-05-09-1234.56.gz vs older yyyy-mm-dd.gz forms).
var pathClassPdiffPatchRE = regexp.MustCompile(`(?:Packages|Sources)\.diff/[0-9.-]+\.gz$`)

// pathClassMetadataRE matches the SPEC6_5 §6.1 metadata-file shape:
// any of Release / InRelease / Release.gpg, Packages*, Sources*, the
// Index leaf of a pdiff directory, Contents-* (compressed or not),
// or Translation-* under i18n. Members of /dists/<suite>/.
var pathClassMetadataRE = regexp.MustCompile(`(?:^|/)(?:` +
	`Release(?:\.gpg)?|InRelease|` +
	`Packages(?:\.(?:gz|xz|bz2))?|` +
	`Sources(?:\.(?:gz|xz|bz2))?|` +
	`(?:Packages|Sources)\.diff/Index|` +
	`Contents-[a-z0-9]+(?:\.(?:gz|xz|bz2))?|` +
	`Translation-[A-Za-z0-9_]+(?:\.(?:gz|xz|bz2))?` +
	`)$`)

// pathClassBinaryArchRE extracts the binary-<arch> segment from a
// .deb / .udeb path so the §2.3 architecture log field can be
// populated without a package_hash lookup.
var pathClassBinaryArchRE = regexp.MustCompile(`(?:^|/)binary-([a-z][a-z0-9]*)/`)

// classifyPath maps a request path to the SPEC6_5 §6.1 / §2.3 path-
// class enum. The enum drives the per-request log line's path_class
// field (§2.3) and the §10.3 acu_serve_hash_validated_total{path_class}
// metric label. Pure-text predicate — no IO, no allocation beyond the
// regexp match.
//
// AIDEV-NOTE: order matters. .deb / .udeb / .dsc are checked before
// the pdiff/metadata regexes because a path like
// "main/binary-amd64/foo_1.deb" would otherwise be ambiguous with the
// metadata Packages-shape (it isn't, but defensive ordering keeps the
// hot path out of the regex engine).
func classifyPath(p string) string {
	switch {
	case strings.HasSuffix(p, ".deb"):
		return "binary_deb"
	case strings.HasSuffix(p, ".udeb"):
		return "binary_udeb"
	case strings.HasSuffix(p, ".dsc"):
		return "source_dsc"
	case strings.HasSuffix(p, ".tar.gz"),
		strings.HasSuffix(p, ".tar.xz"),
		strings.HasSuffix(p, ".tar.bz2"),
		strings.HasSuffix(p, ".diff.gz"):
		return "source_tarball"
	case strings.HasSuffix(p, "/Packages.diff/Index"),
		strings.HasSuffix(p, "/Sources.diff/Index"):
		return "pdiff_index"
	case pathClassPdiffPatchRE.MatchString(p):
		return "pdiff_patch"
	case pathClassMetadataRE.MatchString(p):
		return "metadata"
	default:
		return "other"
	}
}

// archFromPath extracts the architecture tag for the SPEC6_5 §2.3
// architecture log field. binary_*/pdiff_patch paths under
// /binary-<arch>/ yield the arch; source artifact paths (.dsc,
// source tarballs, .diff.gz) and any path containing /source/
// yield "source"; everything else yields "" (omitted from the log
// line by slog's empty-attr handling).
//
// Pool-layout source artifacts (e.g. pool/main/b/bash/bash_5.1-2.dsc)
// do NOT pass through /source/ in the path, so the suffix-based
// branch is load-bearing for the dominant case.
func archFromPath(p string) string {
	if m := pathClassBinaryArchRE.FindStringSubmatch(p); m != nil {
		return m[1]
	}
	switch classifyPath(p) {
	case "source_dsc", "source_tarball":
		return "source"
	}
	if strings.Contains(p, "/source/") {
		return "source"
	}
	return ""
}

// indexTargetPathRE matches the apt IndexTarget shapes whose absence
// from an adopted snapshot hard-fails `apt update`: a per-arch Packages
// or per-component Sources file, with any (or no) compression codec. It
// deliberately EXCLUDES by-hash, the Packages.diff/Index pdiff manifest,
// and Release files — those have apt-side fallbacks, so a 404 on them is
// not on its own "apt update is broken."
//
// AIDEV-NOTE: keep in lockstep with internal/freshness indexTargetGroupRE
// and flatIndexTargetGroupRE (the adoption-side group keys). They live in
// different packages on purpose (no import edge), but they describe the
// SAME surface — the files apt installs from — in two layouts, and the
// layout rule (spec C5: the root shapes count only for a flat suite,
// aptpath.IsFlatSuitePath) is the same on both sides. Widen/narrow them
// together.
var indexTargetPathRE = regexp.MustCompile(
	`(?:^|/)(?:binary-[a-z][a-z0-9]*/Packages|source/Sources)(?:\.[a-z0-9]+)?$`)

// flatIndexTargetPathRE is indexTargetPathRE for a flat suite: its root
// Packages* / Sources* (spec C5), which the handler sees as bare
// suite-relative member paths ("Packages.gz"). No pdiff Index, as above.
var flatIndexTargetPathRE = regexp.MustCompile(`^(?:Packages|Sources)(?:\.[a-z0-9]+)?$`)

// isIndexTargetPath reports whether a suite-relative member path of
// suitePath is an apt IndexTarget (see indexTargetPathRE; layout-aware,
// spec C5: a flat suite's are its root Packages*/Sources* only, and a
// root Packages under a dists suite is none). The handler increments a
// dedicated counter and emits an alertable WARN when it serves an
// authoritative "not in snapshot" 404 for one of these — the direct,
// cause-agnostic signal that a client's `apt update` is broken against
// the current snapshot (the 2026-06-14 binary-all incident's symptom).
func isIndexTargetPath(suitePath, p string) bool {
	if aptpath.IsFlatSuitePath(suitePath) {
		return flatIndexTargetPathRE.MatchString(p)
	}
	return indexTargetPathRE.MatchString(p)
}

// indexTargetArch is the architecture label of an IndexTarget member path
// of suitePath for the snapshot_index_target_404 alert (the flat arch
// labels of plan design note 4): a flat suite's root Packages carries
// every architecture (the pseudo-arch "all"), its root Sources is
// "source"; any other path takes archFromPath's label.
func indexTargetArch(suitePath, p string) string {
	if aptpath.IsFlatSuitePath(suitePath) {
		if strings.HasPrefix(p, "Sources") {
			return "source"
		}
		return "all"
	}
	return archFromPath(p)
}

// knownArchLabels bounds the cardinality of the
// acu_serve_snapshot_index_target_404_total{architecture} series. The
// 404-path architecture is derived from a CLIENT-controlled path, so an
// adversary could request binary-<random>/Packages under an adopted suite
// to mint unbounded label values and crowd out legitimate ones against the
// metric's series cap. Real dpkg architectures are a small, slowly-changing
// set; anything outside it buckets to "other" (see boundedArchLabel). The
// WARN log keeps the raw path for diagnosis — only the metric label is
// bucketed.
var knownArchLabels = map[string]struct{}{
	"all": {}, "source": {}, "amd64": {}, "i386": {}, "arm64": {},
	"armhf": {}, "armel": {}, "ppc64el": {}, "s390x": {}, "riscv64": {},
	"mips64el": {}, "mipsel": {}, "powerpc": {}, "x32": {},
}

// boundedArchLabel returns arch if it is a recognized dpkg architecture,
// else "other" — keeping the served-404 metric's label cardinality bounded
// regardless of client-forged paths.
func boundedArchLabel(arch string) string {
	if _, ok := knownArchLabels[arch]; ok {
		return arch
	}
	return "other"
}

// isDebPath reports whether req.Path looks like a binary `.deb`
// request (extension match on the basename). SPEC3 §6.1 is explicitly
// .deb-only — strict mode must not refuse .udeb, .dsc, .tar.xz source
// tarballs, or any other non-.deb non-metadata fetches the proxy
// happens to handle. Refusing those would be a regression: source
// fetches and udebs are legitimate apt traffic that fall outside
// package_hash by design.
func isDebPath(p string) bool {
	return strings.HasSuffix(p, ".deb")
}

// strictModeRefusal classifies an unvouched .deb GET against the SPEC3
// §6.1 predicate. The first three return modes correspond directly to the
// three branches in the spec:
//
//   - strictRefuse: refuseUnvouchedDebs is on AND adoption.enabled is
//     true AND every current snapshot on the host has
//     package_coverage_complete = 1. The handler 502s with
//     Retry-After: 60 and emits unvouched_deb_refused.
//   - strictPassthrough: refuseUnvouchedDebs is on AND adoption.enabled
//     is true AND at least one current snapshot has
//     package_coverage_complete = 0. The handler falls through to the
//     usual trust-upstream serve and emits
//     unvouched_deb_passthrough_no_coverage at most once per (host,
//     path, hour).
//   - strictInactive: any of (refuseUnvouchedDebs is off, adoption.enabled
//     is false, host has no current snapshots, or a DB error). The
//     handler proceeds with Phase 1 / Phase 2 behavior unchanged.
//   - strictCanceled (phase E final fix wave): the lookup failed because
//     the request's context ended; the hit path answers client_canceled
//     (503) instead of failing open.
//
// classifyStrictMode is the test seam — it returns the category and
// the identifying snapshot id (for the passthrough log line) without
// performing IO beyond the cache lookup. The caller emits the
// associated log lines and writes the response.
type strictModeOutcome int

const (
	strictInactive strictModeOutcome = iota
	strictRefuse
	strictPassthrough
	// strictCanceled: the coverage lookup failed because the request's
	// context ended — never a fail-open serve (FW-5 (a)). The miss path's
	// fetch, which needs the same context, fails on it anyway.
	strictCanceled
)

// classifyStrictMode runs the SPEC3 §6.1 predicate against a .deb
// request whose canonical (scheme, host, path) is currently unvouched
// (no row in package_hash for any current snapshot). Returns the
// outcome, the id of the first incomplete-coverage snapshot
// encountered (used in the strictPassthrough once-per-hour log line —
// 0 outside the strictPassthrough branch), and the count of current
// snapshots inspected (the value SPEC3 §10.2 names
// `current_snapshot_count` on the `unvouched_deb_refused` event; 0 on
// fail-open paths where no inspection occurred).
func (h *Handler) classifyStrictMode(ctx context.Context, scheme, host string) (strictModeOutcome, int64, int) {
	if !h.refuseUnvouchedDebs || !h.adoptionEnabled {
		return strictInactive, 0, 0
	}
	rows, err := h.cache.HostCurrentSnapshotsCoverage(ctx, scheme, host)
	if err != nil {
		// A lookup that failed because ctx ended (the client left, or
		// Drain cancelled a MITM tunnel's request) is no database fault
		// and must not fail open: strictCanceled, and the hit path answers
		// client_canceled (final fix wave FW-5 (a), final spec review M1).
		if ctx.Err() != nil {
			return strictCanceled, 0, 0
		}
		// SPEC3 §6.1 is silent on DB failures of this lookup. The
		// least-disruptive behavior is "fail open" — strict mode is
		// an opt-in tightening; a transient SQLite hiccup must not
		// turn into a global .deb refusal storm. Log at Warn so the
		// signal is visible (documented in configuration.md).
		h.logger.Warn("strict-mode coverage lookup failed",
			"err", err,
			"canonical_host", host,
		)
		return strictInactive, 0, 0
	}
	if len(rows) == 0 {
		// The host has no signed (inline or detached) current snapshot —
		// no adopted suite, or only unsigned ones, which vouch nothing —
		// so strict mode has no contract to uphold. Phase 1
		// trust-upstream regime.
		return strictInactive, 0, 0
	}
	count := len(rows)
	// Walk all current snapshots; refuse only when every one has
	// coverage_complete = 1. Surface the first incomplete-coverage
	// snapshot id for the passthrough log so an operator can pivot
	// to that snapshot's package_coverage_incomplete line.
	for _, sc := range rows {
		if !sc.PackageCoverageComplete {
			return strictPassthrough, sc.SnapshotID, count
		}
	}
	return strictRefuse, 0, count
}

// logUnvouchedPassthrough emits unvouched_deb_passthrough_no_coverage
// at most once per (host, path, hour) so steady incomplete-coverage
// traffic doesn't flood the journal. Operator-facing surface is
// "which host's coverage is incomplete?" not "every individual
// request."
func (h *Handler) logUnvouchedPassthrough(host, path string, snapshotID int64) {
	hourBucket := time.Now().Unix() / 3600
	key := host + "|" + path + "|" + strconv.FormatInt(hourBucket, 10)

	h.unvouchedPassthroughLogMu.Lock()
	_, seen := h.unvouchedPassthroughLog[key]
	if !seen {
		h.unvouchedPassthroughLog[key] = time.Now().Unix()
	}
	// Cheap eviction policy: if the map grows past 4096 entries, drop
	// any whose hour bucket is older than the current one. The cap is
	// huge for normal traffic — only a host with thousands of distinct
	// incomplete-coverage paths in one hour ever hits it — but
	// preserves the once-per-(host, path, hour) contract while
	// bounding memory.
	if len(h.unvouchedPassthroughLog) > 4096 {
		for k, v := range h.unvouchedPassthroughLog {
			if v/3600 < hourBucket {
				delete(h.unvouchedPassthroughLog, k)
			}
		}
	}
	h.unvouchedPassthroughLogMu.Unlock()

	if seen {
		return
	}
	h.logger.Info("unvouched_deb_passthrough_no_coverage",
		"canonical_host", host,
		"path", path,
		"incomplete_snapshot_id", snapshotID,
	)
	// AIDEV-NOTE: deliberately NOT incrementing acu_requests_total
	// here. The request still proceeds through the trust-upstream
	// serve path and reaches logRequest with its final outcome
	// (miss / hit / etc.). Emitting a passthrough_no_coverage tick
	// here would double-count one HTTP request and break the
	// invariant "sum across acu_requests_total outcomes = total
	// HTTP requests served." SPEC5 §10.4.1 lists this label in the
	// outcome enum, but the rate-limited journal Info — once per
	// (host, path, hour) — is the operator-facing surface; a
	// counter that mirrored it would not be 1:1 with requests
	// either. If a separate "passthrough events" counter is
	// desired in a future phase, add it under a distinct metric
	// name rather than under acu_requests_total.
}

// refuseUnvouchedDeb writes the SPEC3 §6.1 strict-mode 502 + Retry-After
// response and emits the per-request log line. Returns the
// (status, body) tuple the caller uses for ServeHTTP's logRequest.
func (h *Handler) refuseUnvouchedDeb(w http.ResponseWriter, host, path string, currentSnapshotCount int) (int, int64) {
	w.Header().Set("Retry-After", "60")
	http.Error(w, "unvouched .deb refused (strict mode)", http.StatusBadGateway)
	h.logger.Info("unvouched_deb_refused",
		"canonical_host", host,
		"path", path,
		"current_snapshot_count", currentSnapshotCount,
	)
	return http.StatusBadGateway, 0
}

// countingWriter wraps an http.ResponseWriter to track the response
// status code and total body bytes for log lines.
type countingWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (c *countingWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (c *countingWriter) WriteHeader(code int) {
	c.status = code
	c.ResponseWriter.WriteHeader(code)
}

func (c *countingWriter) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	n, err := c.ResponseWriter.Write(p)
	c.bytes += int64(n)
	return n, err
}

// statusCode returns the actual response code, defaulting to 200 if the
// handler never explicitly wrote a header (the io.Writer code path).
func (c *countingWriter) statusCode() int {
	if c.status == 0 {
		return http.StatusOK
	}
	return c.status
}
