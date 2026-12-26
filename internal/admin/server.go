// Package admin implements the SPEC5 Phase 5 admin HTTP listener:
// /metrics (Prometheus exposition), / (status page; HTML or JSON),
// /healthz (readiness probe), plus /reconcile and /forget maintenance.
// Optional HTTP Basic auth via htpasswd file applies to every endpoint.
//
// The package is constructed once by cmd/apt-cacher-ultra/main.go,
// before application listeners bind at the end of startup preparation.
// Graceful shutdown runs Server.Shutdown FIRST
// (SPEC5 §9.5) so a scrape mid-shutdown sees Connection: close
// rather than mid-write race against a closing DB.
//
// AIDEV-NOTE: the admin listener cannot import main, so cmd
// passes a BuildInfo value type into New(). Likewise, cache and gc
// packages are imported here only for their public APIs
// (LastRunSummary, ListSuitesWithAdoption, hostsem.Snapshot, etc.).
// No reverse imports.
package admin

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/acme"
	"github.com/linsomniac/apt-cacher-ultra/internal/cache"
	"github.com/linsomniac/apt-cacher-ultra/internal/config"
	"github.com/linsomniac/apt-cacher-ultra/internal/gc"
	"github.com/linsomniac/apt-cacher-ultra/internal/hostsem"
	"github.com/linsomniac/apt-cacher-ultra/internal/metrics"
	"github.com/linsomniac/apt-cacher-ultra/internal/observability"
	"github.com/linsomniac/apt-cacher-ultra/internal/servertls"
	"github.com/linsomniac/apt-cacher-ultra/internal/upstreamauth"
	"github.com/linsomniac/apt-cacher-ultra/internal/usage"
)

// BuildInfo carries the version information that cmd reads from
// main.Version (Makefile-injected via -ldflags) and
// runtime/debug.ReadBuildInfo(). The internal/admin package cannot
// import main directly (Go's internal/ rule), so cmd composes this
// struct at startup and passes it to New(). SPEC5 §10.4.7.
type BuildInfo struct {
	Version     string // "v0.x.y"; empty if not set by ldflags
	GoVersion   string // "go1.22.1"; from debug.ReadBuildInfo()
	VCSRevision string // commit SHA short or full; from debug.ReadBuildInfo()
}

// Config wires the admin listener to its dependencies. All fields
// are required; New returns an error on any nil dependency.
type Config struct {
	Usage     *usage.Collector // optional; production also collects with admin disabled
	TLS       *tls.Config
	ServerTLS func() map[string]servertls.Snapshot
	ACME      func() *acme.Status
	// HealthCheck is the daemon-wide readiness probe. Nil uses local checks.
	HealthCheck func(context.Context) string
	Cache       *cache.Cache
	GC          *gc.GC
	HostLimiter *hostsem.Sem
	Ring        *observability.Ring
	Registry    *metrics.Registry
	Logger      *slog.Logger
	BuildInfo   BuildInfo
	Admin       config.AdminConfig
	StartTime   time.Time

	// ProxyAddr / TLSAddr / AdminAddr surface the listener
	// addresses for the status page's "listeners" section. cmd
	// passes whatever it bound; admin does not bind these itself.
	ProxyAddr string
	TLSAddr   string // "" if TLS not configured
	AdminAddr string

	// TLSMITM provides the SPEC6 §10.4 status-page TLS MITM
	// snapshot. nil is treated as MITM disabled — the status page
	// emits the abbreviated `{"enabled": false}` JSON form and
	// skips the HTML section. Lives behind an interface so admin
	// does not import internal/proxy or internal/proxy/tlsmitm.
	TLSMITM TLSMITMProvider

	// UpstreamAuth is the [[upstream_auth]] rule set the daemon built once
	// and shares with the handler, the checker and the adopter. The status
	// lists its rules (never a credential) under `upstream_auth`; nil, or a
	// set without rules, omits the key.
	UpstreamAuth *upstreamauth.Set

	// AdoptionArchitectures echoes the operator's
	// [adoption].architectures setting onto the SPEC6_5 §2.4
	// repo_coverage.architectures_filter field. nil / empty slice
	// renders as `[]` in JSON. cmd/main passes whatever was loaded
	// from the config file; admin does not re-read the value.
	AdoptionArchitectures []string

	// AdoptionAcceptAnySigner echoes adoption.accept_any_signer onto
	// the status-page HTML wrapper so the template can render the
	// chip and the gpg_failed hint that tell operators the relaxation
	// is active. Inert when false (the default). Wire-contract JSON
	// does not expose this field directly — it is HTML-only — but the
	// underlying setting is also surfaced via the structured startup
	// log line.
	AdoptionAcceptAnySigner bool

	// Reconciler is OPTIONAL. When non-nil, POST /reconcile is enabled
	// and delegates to Reconciler.Reconcile. When nil, the endpoint
	// returns 501 Not Implemented. cmd wires the freshness Checker;
	// New does NOT reject a nil Reconciler.
	Reconciler Reconciler

	// Forgetter is OPTIONAL. When non-nil, POST /forget is enabled and
	// delegates to Forgetter.Forget (spec C9, D9). When nil, the endpoint
	// returns 501 Not Implemented. cmd wires the freshness Reaper; New
	// does NOT reject a nil Forgetter.
	Forgetter Forgetter

	// Keyring supplies the loaded GPG keyring inventory for the
	// status page's `keyring` section. nil is treated as "adoption
	// disabled or keyring not yet wired" — the section renders as
	// an empty list. Defined as an interface so admin does not
	// import internal/gpg.
	Keyring KeyringProvider

	// CheckBackoff is OPTIONAL: the scheduler's backoff after a streak
	// of failed checks (freshness.CheckBackoff, which cmd wires), for the
	// suites table's "checks failing ×k · backoff ends in …" (deferred
	// minor B-63). nil: the text is the count alone. A
	// function, not an import: admin does not import internal/freshness.
	CheckBackoff func(failCount int64) time.Duration
}

// Reconciler forces an in-place reconcile of one suite's current snapshot
// (SPEC6_8 on-demand recovery). nil → POST /reconcile returns 501. cmd
// wires the freshness Checker; the interface keeps admin from importing
// internal/freshness. Returns true when a reconcile was triggered;
// false when the suite is unknown / has no current snapshot, or another
// reconcile holds the suite lock (caller sees 409 Conflict).
type Reconciler interface {
	Reconcile(ctx context.Context, scheme, host, suitePath string) bool
}

// Forgetter deletes one suite as the reaper would, regardless of
// idleness, for POST /forget (spec C9, D9). nil → POST /forget returns
// 501. cmd wires the freshness Reaper; the interface keeps admin from
// importing internal/freshness. Forget's result has Deleted when the
// suite was forgotten, with the base's markers deleted and the rows that
// kept them (KeptBy, ruling PF-7); Deleted is false with a nil error when
// the suite is busy or unknown (the endpoint answers 409 for both: no
// existence oracle); an error is a database failure (500).
type Forgetter interface {
	Forget(ctx context.Context, scheme, host, suitePath string) (cache.ForgetResult, error)
}

// KeyringProvider returns the inventory of trusted-key entities loaded
// at startup, with source attribution (disk path or "embedded:<name>")
// so operators can debug "which key is this and where did it come from"
// from the admin status page alone.
type KeyringProvider interface {
	KeyringSnapshot() []KeyringEntrySnapshot
}

// KeyringEntrySnapshot is one loaded entity surfaced on the admin
// status page. Mirrored from internal/gpg.KeyringEntry but redefined
// here so admin does not import internal/gpg. cmd/apt-cacher-ultra
// constructs an adapter that copies the gpg-package values.
type KeyringEntrySnapshot struct {
	PrimaryFingerprint string
	PrimaryUID         string
	SourcePath         string
	SubkeyFingerprints []string
}

// TLSMITMProvider supplies the SPEC6 §10.4 status-page TLS MITM
// snapshot. cmd/apt-cacher-ultra constructs an implementation that
// closes over the materialized CA + leaf cache + observability state.
type TLSMITMProvider interface {
	TLSMITMSnapshot() TLSMITMSnapshot
}

// TLSMITMSnapshot is the SPEC6 §10.4 status-page payload. When
// Enabled is false, every other field is ignored and the abbreviated
// `{"enabled": false}` form is rendered.
type TLSMITMSnapshot struct {
	Enabled             bool
	CASource            string // "generated" or "supplied"
	CAFingerprintSHA256 string
	CANotAfterUnixTime  int64
	EffectiveAllowlist  string // regex string, or "" for no narrowing
	CertCacheSize       int
	CertCacheCapacity   int
	LastIssuedHost      string    // empty when no issuance recorded
	LastIssuedAt        time.Time // zero when no issuance recorded
	HitRate60sHits      int       // raw counts so the renderer can decide on n/a vs 0%
	HitRate60sMisses    int
}

// Server is the SPEC5 §9.7 admin HTTP server. Owns the *http.Server,
// the auth middleware (with mtime+size driven htpasswd reload), and
// the refresher goroutine (SPEC5 §9.7.6) that recomputes expensive
// gauges. Construct via New; start with Serve; stop with Shutdown.
type Server struct {
	cfg    Config
	server *http.Server
	logger *slog.Logger

	// shuttingDown is read by the /healthz handler so a probe sees
	// 503 once SIGINT/SIGTERM has begun the graceful sequence
	// (SPEC5 §9.7.4 check 3). atomic.Bool because the read path
	// must not contend with shutdown's lock.
	shuttingDown atomic.Bool

	// auth is the optional htpasswd middleware. nil when
	// admin.htpasswd_file is empty — middleware short-circuits to
	// the bare handler in that case.
	auth *htpasswdAuthenticator

	// profilingCancel stops an on-demand CPU capture before Shutdown waits
	// for HTTP handlers to drain. No profiler runs until explicitly requested.
	profilingCtx    context.Context
	profilingCancel context.CancelFunc

	// stopping ends when Shutdown begins (stop): cancels an in-flight
	// POST /forget (handleForget), the initial refresh/pool walk in
	// Serve, and the periodic refresher loop. Set once in New().
	stopping context.Context
	stop     context.CancelFunc

	// forceCloseCtx is the HTTP server's BaseContext. Left live while
	// server.Shutdown drains in-flight requests within ctx's deadline,
	// then cancelled once server.Shutdown returns so handlers blocked on
	// r.Context() unwind promptly alongside server.Close() on timeout.
	forceCloseCtx context.Context
	forceClose    context.CancelFunc

	// initialRefreshDone is created when Serve begins its synchronous
	// first runRefreshOnce and closed when that pass returns. Guarded
	// by mu alongside shutdownStarted so Shutdown can wait for an
	// in-flight initial refresh to unwind after s.stop() cancels it.
	initialRefreshDone chan struct{}

	// refresher coordinates the §9.7.6 refresher goroutine. Closed
	// on Shutdown. refresherCancel cancels the context that
	// in-flight queries inside runRefreshOnce inherit, so a slow
	// query unblocks promptly when shutdown begins.
	refresherStop   chan struct{}
	refresherDone   chan struct{}
	refresherCancel context.CancelFunc

	// poolScanInProgress is the §9.7.6 "refresh in progress" guard
	// for the du-style pool/ walk. The walk runs in its own
	// goroutine (so a slow filesystem does not block the cheap
	// gauges from updating); CAS=false means a walk goroutine is
	// already running and this tick skips spawning a new one.
	// Tracked by walkWg so Shutdown waits for the walk to drain.
	poolScanInProgress atomic.Bool
	walkWg             sync.WaitGroup

	// Test seams (nil in production).
	refreshHook func(context.Context)
	poolWalkFn  func(context.Context)

	// gauges owns every refresher-recomputed metric. Set once in
	// New(); the refresher goroutine reads/writes these without
	// holding s.mu (the metrics package handles its own locking).
	gauges *refresherGauges

	// startup holds the §10.4.7 build_info / process_start gauges.
	// Set once in New() and never mutated thereafter.
	startup *startupGauges

	// proc holds the §10.4.7 Prometheus-standard process collector
	// metrics (process_cpu_seconds_total etc.). Refreshed on the
	// same cadence as the refresher gauges; lag includes
	// admin.gauge_refresh and refresh work time.
	proc *processGauges

	// self holds the §10.4.8 admin-listener self-metrics
	// (scrape/status/healthz/auth_failures). Emitted at the
	// corresponding handler entry points.
	self *selfMetrics

	// repoCoverage caches the SPEC6_5 §2.4 repo_coverage payload
	// across status-page renders. The §9.7.6 refresher checks for DB
	// changes on each tick and recomputes when needed; the renderer reads via
	// Load() without touching the DB. nil before the first refresh
	// completes — renderer treats nil as the zero-value RepoCoverage
	// (architectures_seen: [], counts: 0).
	//
	// AIDEV-NOTE: the migration from live-query to cached path means
	// the JSON value can lag by admin.gauge_refresh (default 30s)
	// plus refresh work time. Consumers that need real-time row counts
	// run their own query; the JSON contract documents this latency.
	repoCoverage atomic.Pointer[cache.RepoCoverage]

	// cacheSummaryByHostArch caches the SPEC6_5 §2.4 per-(host, arch)
	// summary the renderer surfaces under cache_summary.by_host[*].
	// Same refresh cadence + stale tolerance as repoCoverage.
	cacheSummaryByHostArch atomic.Pointer[map[string]map[string]cache.CacheSummaryEntry]

	// aggregateMu serializes revision checks and refreshes, including direct
	// test-driven passes. Each result is reusable only after a successful read
	// with no concurrent database commit. Renderers still use atomic pointers.
	aggregateMu      sync.Mutex
	coverageRevision aggregateRevision
	summaryRevision  aggregateRevision

	// mu guards refresherStop / refresherDone / refresherCancel —
	// Shutdown must be idempotent, and the refresher goroutine
	// must not be started twice. It also gates walkWg.Add against
	// Shutdown's walkWg.Wait: refreshPoolDiskBytes must observe
	// shutdownStarted under mu before calling Add(1), so Add(1) on
	// a zero counter is properly ordered before any concurrent Wait.
	// shutdownStarted also stops startRefresher from starting a
	// refresher after Shutdown, which nothing would stop (deferred
	// minor F-23).
	mu              sync.Mutex
	shutdownStarted bool
}

// New validates Config and constructs a Server. Returns an error
// when a required dependency is nil or the htpasswd file (when
// configured) fails to parse — the same parse the config-validate
// path runs at load time, repeated here because the file may have
// been replaced between Validate and New.
func New(cfg Config) (*Server, error) {
	if cfg.Cache == nil {
		return nil, errors.New("admin: nil Cache")
	}
	if cfg.GC == nil {
		return nil, errors.New("admin: nil GC")
	}
	if cfg.HostLimiter == nil {
		return nil, errors.New("admin: nil HostLimiter")
	}
	if cfg.Ring == nil {
		return nil, errors.New("admin: nil Ring")
	}
	if cfg.Registry == nil {
		return nil, errors.New("admin: nil Registry")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.AdminAddr == "" {
		return nil, errors.New("admin: AdminAddr is required")
	}

	if (cfg.Admin.TLSCert == "") != (cfg.Admin.TLSKey == "") {
		return nil, errors.New("admin: incomplete TLS pair")
	}
	if cfg.Admin.UseACME && (cfg.Admin.TLSCert != "" || cfg.Admin.TLSKey != "") {
		return nil, errors.New("admin: conflicting TLS sources")
	}
	if cfg.Admin.TLSEnabled() != (cfg.TLS != nil) {
		return nil, errors.New("admin: TLS configuration requires a prepared certificate source")
	}

	s := &Server{
		cfg:    cfg,
		logger: logger,
	}
	s.stopping, s.stop = context.WithCancel(context.Background())
	s.forceCloseCtx, s.forceClose = context.WithCancel(context.Background())
	s.gauges = newRefresherGauges(cfg.Registry, cfg.Admin.MetricSeriesCap)
	s.startup = newStartupGauges(cfg.Registry, cfg.Admin.MetricSeriesCap,
		cfg.BuildInfo, cfg.StartTime)
	s.proc = newProcessGauges(cfg.Registry)
	s.self = newSelfMetrics(cfg.Registry, cfg.Admin.MetricSeriesCap)

	if cfg.Admin.HtpasswdFile != "" {
		auth, err := newHtpasswdAuthenticator(cfg.Admin.HtpasswdFile, logger)
		if err != nil {
			return nil, err
		}
		s.auth = auth
	}
	if cfg.Admin.PprofEnabled {
		s.profilingCtx, s.profilingCancel = context.WithCancel(context.Background())
	}

	// AIDEV-NOTE: ErrorLog routes net/http's own lines — above all "http:
	// panic serving …" when a handler panics (a POST /forget whose
	// Forgetter re-panics after logging freshness_check_panicked
	// where=forget) — through this server's slog handler at ERROR, as the
	// proxy listeners route theirs at WARN (newHTTPServer) (final review
	// spec m1). Without it net/http falls back to the standard log
	// package, which main's slog.SetDefault already sends through the same
	// handler, but at INFO (so log.level "warn" or "error" drops the line),
	// and only in a process that called SetDefault (the admin tests do
	// not). So what this changes is the level, and the server's dependence
	// on that process-wide setting; in the daemon the line was already a
	// structured record (the final fix wave's re-review, logging minor 1).
	s.server = &http.Server{
		Addr:              cfg.AdminAddr,
		TLSConfig:         cfg.TLS,
		Handler:           s.buildHandler(),
		BaseContext:       func(net.Listener) context.Context { return s.forceCloseCtx },
		ReadHeaderTimeout: cfg.Admin.ReadTimeout.Duration,
		IdleTimeout:       cfg.Admin.IdleTimeout.Duration,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}
	return s, nil
}

// allowMethods is the SPEC5 §9.7.1 Allow header for the read-only
// admin endpoints. Used in 405 responses on known paths and 204
// responses on OPTIONS. Centralized here so a typo cannot drift
// the two sites apart.
const allowMethods = "GET, HEAD, OPTIONS"

// buildHandler constructs the route dispatcher per SPEC5 §9.7.1:
//   - OPTIONS on any path → 204 with Allow header (no body).
//   - GET/HEAD on /metrics, /healthz, / → the corresponding handler.
//   - Any other method on /metrics, /healthz, / → 405 with Allow.
//   - Any other path → 404.
//
// Go 1.22+ enhanced patterns auto-emit 405 only when *another*
// method is registered for the same path, and the auto-Allow header
// only lists explicitly-registered methods (so `GET /metrics`
// produces `Allow: GET`, not the spec's `GET, HEAD, OPTIONS`).
// Hand-rolling the dispatch is shorter than registering 3×3 method
// patterns and gives one site to update if the Allow set changes.
//
// The auth middleware (when configured) wraps the dispatcher; the
// request-log middleware wraps both.
func (s *Server) buildHandler() http.Handler {
	routes := map[string]http.HandlerFunc{
		"/metrics": s.handleMetrics,
		"/healthz": s.handleHealthz,
		"/":        s.handleStatus,
	}
	profiles := s.profileRoutes()

	dispatch := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			if _, profile := profiles[r.URL.Path]; profile {
				w.Header().Set("Allow", "GET, OPTIONS")
			} else if r.URL.Path == "/forget" || r.URL.Path == "/reconcile" {
				// The mutating endpoints (deferred minor F-6: /reconcile
				// answered the read-only set).
				w.Header().Set("Allow", "POST, OPTIONS")
			} else {
				w.Header().Set("Allow", allowMethods)
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if h, known := profiles[r.URL.Path]; known {
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", "GET, OPTIONS")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			h(w, r)
			return
		}
		// POST /reconcile is a mutating endpoint — handled before the
		// read-only route table so it gets its own method enforcement
		// (the table only allows GET/HEAD).
		if r.URL.Path == "/reconcile" {
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", "POST, OPTIONS")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			s.handleReconcile(w, r)
			return
		}
		// POST /forget, likewise (spec C9, D9).
		if r.URL.Path == "/forget" {
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", "POST, OPTIONS")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			s.handleForget(w, r)
			return
		}
		h, known := routes[r.URL.Path]
		if !known {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", allowMethods)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h(w, r)
	})

	var h http.Handler = dispatch
	if s.auth != nil {
		h = s.auth.middleware(h, func(reason string) {
			s.self.authFailuresTotal.Inc(reason)
		})
	}
	return s.requestLogMiddleware(h)
}

// SetListenerAddresses records the actual bound addresses (including :0 ports).
// Call only before Serve: startup constructs the admin handler before binding.
func (s *Server) SetListenerAddresses(proxy, secure, admin string) {
	s.cfg.ProxyAddr, s.cfg.TLSAddr, s.cfg.AdminAddr = proxy, secure, admin
	s.server.Addr = admin
}

// shutdownDrainGrace bounds how long Shutdown waits for already-cancelled
// background goroutines (initial refresh, refresher loop, pool walk) to exit
// when ctx has already expired (for example after a stalled HTTP request
// tripped server.Shutdown's deadline and was force-closed).
var shutdownDrainGrace = time.Second

// Serve blocks running the admin listener on the given net.Listener.
// Returns nil on graceful shutdown (http.ErrServerClosed); any
// other listener error is returned. cmd is responsible for bind
// (net.Listen); Serve owns the Accept loop.
//
// SPEC5 §3.2 / §9.7.6: the first gauge refresh runs synchronously
// BEFORE the HTTP server begins accepting requests, so the very
// first /metrics scrape sees populated values rather than the
// zero-state of every gauge. The pool walk is exempt: it spawns a
// goroutine even on the first call (a multi-GiB cache can take
// seconds, and SPEC5 §9.7.6 explicitly handles overrun async).
func (s *Server) Serve(ln net.Listener) error {
	s.mu.Lock()
	var initDone chan struct{}
	if !s.shutdownStarted && s.initialRefreshDone == nil {
		initDone = make(chan struct{})
		s.initialRefreshDone = initDone
	}
	s.mu.Unlock()
	if initDone != nil {
		func() {
			defer close(initDone)
			s.runRefreshOnce(s.stopping)
		}()
	}
	s.startRefresher()
	var err error
	if s.cfg.TLS != nil {
		err = s.server.ServeTLS(ln, "", "")
	} else {
		err = s.server.Serve(ln)
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Shutdown stops the listener gracefully and the refresher
// goroutine. Idempotent; safe to call multiple times.
//
// SPEC5 §9.5 / §9.7.4: Shutdown sets shuttingDown so /healthz
// returns 503 with X-Acu-Check-Failed: shutdown for any in-flight
// or freshly-arriving probe. The HTTP server then drains in-flight
// scrapes within ctx's deadline; if that deadline expires, active
// connections are force-closed and cancelled background goroutines
// still drain within a bounded grace window so none continue touching
// SQLite after cache.Close().
func (s *Server) Shutdown(ctx context.Context) error {
	s.shuttingDown.Store(true)
	if s.profilingCancel != nil {
		s.profilingCancel()
	}
	s.stop() // cancels POST /forget, initial refresh/pool walk, and refresher loop

	s.mu.Lock()
	s.shutdownStarted = true
	if s.refresherCancel != nil {
		s.refresherCancel()
	}
	if s.refresherStop != nil {
		select {
		case <-s.refresherStop:
			// already closed
		default:
			close(s.refresherStop)
		}
	}
	initDone := s.initialRefreshDone
	doneCh := s.refresherDone
	s.mu.Unlock()

	shutdownErr := s.server.Shutdown(ctx)
	s.forceClose()
	if shutdownErr != nil {
		if closeErr := s.server.Close(); closeErr != nil {
			shutdownErr = errors.Join(shutdownErr, closeErr)
		}
	}

	drainCtx := ctx
	var drainCancel context.CancelFunc
	if dl, ok := ctx.Deadline(); ctx.Err() != nil || (ok && time.Until(dl) < shutdownDrainGrace) {
		drainCtx, drainCancel = context.WithTimeout(context.Background(), shutdownDrainGrace)
		defer drainCancel()
	}

	waitDone := func(ch <-chan struct{}) error {
		if ch == nil {
			return nil
		}
		select {
		case <-ch:
			return nil
		case <-drainCtx.Done():
			return drainCtx.Err()
		}
	}
	joinErr := func(err error) error {
		if shutdownErr == nil {
			return err
		}
		if errors.Is(shutdownErr, err) {
			return shutdownErr
		}
		return errors.Join(shutdownErr, err)
	}

	if err := waitDone(initDone); err != nil {
		return joinErr(err)
	}
	if err := waitDone(doneCh); err != nil {
		return joinErr(err)
	}
	// Wait for any in-flight pool walk goroutine to drain. Both the
	// initial walk (s.stopping) and periodic walks (refresherCancel)
	// were cancelled above so filepath.Walk returns early; this
	// synchronizes the goroutine's exit with Shutdown's return.
	walkDone := make(chan struct{})
	go func() {
		s.walkWg.Wait()
		close(walkDone)
	}()
	if err := waitDone(walkDone); err != nil {
		return joinErr(err)
	}
	return shutdownErr
}

// reqState is the per-request mutable scratchpad the request-log
// middleware seeds and the auth middleware (when present) updates.
// It is stored in the request context as a pointer so a downstream
// mutation is visible to the outer logger after ServeHTTP returns —
// auth's `r.WithContext(ctx)` swap is invisible at the outer scope,
// but a pointed-at struct's fields survive any context replacement.
//
// AIDEV-NOTE: SPEC5 §10.1 requires admin_request to carry the
// authenticated user (when htpasswd is configured) AND a per-request
// scrape_id for correlating with the §10.4.8 self-metrics. Both are
// emitted from one log site — keep this struct narrow.
type reqState struct {
	authUser string
	scrapeID uint64
}

type reqStateKey struct{}

// requestLogMiddleware emits the SPEC5 §10.1 admin_request log line
// per request and updates the §10.4.8 self-metrics. Wraps the auth
// middleware so the log sees auth_user only when the request was
// actually authorized.
func (s *Server) requestLogMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		cw := &countingWriter{ResponseWriter: w}
		state := &reqState{scrapeID: rand.Uint64()}
		ctx := context.WithValue(r.Context(), reqStateKey{}, state)
		next.ServeHTTP(cw, r.WithContext(ctx))
		s.logger.Info("admin_request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", cw.statusCode(),
			"bytes", cw.bytes,
			"duration_ms", time.Since(start).Milliseconds(),
			"auth_user", state.authUser,
			"scrape_id", state.scrapeID,
		)
	})
}

// countingWriter wraps http.ResponseWriter to capture status and
// byte count for the per-request log line. Mirrors the proxy
// listener's countingWriter pattern (handler/handler.go) — kept
// independent so the admin package does not import handler.
type countingWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

// Unwrap lets ResponseController reach the underlying connection's write
// deadline support for bounded diagnostic-profile responses.
func (c *countingWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (c *countingWriter) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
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

func (c *countingWriter) statusCode() int {
	if c.status == 0 {
		return http.StatusOK
	}
	return c.status
}

// resolveHostPort splits a `host:port` listener address into the
// host portion (or empty for `:port`-style binds) and the
// numeric port. Used by the non-loopback warning path.
func resolveHostPort(addr string) (host string, port int, err error) {
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, err
	}
	pn, err := strconv.Atoi(p)
	if err != nil {
		return "", 0, err
	}
	return h, pn, nil
}

// UserCount returns the number of htpasswd users the auth
// middleware currently authenticates against, or 0 when auth is
// disabled. cmd uses this to populate user_count on the
// admin_authenticated Info line AFTER admin.New has succeeded —
// emitting before admin.New could log "authenticated" against a
// file that subsequently fails to parse (a sub-second TOCTOU
// window between the startup config-dump count and admin.New).
func (s *Server) UserCount() int {
	if s.auth == nil {
		return 0
	}
	return s.auth.userCount()
}

// IsNonLoopback reports whether addr binds to anything other than
// 127.0.0.1, ::1, or localhost. Used by cmd to decide whether to
// fire the SPEC5 §5.2 admin_unauthenticated_non_loopback warning.
// Empty host (i.e. ":6789") is treated as non-loopback because the
// listener accepts on every interface.
func IsNonLoopback(addr string) bool {
	h, _, err := resolveHostPort(addr)
	if err != nil {
		return true // err on the side of warning
	}
	switch strings.ToLower(h) {
	case "", "127.0.0.1", "::1", "localhost":
		return strings.ToLower(h) == "" // empty host = all-interfaces
	default:
		return true
	}
}
