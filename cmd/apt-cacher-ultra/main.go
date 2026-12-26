// Command apt-cacher-ultra is a robust apt repository cache. See SPEC.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/acmedns"
	"github.com/linsomniac/apt-cacher-ultra/internal/admin"
	"github.com/linsomniac/apt-cacher-ultra/internal/cache"
	"github.com/linsomniac/apt-cacher-ultra/internal/clientaddr"
	"github.com/linsomniac/apt-cacher-ultra/internal/config"
	"github.com/linsomniac/apt-cacher-ultra/internal/fetch"
	"github.com/linsomniac/apt-cacher-ultra/internal/flipgate"
	"github.com/linsomniac/apt-cacher-ultra/internal/freshness"
	"github.com/linsomniac/apt-cacher-ultra/internal/gc"
	"github.com/linsomniac/apt-cacher-ultra/internal/gpg"
	"github.com/linsomniac/apt-cacher-ultra/internal/handler"
	"github.com/linsomniac/apt-cacher-ultra/internal/health"
	"github.com/linsomniac/apt-cacher-ultra/internal/hostsem"
	"github.com/linsomniac/apt-cacher-ultra/internal/integrity"
	"github.com/linsomniac/apt-cacher-ultra/internal/metrics"
	"github.com/linsomniac/apt-cacher-ultra/internal/observability"
	"github.com/linsomniac/apt-cacher-ultra/internal/proxy"
	"github.com/linsomniac/apt-cacher-ultra/internal/proxy/tlsmitm"
	"github.com/linsomniac/apt-cacher-ultra/internal/upstreamauth"
	"github.com/linsomniac/apt-cacher-ultra/internal/usage"

	"crypto/tls"
)

// Version is set at build time via -ldflags.
var Version = "dev"

// Tunables for HTTP timeouts and shutdown. Exported as vars so tests can
// shorten them; production runs at the defaults.
var (
	// readHeaderTimeout caps how long we wait on a slow client's headers.
	// Go's default is unlimited, which is a slowloris vulnerability.
	readHeaderTimeout = 10 * time.Second

	// idleTimeout caps how long an inbound keep-alive connection can sit
	// idle between requests. With a public listener (default 0.0.0.0:3142)
	// this prevents an unauthenticated client from holding sockets — and
	// thus file descriptors — open indefinitely. Apt re-establishes
	// connections cheaply, so 60s is generous without being abusable.
	idleTimeout = 60 * time.Second

	// shutdownTimeout is the SPEC §9.5 drain budget on SIGTERM.
	// SPEC6 §9.4 step 4.4 adds a bounded grace (≤ 1s — see
	// tunnelDrainGrace below) AFTER the budget for the tunnel
	// manager to drain post-force-close, so the worst-case wall
	// time from cancel to serveListeners returning is
	// shutdownTimeout + tunnelDrainGrace + a small constant for
	// non-MITM teardown (gauge refresher waits, GC drain, cache
	// close). A pathologically wedged tunnel goroutine could
	// extend shutdown further via the unbounded h.Close →
	// activeWG.Wait at the end of the sequence, but force-close
	// of the conn is expected to unblock that within
	// tunnelDrainGrace in practice; ErrDrainDeadline from Drain
	// is the operator signal that a tunnel goroutine is wedged
	// in something conn.Close cannot unblock (deadlocked channel
	// write, etc.).
	shutdownTimeout = 30 * time.Second

	// tunnelDrainGrace is the SPEC6 §9.4 step 4.4 grace window
	// for the tunnel-manager WG to drain AFTER force-close fires
	// at budget expiry. Bounded because conn.Close yields
	// immediately on any pending Read/Write — tunnels unwind in
	// tens of microseconds typically. 1s is a generous ceiling.
	tunnelDrainGrace = time.Second

	// runReaper runs the suite reaper (spec C9); serveListeners starts it
	// through this seam, in freshWG beside the checker, whatever gc.enabled
	// and periodic_refresh say. Tests swap it to see that it is started and
	// joined (TestServeListeners_StartsTheReaperWhateverGCSays; the Task 11
	// review's Important 1) without waiting out its uptime floor.
	runReaper = (*freshness.Reaper).Run

	// caLockTimeoutForTest, when > 0, overrides the §4.2.2 flock
	// acquire timeout passed to tlsmitm.LoadOrGenerate. Production
	// leaves it at zero so LoadOrGenerate's 30s default applies;
	// tests set a sub-second value to exercise the lock-timeout
	// emit path (mitm_ca_lock_timeout + mitm_ca_generation_failed)
	// without sleeping.
	caLockTimeoutForTest time.Duration = 0

	// clockSkewNowForTest, when non-nil, overrides the wall-clock
	// function used by the §10.2 mitm_clock_skew check in
	// ServeCONNECT (proxy.HandlerDeps.ClockSkewNowFn). Production
	// leaves it nil so the handler defaults to time.Now; tests
	// inject a stub returning a time earlier than the leaf cert's
	// NotBefore to deterministically trigger the Warn emit. Only
	// the clock-skew check is affected — handshake deadlines and
	// other time.Now() call sites continue to read the real wall
	// clock.
	clockSkewNowForTest func() time.Time = nil

	// tmpSweepMaxAge is the SPEC §4.2 staleness threshold for orphaned
	// partial downloads from previous crashes.
	tmpSweepMaxAge = 5 * time.Minute

	// keyringDirs is the SPEC2 §7.6.1 trusted-keyring search path.
	// Variable rather than const so tests can point it at a tempdir
	// without requiring root. Operators append further paths via the
	// adoption.keyring_dirs config setting; the canonical archive
	// keys baked into the binary load alongside whatever is found on
	// disk under these paths.
	//
	// /usr/share/keyrings is scanned by default so the cache can
	// verify third-party repos (Microsoft, Confluent, Docker on
	// modern distros) whose signing keys are conventionally installed
	// there via per-source Signed-By directives. Without this scan,
	// adoption of those repos would fail with gpg_failed even on
	// systems where apt itself trusts them.
	keyringDirs = []string{
		gpg.DefaultTrustedGPGDir,
		gpg.DefaultKeyringsDir,
		gpg.DefaultUsrShareKeyringsDir,
	}

	// keyringEmbeddedSources returns the canonical archive keys baked
	// into the binary (Ubuntu, Debian, ESM apps, ESM infra). Function-
	// valued rather than a slice so tests can suppress the bundled set
	// when validating the "empty keyring rejects startup" guard.
	keyringEmbeddedSources = gpg.BundledSources

	// mitmUndistributedRefreshInterval is the SPEC6 §9.7.6 cadence
	// the `tls_mitm_enabled_ca_undistributed` Warn refresher wakes
	// at — once per uptime hour in production. Variable so tests
	// can shorten it.
	mitmUndistributedRefreshInterval = 1 * time.Hour

	// mitmCertCacheSizeRefreshInterval is the cadence of the §10.3
	// acu_mitm_cert_cache_size gauge refresher. 30s in production
	// since the gauge is observational only — no operator action
	// depends on sub-30s freshness. Variable so tests can shorten it.
	mitmCertCacheSizeRefreshInterval = 30 * time.Second
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == acmedns.WorkerArgument {
		os.Exit(acmedns.RunWorker())
	}
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr, run))
}

func runCLI(args []string, stdout, stderr io.Writer, runDaemon func(string) error) int {
	if len(args) >= 1 && args[0] == "acme" {
		if len(args) != 2 || args[1] != "dns-providers" {
			_, _ = fmt.Fprintln(stderr, "usage: apt-cacher-ultra acme dns-providers")
			return 1
		}
		for _, provider := range acmedns.Providers() {
			_, _ = fmt.Fprintln(stdout, provider)
		}
		return 0
	}

	// SPEC6 §14.3 subcommand routing. `ca print` is a positional
	// pre-flag form (matches the established `program subcommand
	// args` shell idiom and avoids polluting the daemon's flag set).
	if len(args) >= 1 && args[0] == "ca" {
		if len(args) < 2 {
			_, _ = fmt.Fprintln(stderr, "usage: apt-cacher-ultra ca print [-config <path>]")
			return 1
		}
		switch args[1] {
		case "print":
			return runCAPrint(args[2:], stdout, stderr)
		default:
			_, _ = fmt.Fprintf(stderr, "ca: unknown subcommand %q; want \"print\"\n", args[1])
			_, _ = fmt.Fprintln(stderr, "usage: apt-cacher-ultra ca print [-config <path>]")
			return 1
		}
	}

	// `packages list` / `packages copy` follow the same positional
	// dispatch as `ca print`. The cache subcommands operate read-only
	// on cache.db (SQLite WAL allows concurrent readers alongside the
	// daemon) and do not touch the daemon's flag set.
	if len(args) >= 1 && args[0] == "packages" {
		if len(args) < 2 {
			_, _ = fmt.Fprintln(stderr, "usage: apt-cacher-ultra packages <list|copy> [args...]")
			return 1
		}
		switch args[1] {
		case "list":
			return runPackagesList(args[2:], stdout, stderr)
		case "copy":
			return runPackagesCopy(args[2:], stdout, stderr)
		default:
			_, _ = fmt.Fprintf(stderr, "packages: unknown subcommand %q; want \"list\" or \"copy\"\n", args[1])
			_, _ = fmt.Fprintln(stderr, "usage: apt-cacher-ultra packages <list|copy> [args...]")
			return 1
		}
	}

	fs := flag.NewFlagSet("apt-cacher-ultra", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "/etc/apt-cacher-ultra/config.toml", "path to TOML config file")
	showVersion := fs.Bool("version", false, "print version and exit")
	printAptConf := fs.Bool("print-apt-conf", false, "print recommended /etc/apt/apt.conf.d snippet and exit (SPEC6 §14.2)")
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "Usage: apt-cacher-ultra [flags]")
		_, _ = fmt.Fprintln(stderr, "       apt-cacher-ultra <acme|ca|packages> <subcommand> [flags]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "apt-cacher-ultra: unexpected argument(s): %q\n", fs.Args())
		fs.Usage()
		return 2
	}

	if *showVersion {
		_, _ = fmt.Fprintln(stdout, Version)
		return 0
	}

	if *printAptConf {
		return runPrintAptConf(*configPath, stdout, stderr)
	}

	if err := runDaemon(*configPath); err != nil {
		slog.Error("startup failed", "err", err)
		return 1
	}
	return 0
}

// run loads config, configures the default logger, installs SIGINT/SIGTERM
// handling, and hands off to serve. Factored thin so tests can drive serve
// directly without sending real signals.
func run(configPath string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	logger := newLogger(cfg.Log, os.Stderr)
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	return serve(ctx, cfg, logger)
}

// serve wires every internal package into a running http.Server (plus an
// optional TLS server) and blocks until ctx is cancelled or a listener
// fails. On exit, SPEC §9.5 graceful shutdown is performed.
//
// Application sockets are bound only after all startup preparation succeeds.
// Tests can supply pre-bound listeners to serveListeners to discover :0 ports.
func serve(ctx context.Context, cfg *config.Config, logger *slog.Logger) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	unlock, err := lockDaemonStorage(cfg.Cache.Dir, cfg.Cache.DBDir)
	if err != nil {
		return err
	}
	defer unlock()
	var preloadedCA *tlsmitm.CA
	if cfg.TlsMitm.Enabled {
		ca, err := loadMitmCA(cfg, logger)
		if err != nil {
			return fmt.Errorf("tls_mitm CA: %w", err)
		}
		preloadedCA = ca
	}

	return serveListeners(ctx, cfg, logger, nil, nil, nil, preloadedCA)
}

// loadMitmCA performs the SPEC6 §9.5 step 2 pre-bind CA materialization.
// Splitting this out lets serve() fail fast on CA-load errors before any
// listener binds. wireTlsMitm later receives the result and skips its
// own LoadOrGenerate call. Tests that call serveListeners directly
// pass nil, in which case wireTlsMitm performs the load itself —
// acceptable because tests aren't subject to the bind-then-fail
// concern.
func loadMitmCA(cfg *config.Config, logger *slog.Logger) (*tlsmitm.CA, error) {
	tmCfg := cfg.TlsMitm
	return tlsmitm.LoadOrGenerate(tlsmitm.LoadOptions{
		SuppliedCertPath:     tmCfg.CaCert,
		SuppliedKeyPath:      tmCfg.CaKey,
		StorageDir:           cfg.EffectiveCaStorageDir(),
		AllowedHostRegex:     tmCfg.AllowedHostRegex,
		AllowUnconstrainedCA: tmCfg.AllowUnconstrainedCA,
		CALifetime:           tmCfg.CACertLifetime.Duration,
		LockTimeout:          caLockTimeoutForTest,
		LogFn: func(level, event string, fields map[string]any) {
			emitTlsMitmLog(logger, level, event, fields)
		},
	})
}

// serveListeners is the inner serve loop. It owns its listeners (closing
// them on shutdown) and runs until ctx is cancelled or a listener errors
// out. Production passes nil listeners, which are bound after preparation.
// Tests may pass pre-bound listeners.
//
// The wiring order matters: cache.Open before SweepTmp (SweepTmp reads
// cache.Dir from the open handle); fetch.New before handler.New (handler
// holds the fetch client). On any wiring failure, listeners passed in are
// closed before returning so the caller does not have to track them.
func serveListeners(
	ctx context.Context,
	cfg *config.Config,
	logger *slog.Logger,
	plainLn net.Listener,
	tlsLn net.Listener,
	adminLn net.Listener,
	preloadedCA *tlsmitm.CA,
	preparedTLS ...*serverTLS,
) error {
	// Close sockets before potentially slow certificate/provider cleanup, on
	// every startup failure (including partial binding) and cancellation.
	closeListeners := func() {
		for _, ln := range []net.Listener{plainLn, tlsLn, adminLn} {
			if ln != nil {
				_ = ln.Close()
			}
		}
	}
	defer closeListeners()

	clientAddresses, err := clientaddr.New(cfg.Cache.TrustedProxies)
	if err != nil {
		return fmt.Errorf("cache.%w", err)
	}

	// SPEC5 §10.2: count htpasswd users once up-front so both the
	// startup config dump and the admin_authenticated Info line carry
	// user_count. A parse failure here is fatal — refusing to start
	// matches the behavior admin.New would surface seconds later, and
	// failing fast keeps the operator's signal at one log line.
	htpasswdUsers := 0
	if cfg.Admin.Enabled && cfg.Admin.HtpasswdFile != "" {
		n, err := admin.CountHtpasswdUsers(cfg.Admin.HtpasswdFile)
		if err != nil {
			return fmt.Errorf("admin htpasswd %q: %w", cfg.Admin.HtpasswdFile, err)
		}
		htpasswdUsers = n
	}

	var serverCerts *serverTLS
	if len(preparedTLS) != 0 {
		serverCerts = preparedTLS[0]
	} else {
		var err error
		serverCerts, err = prepareServerTLS(ctx, cfg, logger, nil)
		if err != nil {
			return fmt.Errorf("server TLS: %w", err)
		}
	}
	defer serverCerts.Close()
	defer closeListeners()

	// SPEC §10 / SPEC2 §10.3: startup config dump. Capture every
	// operationally-relevant tunable so a single boot log line tells
	// the operator what policy they're running under (timeouts,
	// concurrency caps, allowlist, freshness cadence, Phase 2
	// adoption + integrity policy + trusted-signer block count).
	// upstream.proxy may contain credentials: log only whether it is set.
	// [[upstream_auth]] rules are listed only when there are some, and
	// never with a credentials file's path or content.
	startAttrs := []any{
		"version", Version,
		"listen", listenerAddress(plainLn, cfg.Cache.Listen),
		"cache_trusted_proxies", cfg.Cache.TrustedProxies,
		"listen_tls", listenerAddress(tlsLn, cfg.Cache.ListenTLS),
		"cache_dir", cfg.Cache.Dir,
		"db_dir", cfg.Cache.DatabaseDir(),
		"upstream_proxy_enabled", cfg.Upstream.Proxy != "",
		"upstream_connect_timeout", cfg.Upstream.ConnectTimeout.Duration,
		"upstream_total_timeout", cfg.Upstream.TotalTimeout.Duration,
		"upstream_idle_read_timeout", cfg.Upstream.IdleReadTimeout.Duration,
		"upstream_max_retries", cfg.Upstream.MaxRetries,
		"upstream_max_concurrent_per_host", cfg.Upstream.MaxConcurrentPerHost,
		"upstream_unreachable_cooldown", cfg.Upstream.UnreachableCooldown.Duration,
		"upstream_unreachable_probe_timeout", cfg.Upstream.UnreachableProbeTimeout.Duration,
		"upstream_allowed_host_regex", cfg.Upstream.AllowedHostRegex,
		"upstream_deny_target_ranges", cfg.Upstream.DenyTargetRanges,
		"freshness_cooldown", cfg.Freshness.Cooldown.Duration,
		"freshness_periodic_refresh", cfg.Freshness.PeriodicRefresh.Duration,
		"freshness_max_concurrent_adoptions", cfg.Freshness.MaxConcurrentAdoptions,
		"freshness_max_suites", cfg.Freshness.MaxSuites,
		"freshness_revalidate_wait", cfg.Freshness.RevalidateWait.Duration,
		"adoption_enabled", cfg.Adoption.Enabled,
		"adoption_require_signature", cfg.Adoption.RequireSignature,
		"adoption_require_pinned_signer", cfg.Adoption.RequirePinnedSigner,
		"adoption_accept_any_signer", cfg.Adoption.AcceptAnySigner,
		"adoption_adopt_unsigned", cfg.Adoption.AdoptUnsigned,
		"adoption_tolerate_optional_member_failures", cfg.Adoption.TolerateOptionalMemberFailures,
		"adoption_write_package_list_differences", cfg.Adoption.WritePackageListDifferences,
		"adoption_hot_prefetch_budget", cfg.Adoption.HotPrefetchBudget.Duration,
		"adoption_flip_quiet_period", cfg.Adoption.FlipQuietPeriod.Duration,
		"hot_packages_window", cfg.HotPackages.Window.Duration,
		"hold_packages_window", cfg.HoldPackages.Window.Duration,
		"retention_max_versions_per_package", cfg.Retention.MaxVersionsPerPackage,
		"integrity_validate_at_rest_interval", cfg.Integrity.ValidateAtRestInterval.Duration,
		"integrity_validate_at_rest_workers", cfg.Integrity.ValidateAtRestWorkers,
		"integrity_refuse_unvouched_debs", cfg.Integrity.RefuseUnvouchedDebs,
		"gc_enabled", cfg.GC.Enabled,
		"gc_interval", cfg.GC.Interval.Duration,
		"gc_batch_size", cfg.GC.BatchSize,
		"gc_snapshot_batch_size", cfg.GC.SnapshotBatchSize,
		"gc_max_tick_duration", cfg.GC.MaxTickDuration.Duration,
		"gc_blob_grace", cfg.GC.BlobGrace.Duration,
		"gc_keep_displaced", cfg.GC.KeepDisplaced,
		"gc_pool_scan_workers", cfg.GC.PoolScanWorkers,
		"gc_heartbeat_interval", cfg.GC.HeartbeatInterval.Duration,
		"gc_heartbeat_stale_grace_effective", cfg.HeartbeatStaleGraceEffective(),
		"gc_url_path_ttl", cfg.GC.URLPathTTL.Duration,
		"gc_suite_idle_ttl", cfg.GC.SuiteIdleTTL.Duration,
		"admin_tls_enabled", cfg.Admin.TLSEnabled(),
		"acme_enabled", cfg.ACME.Enabled,
		"admin_enabled", cfg.Admin.Enabled,
		"admin_listen", cfg.Admin.Listen,
		"admin_htpasswd_file", cfg.Admin.HtpasswdFile,
		"admin_htpasswd_users", htpasswdUsers,
		"admin_pprof_enabled", cfg.Admin.PprofEnabled,
		"admin_gauge_refresh", cfg.Admin.GaugeRefresh.Duration,
		"admin_read_timeout", cfg.Admin.ReadTimeout.Duration,
		"admin_idle_timeout", cfg.Admin.IdleTimeout.Duration,
		"admin_metric_series_cap", cfg.Admin.MetricSeriesCap,
		"trusted_signer_blocks", len(cfg.TrustedSigners),
		"serve_stale_when_upstream_down", cfg.Serve.ServeStaleWhenUpstreamDown,
		"log_format", cfg.Log.Format,
		"log_level", cfg.Log.Level,
	}
	startAttrs = append(startAttrs, upstreamAuthStartAttrs(cfg.UpstreamAuth)...)
	logger.Info("apt-cacher-ultra starting", startAttrs...)

	// SPEC2 §5.1 documents require_signature = false as a loud
	// configuration: emit at WARN so the operator's choice is visible
	// in the journal even before adoption is actually wired. The
	// setting no longer affects verification (spec C5 rev 4): it only
	// admits an empty keyring at startup (see buildAdopter).
	if !cfg.Adoption.RequireSignature {
		logger.Warn("adoption_require_signature_disabled")
	}

	// SPEC2 §5.1: accept_any_signer = true is a loud relaxation —
	// signatures are decoded structurally but not cryptographically
	// verified for unpinned suites. Apt clients on the fleet remain
	// the authoritative trust anchor (per-source Signed-By rules).
	if cfg.Adoption.AcceptAnySigner {
		logger.Warn("adoption.accept_any_signer = true: signatures are decoded but not cryptographically verified for unpinned suites; apt clients on the fleet remain the authoritative trust anchor (auditable per SPEC2 §5.1)")
	}

	if cfg.Adoption.Enabled && (cfg.Freshness.PeriodicRefresh.Duration > time.Minute || cfg.Adoption.HotPrefetchBudget.Duration > time.Minute) {
		logger.Warn("publication_latency_settings", "periodic_refresh", cfg.Freshness.PeriodicRefresh.Duration,
			"hot_prefetch_budget", cfg.Adoption.HotPrefetchBudget.Duration,
			"detail", "explicit settings retain longer refresh or prepublication warming; suggested latency defaults are 1m and 15s")
	}

	// SPEC3 §5.2 loud configurations. Both fire once at startup so an
	// operator scanning the journal sees the configuration's actual
	// behavior — not just the defaults the spec mentions.
	if cfg.Adoption.HotPrefetchBudget.Duration == 0 {
		logger.Warn("hot_prefetch_budget_unbounded",
			"detail", "adoption.hot_prefetch_budget = 0: hot prefetch loop runs until every hot deb terminates; worst-case wait is N × upstream.total_timeout × upstream.max_retries")
	}
	if cfg.Integrity.RefuseUnvouchedDebs && !cfg.Adoption.Enabled {
		logger.Warn("refuse_unvouched_debs_inert",
			"detail", "integrity.refuse_unvouched_debs = true with adoption.enabled = false: strict mode predicate explicitly checks adoption.enabled and is therefore inert (SPEC3 §6.1, §10.2)")
	}

	// SPEC4 §10.2: gc_disabled Warn names the operator's choice when
	// the master switch is off. The cache still works, but disk usage
	// will grow unbounded as adoptions roll. Suite reaping runs whatever
	// gc.enabled says (spec C9), and the line says so (gcDisabledDetail).
	if !cfg.GC.Enabled {
		logger.Warn("gc_disabled", "detail", gcDisabledDetail(cfg.GC.SuiteIdleTTL.Duration))
	}

	// SPEC5 §5.2 / §10.2: admin-listener startup events.
	if !cfg.Admin.Enabled {
		logger.Warn("admin_disabled",
			"detail", "admin.enabled = false: admin endpoints unreachable; proxy traffic and proxy /healthz remain available")
	} else {
		if cfg.Admin.HtpasswdFile == "" && admin.IsNonLoopback(cfg.Admin.Listen) {
			logger.Warn("admin_unauthenticated_non_loopback",
				"listen", cfg.Admin.Listen,
				"detail", "admin.listen binds non-loopback AND admin.htpasswd_file is empty: the admin port is reachable from the network without authentication")
		}
		// SPEC5 §10.2: admin_authenticated Info is emitted AFTER
		// admin.New (below) so the user_count comes from the parse
		// that the live authenticator will actually use, not the
		// pre-parse for the config dump. Closes the sub-second
		// TOCTOU window where a mid-startup htpasswd swap could
		// otherwise produce a "authenticated" log line against a
		// file that admin.New fails to parse moments later.
	}

	c, err := cache.OpenWithDBDir(ctx, cfg.Cache.Dir, cfg.Cache.DBDir, logger)
	if err != nil {
		return fmt.Errorf("open cache: %w", err)
	}
	defer func() {
		if err := c.Close(); err != nil {
			logger.Error("cache close failed", "err", err)
		}
	}()

	// SPEC §4.2: reap orphan partials from a prior crash. Best-effort —
	// a failure here means the disk is unhappy in some way, but the
	// cache itself opened fine, so let the operator see the warning and
	// continue serving cache hits.
	if err := c.SweepTmp(tmpSweepMaxAge); err != nil {
		logger.Warn("startup tmp sweep failed", "err", err)
	}

	// Spec §6.1: remove trust from pre-v7 snapshots that cannot be proved
	// signed and clean, and record signed-seen history from cached signed
	// anchors, BEFORE anything collects garbage, checks, adopts or serves.
	// AIDEV-NOTE: a returned error is a database failure or a missing /
	// unmounted pool; refusing to start is deliberate — nothing in the
	// failed batch was applied and the audit resumes on the next start. A
	// single unreadable anchor, or a panic auditing one snapshot, is
	// deferred inside the audit, not returned.
	if _, err := freshness.RunLegacyTrustAudit(ctx, c, logger); err != nil {
		return err // already prefixed "legacy trust audit:"
	}

	// Rulings PD-8, PD-12: a suite table above the global cap, or with a
	// host at its per-host cap, refuses new suites until cap eviction or
	// the suite reaper makes room; say so. At exactly the global cap a new
	// suite evicts an idle one, so a full table logs nothing.
	warnSuiteCaps(ctx, c, cfg.Freshness.MaxSuites, logger)

	// SPEC4 §4.2 step 5: the pool/ orphan scan blocks — the cache does
	// not begin answering requests until it completes (we have not yet
	// called Serve on any listener): it unlinks pool files with no blob
	// row, which a fetch in progress has. Step 6, the one-shot GC pass,
	// no longer blocks (the maintainer, 2026-11-11): gcsvc.Run runs it
	// first, after the listeners opened, on the GC goroutine below
	// (gc.StartupScan's AIDEV-NOTE), so a start with a GC backlog — the
	// first 1.1.0 start strips every displaced snapshot's package rows —
	// serves within seconds instead of up to gc.max_tick_duration. When
	// gc.enabled = false, gcsvc.StartupScan and gcsvc.Run return
	// immediately.
	gcsvc, err := gc.New(gc.Config{
		Cache:                 c,
		Logger:                logger,
		Enabled:               cfg.GC.Enabled,
		Interval:              cfg.GC.Interval.Duration,
		BatchSize:             cfg.GC.BatchSize,
		SnapshotBatchSize:     cfg.GC.SnapshotBatchSize,
		MaxTickDuration:       cfg.GC.MaxTickDuration.Duration,
		BlobGrace:             cfg.GC.BlobGrace.Duration,
		KeepDisplaced:         cfg.GC.KeepDisplaced,
		PoolScanWorkers:       cfg.GC.PoolScanWorkers,
		HeartbeatStaleGrace:   cfg.HeartbeatStaleGraceEffective(),
		URLPathTTL:            cfg.GC.URLPathTTL.Duration,
		HoldWindow:            cfg.HoldPackages.Window.Duration,
		MaxVersionsPerPackage: cfg.Retention.MaxVersionsPerPackage,
	})
	if err != nil {
		return fmt.Errorf("build gc: %w", err)
	}
	if err := gcsvc.StartupScan(ctx); err != nil {
		// A failed pool scan (an fs error reading pool/) is loud but
		// not fatal — the daemon can still serve. Log and continue.
		// It ends the start's GC before its passes (gcsvc.Run runs no
		// startup pass), and the next process restart re-runs it. A
		// failed startup GC pass is logged by gcsvc.Run, with the same
		// message.
		logger.Warn("gc startup pass failed", "err", err)
	}

	parser, err := proxy.New(cfg.Remap, cfg.Mirror)
	if err != nil {
		return fmt.Errorf("build proxy parser: %w", err)
	}

	usageStats, err := usage.New(ctx, c)
	if err != nil {
		return fmt.Errorf("initialize usage statistics: %w", err)
	}
	usageCtx, usageCancel := context.WithCancel(context.Background())
	usageDone := make(chan struct{})
	go func() {
		defer close(usageDone)
		usageStats.Run(usageCtx, logger)
	}()
	// Registered before producer cleanup defers: the final absolute snapshot
	// lands after request/adoption drain and before the cache is closed.
	defer func() {
		usageCancel()
		<-usageDone
		flushCtx, cancel := context.WithTimeout(context.Background(), usage.CheckpointTimeout)
		defer cancel()
		if err := usageStats.Flush(flushCtx); err != nil {
			logger.Warn("usage_final_checkpoint_failed", "err", err)
		}
	}()

	// [[upstream_auth]]: the rule set, built before the fetch client because
	// it is the client's Authorizer — a rule's credentials_file puts the
	// cache's own credentials on every request the daemon makes in its
	// scope (freshness, adoption, hot prefetch, recovery, client-caused
	// downloads); the handler's client check opts out per request. With no
	// rule, or none with credentials_file, it answers "" for every request.
	// A credentials_file that cannot be loaded is a startup error naming
	// the config key and the path, never the file's content (NewWithOptions'
	// errors). Its reload events go to the daemon's log.
	upstreamAuth, err := upstreamauth.NewWithOptions(cfg.UpstreamAuth, upstreamauth.Options{Logger: logger})
	if err != nil {
		return fmt.Errorf("build upstream_auth rules: %w", err)
	}

	fetchClient, err := fetch.New(fetch.Options{
		Usage:                    usageStats,
		Proxy:                    cfg.Upstream.Proxy,
		ConnectTimeout:           cfg.Upstream.ConnectTimeout.Duration,
		TotalTimeout:             cfg.Upstream.TotalTimeout.Duration,
		IdleReadTimeout:          cfg.Upstream.IdleReadTimeout.Duration,
		MaxRetries:               cfg.Upstream.MaxRetries,
		UnreachableCooldown:      cfg.Upstream.UnreachableCooldown.Duration,
		UnreachableProbeTimeout:  cfg.Upstream.UnreachableProbeTimeout.Duration,
		AllowedHostRegex:         cfg.Upstream.AllowedHostRegex,
		DenyTargetRanges:         cfg.Upstream.DenyTargetRanges,
		AllowHTTPSToHTTPRedirect: cfg.Upstream.AllowHTTPSToHTTPRedirect,
		UserAgent:                "apt-cacher-ultra/" + Version,
		Logger:                   logger,
		Authorizer:               upstreamAuth,
	})
	if err != nil {
		return fmt.Errorf("build fetch client: %w", err)
	}

	// [[upstream_auth]]: a rule for a host the allowlist refuses, or for a
	// host a [[remap]] (the user's or a built-in one) maps to another
	// canonical host, could never match a request (requests are keyed and
	// matched under the canonical host); refuse to start rather than leave
	// the operator a scope that silently does nothing and clients that get
	// bare 401s.
	//
	// AIDEV-NOTE: parser.CanonicalHost is the function every request goes
	// through (user remaps, then built-ins); do not re-implement remap
	// matching here (final review F4). The remap check comes first: for a
	// remapped host its message (write the canonical host) is the useful one.
	for i, rule := range cfg.UpstreamAuth {
		if canon := parser.CanonicalHost(rule.Host); canon != rule.Host {
			return fmt.Errorf("upstream_auth[%d].host %q is remapped to the canonical host %q by [[remap]] (a configured or built-in rule), so the rule could never match; write host = %q", i, rule.Host, canon, canon)
		}
		if !fetchClient.HostAllowed(rule.Host) {
			return fmt.Errorf("upstream_auth[%d].host %q is not allowed by upstream.allowed_host_regex", i, rule.Host)
		}
	}

	// Single per-host limiter shared between the handler's miss path
	// and the freshness checker. SPEC §9.3 budget covers all upstream
	// pressure to a host, regardless of which code path generates it.
	hostLimiter := hostsem.New(cfg.Upstream.MaxConcurrentPerHost)

	// SPEC §7.4: the periodic freshness scheduler ctx — also the
	// LifetimeCtx for SPEC2 §7.5 adoption goroutines. Cancelling it
	// during shutdown propagates into in-flight verifier and member
	// fetches; SPEC2 §9.5 step 5 says staging dirs are then abandoned
	// for the next start-up sweep.
	freshCtx, freshCancel := context.WithCancel(context.Background())
	defer freshCancel()

	// SPEC2 §7.6 Phase 2 adoption wiring. When adoption.enabled = true,
	// build the keyring + verifier + adopter here; nil adopter means
	// freshness invalidates changed metadata for the next client fetch.
	var adopter *freshness.Adopter
	var keyring *gpg.Keyring
	if cfg.Adoption.Enabled {
		adopter, keyring, err = buildAdopter(cfg, c, fetchClient, hostLimiter, upstreamAuth, logger)
		if err != nil {
			return fmt.Errorf("build adopter: %w", err)
		}
	}

	// SPEC5 §9.7.7 in-memory adoption ring. Process-local; dropped
	// on restart. Capacity 50 events. The freshness package Records
	// into this ring at every adoption-completion site (success
	// AND failure) so the admin status page can show recent activity
	// even for failures, which leave no DB row.
	adoptionRing := observability.NewRing(50)

	// The checker and the adopter share the handler's rule set: inside a
	// scope their own 401/403 means "needs credentials", never "absent".
	ccfg := checkerConfig(freshCtx, cfg, c, fetchClient, hostLimiter, logger, adopter, adoptionRing)
	ccfg.UpstreamAuth = upstreamAuth
	freshChecker, err := freshness.New(ccfg)
	if err != nil {
		return fmt.Errorf("build freshness checker: %w", err)
	}
	// Spec C9: the suite reaper runs beside the checker, under its
	// lifetime, whatever gc.enabled says, and serves POST /forget.
	reaper, err := freshness.NewReaper(reaperConfig(cfg, c, freshChecker, logger))
	if err != nil {
		return fmt.Errorf("build suite reaper: %w", err)
	}
	// Changing to adoption-disabled mode also applies to snapshots left by
	// earlier runs. Complete the forgets before serving or starting freshness
	// and GC workers, even with GC/reaping disabled. GC later deletes the retired rows
	// and unreferenced blobs through its normal bounded passes.
	if !cfg.Adoption.Enabled {
		n, err := reaper.ForgetAdoptedAtStartup(ctx)
		if err != nil {
			return fmt.Errorf("forget adopted suites with adoption disabled: %w", err)
		}
		if n > 0 {
			logger.Info("adoption_disabled_suites_forgotten", "suites", n)
		}
	}

	hcfg := handlerConfig(cfg, parser, c, fetchClient, hostLimiter, logger, freshChecker, adopter)
	hcfg.Usage = usageStats
	hcfg.UpstreamAuth = upstreamAuth
	h, err := handler.New(hcfg)
	if err != nil {
		return fmt.Errorf("build handler: %w", err)
	}

	defer h.Close()

	// SPEC6 §2.2: when tls_mitm.enabled = true, materialize the CA
	// (load supplied or auto-generate per §4.2), build the leaf-cert
	// cache and the CONNECT pipeline, and install it on the handler
	// BEFORE Server.Serve starts accepting traffic. h.connect is read
	// concurrently from ServeHTTP and writing it after the listener
	// is up would race those reads — see Handler.SetConnectHandler.
	var mitmHandles *tlsMitmHandles
	if cfg.TlsMitm.Enabled {
		hs, err := wireTlsMitm(ctx, cfg, parser, fetchClient, h, logger, preloadedCA)
		if err != nil {
			return fmt.Errorf("build tls_mitm: %w", err)
		}
		mitmHandles = hs
	}

	scanner, err := integrity.New(integrity.Config{
		Cache:    c,
		Interval: cfg.Integrity.ValidateAtRestInterval.Duration,
		Workers:  cfg.Integrity.ValidateAtRestWorkers,
		Logger:   logger,
	})
	if err != nil {
		return fmt.Errorf("build integrity scanner: %w", err)
	}
	state := &readiness{ctx: ctx, required: 1, certs: serverCerts, mitm: mitmHandles}
	if tlsLn != nil || cfg.Cache.ListenTLS != "" {
		state.required++
	}
	if cfg.Admin.Enabled {
		state.required++
	}
	probe := health.Check{Cache: c, Ready: state.failure}

	// SPEC5 §9.7 admin listener. Built only when admin.enabled.
	// BuildInfo is composed here because internal/admin cannot
	// import main (Go's internal/ rule) — main reads main.Version
	// + debug.ReadBuildInfo() and passes the value-type bridge.
	var adminSrv *admin.Server
	if cfg.Admin.Enabled {
		adminSrv, err = admin.New(admin.Config{
			Usage:                   usageStats,
			Cache:                   c,
			HealthCheck:             probe.Failure,
			GC:                      gcsvc,
			HostLimiter:             hostLimiter,
			Ring:                    adoptionRing,
			Registry:                metrics.Default,
			Logger:                  logger,
			BuildInfo:               buildInfo(),
			Admin:                   cfg.Admin,
			TLS:                     serverCerts.Config("admin"),
			ServerTLS:               serverCerts.Snapshots,
			ACME:                    serverCerts.ACMEStatus,
			StartTime:               time.Now(),
			ProxyAddr:               listenerAddress(plainLn, cfg.Cache.Listen),
			TLSAddr:                 listenerAddress(tlsLn, cfg.Cache.ListenTLS),
			AdminAddr:               listenerAddress(adminLn, cfg.Admin.Listen),
			TLSMITM:                 &tlsMitmProvider{h: mitmHandles},
			UpstreamAuth:            upstreamAuth,
			AdoptionArchitectures:   cfg.Adoption.Architectures,
			AdoptionAcceptAnySigner: cfg.Adoption.AcceptAnySigner,
			Keyring:                 &keyringProvider{k: keyring},
			Reconciler:              freshChecker,
			Forgetter:               reaper,
			CheckBackoff:            freshness.CheckBackoff,
		})
		if err != nil {
			return fmt.Errorf("build admin: %w", err)
		}
		defer func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = adminSrv.Shutdown(cleanupCtx)
		}()
		// SPEC5 §10.2: admin_authenticated emits the live user_count
		// from the post-admin.New authenticator. Skipped when
		// htpasswd_file is empty (admin is unauthenticated).
		if cfg.Admin.HtpasswdFile != "" {
			logger.Info("admin_authenticated",
				"htpasswd_file", cfg.Admin.HtpasswdFile,
				"user_count", adminSrv.UserCount())
		}
	}

	logger.Info("startup_preparation_complete")

	// All constructors, migrations, audits and the startup pool scan have
	// completed; the startup GC pass runs in gcsvc.Run, below.
	adminAddr := ""
	if cfg.Admin.Enabled {
		adminAddr = cfg.Admin.Listen
	}
	if err := bindApplicationListeners(ctx, &plainLn, &tlsLn, &adminLn, cfg.Cache.Listen, cfg.Cache.ListenTLS, adminAddr); err != nil {
		closeListeners()
		return fmt.Errorf("listen: %w", err)
	}
	if adminSrv != nil {
		adminSrv.SetListenerAddresses(plainLn.Addr().String(), tlsAddrString(tlsLn), adminLn.Addr().String())
	}

	// SPEC §7.4: start the periodic refresh scheduler. The scheduler
	// dispatches into Checker.Check, which uses the cache + fetch
	// client, so it must not outlive the handler-side drain — see
	// the freshCancel() / freshWG.Wait() ordering near shutdown.
	var freshWG sync.WaitGroup
	freshWG.Add(1)
	go func() {
		defer freshWG.Done()
		freshChecker.Run(freshCtx)
	}()
	freshWG.Add(1)
	go func() {
		defer freshWG.Done()
		runReaper(reaper, freshCtx)
	}()

	// SPEC2 §6.5 at-rest integrity scanner. Shares the freshCtx so the
	// shutdown sequence below cancels and drains it the same way as
	// the freshness scheduler — neither must outlive the cache. A zero
	// interval disables the scan; Scanner.Run returns immediately and
	// the WaitGroup completes without doing anything.
	var scannerWG sync.WaitGroup
	scannerWG.Add(1)
	go func() {
		defer scannerWG.Done()
		scanner.Run(freshCtx)
	}()

	// SPEC4 §9.6 periodic GC goroutine; it runs the startup GC pass
	// first (StartupScan left it pending). Shares freshCtx so the
	// shutdown sequence below cancels and drains it the same way as
	// the freshness scheduler and integrity scanner. When
	// gc.enabled = false, gcsvc.Run returns immediately.
	var gcWG sync.WaitGroup
	gcWG.Add(1)
	go func() {
		defer gcWG.Done()
		gcsvc.Run(freshCtx)
	}()

	// SPEC6 §9.7.6 tls_mitm_enabled_ca_undistributed refresher.
	// Wakes once per uptime hour, reads the rolling 30-minute
	// CONNECT outcome counter, and emits a Warn when the predicate
	// holds (failures >= 1 AND successes == 0) — surfacing
	// "operator turned on MITM but no client trusts the CA" to the
	// journal where it's actionable. Started only when MITM is
	// enabled (mitmHandles nil otherwise).
	var mitmWatchWG sync.WaitGroup
	if mitmHandles != nil {
		mitmWatchWG.Add(1)
		go func() {
			defer mitmWatchWG.Done()
			proxy.RunUndistributedCAWatch(freshCtx, mitmHandles.Stats, mitmUndistributedRefreshInterval, func(successes, failures int) {
				logger.Warn("tls_mitm_enabled_ca_undistributed",
					"window_minutes", 30,
					"tls_success_count", successes,
					"tls_failure_count", failures,
					"detail", "MITM is enabled and at least one TLS handshake failed in the last 30 minutes with zero successes — clients likely don't yet trust the CA; verify CA distribution to clients")
			})
		}()

		// SPEC6 §10.3 acu_mitm_cert_cache_size gauge refresher.
		// Cheap periodic sample (default 30s) since the gauge is
		// strictly observational; an off-by-30s reading is fine
		// for /metrics and the §10.4 status page. Drives the
		// gauge from the cache's true Size() so insert/evict
		// callbacks don't have to maintain a parallel counter.
		mitmWatchWG.Add(1)
		go func() {
			defer mitmWatchWG.Done()
			runCertCacheSizeRefresher(freshCtx, mitmHandles.CertCacheSize, mitmCertCacheSizeRefreshInterval)
		}()
	}

	cacheHandler := probe.ProxyHandler(clientAddresses.Wrap(h))
	plainSrv := newHTTPServer(cacheHandler, logger)
	var tlsSrv *http.Server
	if tlsLn != nil {
		tlsSrv = newHTTPServer(cacheHandler, logger)
		tlsSrv.TLSConfig = serverCerts.Config("cache")
	}

	// AIDEV-NOTE: errCh is buffered to (number of servers) so a goroutine
	// can always deliver its terminal error without blocking even if the
	// main goroutine has already moved on to shutdown.
	serverCerts.Start()
	errCh := make(chan error, 3)
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		logger.Info("http listener accepting", "addr", listenerAddress(plainLn, cfg.Cache.Listen))
		err := plainSrv.Serve(state.listener(plainLn))
		state.stopped.Store(true)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("http: %w", err)
			return
		}
		errCh <- nil
	}()

	if tlsSrv != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			logger.Info("https listener accepting", "addr", tlsLn.Addr().String())
			err := tlsSrv.ServeTLS(state.listener(tlsLn), "", "")
			state.stopped.Store(true)
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("https: %w", err)
				return
			}
			errCh <- nil
		}()
	}

	if adminSrv != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			logger.Info("admin listener accepting", "addr", listenerAddress(adminLn, cfg.Admin.Listen))
			err := adminSrv.Serve(state.listener(adminLn))
			state.stopped.Store(true)
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("admin: %w", err)
				return
			}
			errCh <- nil
		}()
	}

	// Block until either ctx is cancelled (signal received in production,
	// test-driven cancel in tests) or a listener fails before we asked it
	// to stop.
	var listenerErr error
	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	case err := <-serverCerts.err:
		listenerErr = err
	case err := <-errCh:
		if err != nil {
			listenerErr = err
			logger.Error("listener exited unexpectedly", "err", err)
		}
	}

	state.stopped.Store(true)

	// DNS cleanup can take minutes. Stop accepting application traffic first;
	// Close joins certificate workers after the listeners drain.
	serverCerts.Stop()

	// Spec C8 (phase C plan, design note 18): close the flip barrier
	// before anything drains. An adoption waiting in it abandons its commit
	// at once (and records nothing), held InRelease/Release requests are
	// answered, and no commit starts late in the stop window. A commit
	// already running is waited for below (waitAdoptionDrain).
	//
	// AIDEV-NOTE: the order is load-bearing (deferred minor C-28): before
	// the listeners shut down, so held requests are answered while they
	// still can be, and before the drain, so the drain never waits on a
	// barrier. TestServeListeners_ShutsDownWithTheBarrierOn is a smoke test
	// only: no daemon test reaches a flip in the barrier.
	adopter.FlipGate().Close()

	// SPEC §9.5 step 2: stop accepting (Shutdown closes the listener
	// before draining), then wait up to shutdownTimeout for in-flight
	// handlers to drain. Both listeners shut down concurrently under
	// the same deadline — sequential Shutdown would let the second
	// listener keep accepting while the first drained.
	//
	// Use a fresh ctx (not derived from the signal ctx, which is
	// already cancelled) so the deadline is real.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	// SPEC5 §9.5: admin listener shuts down FIRST. Its endpoints
	// read DB state (status page, refresher gauges) and a partial
	// shutdown of the proxy listener should not surface inconsistent
	// observability data to a scraper. Once shutdown begins,
	// /healthz starts returning 503 with X-Acu-Check-Failed:
	// shutdown so reverse-proxy probes steer traffic away.
	if adminSrv != nil {
		if err := adminSrv.Shutdown(shutdownCtx); err != nil {
			logger.Warn("admin shutdown returned error", "err", err)
		}
	}

	var sg sync.WaitGroup
	sg.Add(1)
	go func() {
		defer sg.Done()
		if err := plainSrv.Shutdown(shutdownCtx); err != nil {
			logger.Warn("http shutdown returned error", "err", err)
		}
	}()
	if tlsSrv != nil {
		sg.Add(1)
		go func() {
			defer sg.Done()
			if err := tlsSrv.Shutdown(shutdownCtx); err != nil {
				logger.Warn("https shutdown returned error", "err", err)
			}
		}()
	}
	sg.Wait()

	// Force-close any connection that did not drain within the budget
	// (e.g. a cache-hit ServeContent whose client is no longer reading,
	// wedging the handler write). This MUST happen before h.Close():
	// activeWG.Wait inside h.Close cannot finish while a handler is
	// stuck writing to a wedged client, and lifecycleCancel does not
	// help — only closing the conn does. Running this first bounds
	// slow-client shutdown by the drain budget instead of blocking
	// h.Close() indefinitely.
	if err := plainSrv.Close(); err != nil {
		logger.Warn("http force-close returned error", "err", err)
	}
	if tlsSrv != nil {
		if err := tlsSrv.Close(); err != nil {
			logger.Warn("https force-close returned error", "err", err)
		}
	}

	// SPEC6 §9.4 hijacked-CONNECT tunnel drain. http.Server.Close
	// neither waits for nor closes hijacked conns, so a stalled
	// CONNECT (client hijacks but never sends ClientHello) would
	// otherwise block h.Close → activeWG.Wait below for the full
	// 20s default HandshakeTimeout (§9.2) — well past any
	// reasonable drain budget. Manager.Drain cancels the manager parent ctx
	// (propagating to live tunnels' synthetic inner request ctxs),
	// waits up to the remaining shutdown budget for the in-flight
	// WG to drain, and on deadline expiry force-closes every
	// still-tracked conn so wedged tls.Handshake / bufio.Read
	// goroutines unwind. The 1s grace covers the post-force-close
	// unwind window. When MITM is disabled, mitmHandles is nil
	// and this block is skipped.
	if mitmHandles != nil && mitmHandles.Manager != nil {
		drainBudget := time.Duration(0)
		if dl, ok := shutdownCtx.Deadline(); ok {
			drainBudget = time.Until(dl)
			if drainBudget < 0 {
				drainBudget = 0
			}
		}
		if err := mitmHandles.Manager.Drain(drainBudget, tunnelDrainGrace); err != nil {
			// AIDEV-NOTE: ErrDrainDeadline here means a tunnel
			// goroutine remained wedged AFTER force-closing its
			// conn — i.e. blocked on something conn.Close does not
			// unblock (deadlocked channel write, etc.). h.Close
			// below still calls activeWG.Wait unbounded; in the
			// pathological case the daemon will appear hung on
			// shutdown. Surfacing this Warn is the operator's
			// signal to investigate; the alternative — bounding
			// h.Close — would mean dropping the cache integrity
			// guarantee that no goroutine is using the cache when
			// c.Close runs.
			logger.Warn("tunnel manager drain returned error", "err", err)
		}
	}

	// Stop the periodic freshness scheduler before h.Close so it does
	// not dispatch new Check() calls (which would Add to activeWG)
	// against a handler that's about to drain. Scheduler goroutines
	// already in flight in Check() are tracked by activeWG via the
	// handler's T1 wiring path, so they'll be drained by h.Close.
	freshCancel()
	freshWG.Wait()
	scannerWG.Wait()
	// SPEC4 §9.5 step 6a: GC goroutine is drained on the same
	// freshCtx cancellation. Wait for it to exit before c.Close()
	// so the writer goroutine isn't asked to run a GC batch
	// against a closing cache.
	gcWG.Wait()
	// SPEC6 §9.7.6 mitm refresher rides on the same freshCtx —
	// drained alongside the rest of the periodic-goroutine cohort.
	// When MITM is disabled, mitmWatchWG.Add was never called and
	// Wait returns immediately.
	mitmWatchWG.Wait()

	// SPEC §9.5 step 3: cancel any in-flight upstream fetches (which
	// outlive the request ctx by design — see handler.serveCacheMiss)
	// and wait for the goroutines to exit. After this returns, no
	// goroutine is using the cache, so the deferred c.Close() can run
	// without racing live writes.
	h.Close()

	// SPEC2 §9.5 step 5: drain in-flight adoption goroutines spawned
	// by the freshness Checker. freshCancel above already cancelled
	// the LifetimeCtx those goroutines run under, so they abandon
	// their upstream work, and an adoption that has not reached its
	// commit skips it; a commit already running is not cancelled (spec C4)
	// and can hold this Wait for up to the 5-minute commit timeout
	// (a supervisor stop timeout may SIGKILL first; SQLite
	// rolls the transaction back). This Wait makes the shutdown
	// deterministic before the cache is closed by the deferred
	// c.Close(); past adoptionDrainNotice it is explained in the journal.
	// No adoption is in the flip barrier any more: the gate was closed at
	// the signal.
	waitAdoptionDrain(freshChecker.WaitForAdoptions, adoptionDrainNotice, logger)

	wg.Wait()
	serverCerts.Close()
	logger.Info("apt-cacher-ultra stopped")
	return listenerErr
}

// buildAdopter constructs the Phase 2 §7.5 adopter: load the host apt
// keyring, compile [[trusted_signer]] regexes, and wire a Verifier into
// a freshness.Adopter. Called only when adoption.enabled = true.
//
// SPEC2 §7.6.1: an empty resulting keyring is a startup error iff
// require_signature = true (no key would satisfy any verification —
// the cache would never adopt and the operator would never see why
// without this gate). With require_signature = false the empty
// keyring is allowed, and that is all the setting does (spec C5
// rev 4): InRelease bodies without a decodable clearsign block are
// still rejected, and signed bodies fail with no_usable_signature
// (naming the empty keyring for an unpinned suite), except unpinned
// suites under accept_any_signer, which skip the keyring.
func buildAdopter(
	cfg *config.Config,
	c *cache.Cache,
	fetchClient *fetch.Client,
	hostLimiter *hostsem.Sem,
	upstreamAuth *upstreamauth.Set,
	logger *slog.Logger,
) (*freshness.Adopter, *gpg.Keyring, error) {
	dirs := append([]string{}, keyringDirs...)
	dirs = append(dirs, cfg.Adoption.KeyringDirs...)
	var embedded []gpg.EmbeddedSource
	if keyringEmbeddedSources != nil {
		embedded = keyringEmbeddedSources()
	}
	keyring, err := gpg.LoadKeyringWithEmbedded(dirs, embedded, logger)
	if err != nil {
		return nil, nil, fmt.Errorf("load apt keyring: %w", err)
	}
	// Empty-keyring guard: only fail closed when verification would
	// actually need a key. accept_any_signer routes unpinned suites
	// through the bypass branch (no keyring consulted), so an empty
	// keyring is workable for the non-pinned case under that mode.
	// Pinned suites with no resolvable key still fail at adoption time
	// with no_usable_signature — the right surface for "you supplied a
	// pin but no key satisfies it."
	if keyring.Empty() && cfg.Adoption.RequireSignature && !cfg.Adoption.AcceptAnySigner {
		return nil, nil, errors.New("apt keyring is empty and adoption.require_signature = true; refusing to start (no key would satisfy any verification — populate /etc/apt/trusted.gpg.d/, /etc/apt/keyrings/, or /usr/share/keyrings/, or set adoption.accept_any_signer = true to delegate trust to the apt clients)")
	}

	pins, err := compilePins(cfg.TrustedSigners)
	if err != nil {
		return nil, nil, fmt.Errorf("compile [[trusted_signer]] blocks: %w", err)
	}

	verifier, err := gpg.NewVerifier(gpg.VerifierConfig{
		Keyring:          keyring,
		Pins:             pins,
		RequireSignature: cfg.Adoption.RequireSignature,
		RequirePinned:    cfg.Adoption.RequirePinnedSigner,
		AllowShortKeyID:  cfg.Adoption.AllowShortKeyID,
		AcceptAnySigner:  cfg.Adoption.AcceptAnySigner,
		Logger:           logger,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("build verifier: %w", err)
	}

	// Spec C8: the flip barrier. The handler registers anchor serves with
	// the same gate (Adopter.FlipGate); 0s disables it.
	flipGate, err := flipgate.New(flipgate.Config{Quiet: cfg.Adoption.FlipQuietPeriod.Duration})
	if err != nil {
		return nil, nil, fmt.Errorf("build flip barrier: %w", err)
	}

	adopter, err := freshness.NewAdopter(freshness.AdoptionConfig{
		Cache:                          c,
		Fetcher:                        fetchClient,
		Verifier:                       verifier,
		HostLimiter:                    hostLimiter,
		MaxConcurrent:                  cfg.Freshness.MaxConcurrentAdoptions,
		MaxDuration:                    cfg.Adoption.MaxDuration.Duration,
		FlipGate:                       flipGate,
		HotPackagesWindow:              cfg.HotPackages.Window.Duration,
		HotPrefetchBudget:              cfg.Adoption.HotPrefetchBudget.Duration,
		MaxVersionsPerPackage:          cfg.Retention.MaxVersionsPerPackage,
		HeartbeatInterval:              cfg.GC.HeartbeatInterval.Duration,
		Architectures:                  cfg.Adoption.Architectures,
		TolerateOptionalMemberFailures: cfg.Adoption.TolerateOptionalMemberFailures,
		MemberRetryCount:               cfg.Adoption.MemberRetryCount,
		MemberRetryDelay:               cfg.Adoption.MemberRetryDelay.Duration,
		RepairSkippedMembers:           cfg.Adoption.RepairSkippedMembers,
		RequiredArchitectures:          cfg.Adoption.RequiredArchitectures,
		AdoptUnsigned:                  cfg.Adoption.AdoptUnsigned,
		WholePackageLists:              !cfg.Adoption.WritePackageListDifferences,
		UpstreamAuth:                   upstreamAuth,
		Logger:                         logger,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("new adopter: %w", err)
	}
	if err := applyE2EHooks(adopter, logger); err != nil {
		return nil, nil, fmt.Errorf("e2e hooks: %w", err)
	}

	logger.Info("phase2 adoption enabled",
		"keyring_keys", keyring.Size(),
		"trusted_signer_blocks", len(pins),
		"require_pinned_signer", cfg.Adoption.RequirePinnedSigner,
		"adopt_unsigned", adopter.AdoptsUnsigned(),
		"allow_short_keyid", cfg.Adoption.AllowShortKeyID,
		"accept_any_signer", cfg.Adoption.AcceptAnySigner,
		"tolerate_optional_member_failures", cfg.Adoption.TolerateOptionalMemberFailures,
		"member_retry_count", cfg.Adoption.MemberRetryCount,
		"member_retry_delay", cfg.Adoption.MemberRetryDelay.Duration,
		"repair_skipped_members", cfg.Adoption.RepairSkippedMembers,
		"write_package_list_differences", adopter.WritesPackageListDifferences(),
		"required_architectures", cfg.Adoption.RequiredArchitectures,
		"max_concurrent_adoptions", cfg.Freshness.MaxConcurrentAdoptions,
		"max_duration", cfg.Adoption.MaxDuration.Duration,
		"flip_quiet_period", cfg.Adoption.FlipQuietPeriod.Duration,
		"hot_packages_window", cfg.HotPackages.Window.Duration,
		"hot_prefetch_budget", cfg.Adoption.HotPrefetchBudget.Duration,
	)
	return adopter, keyring, nil
}

// gcDisabledDetail is the gc_disabled WARN's detail: what gc.enabled =
// false stops, and whether suite reaping still runs — it does whatever
// gc.enabled says, unless gc.suite_idle_ttl is "0s" (spec C9) — and, when
// it does not, what still deletes.
//
// AIDEV-NOTE: final review spec m7. For an operator who set gc.enabled =
// false to keep everything, this is the one in-product line at the first
// 1.1.0 start, an hour before the reaper's first run; it must not imply
// that nothing is deleted. With "0s" too (the final fix wave's re-review,
// logging minor 2) two deleters remain: cap eviction, at the global cap
// only (createSuiteTx: a suite with no current snapshot, not requested
// for suiteEvictIdle; the per-host cap only refuses), and the reaper's
// daily orphan-marker sweep, which runOnce runs whatever the TTL (only
// reaping is gated on it). Any other TTL keeps the line's "suite reaping
// still runs"; "0s" there says "turns it off", not "keeps idle suites",
// since cap eviction still takes idle suites.
func gcDisabledDetail(suiteIdleTTL time.Duration) string {
	const detail = "gc.enabled = false: orphan blobs and displaced snapshots will not be reaped; " +
		"pool/ size grows unboundedly with rolling adoptions"
	if suiteIdleTTL == 0 {
		return detail + `; suite reaping is off too (gc.suite_idle_ttl = "0s"), but still deleted are suites ` +
			`evicted at the freshness.max_suites total cap (no current snapshot, not requested for 24h) and, ` +
			`daily, signed-seen records of untracked paths last seen over a year ago`
	}
	return detail + fmt.Sprintf(`; suite reaping still runs: gc.suite_idle_ttl = %s reaps the suites no client asked for in that long ("0s" turns it off)`,
		suiteIdleTTL)
}

// upstreamAuthStartRule is one [[upstream_auth]] rule as the start line
// shows it: never the credentials file's path or anything read from it.
type upstreamAuthStartRule struct {
	Host        string `json:"host"`
	PathPrefix  string `json:"path_prefix"`
	ClientAuth  string `json:"client_auth"`
	Credentials bool   `json:"credentials"` // a credentials_file is configured
}

// upstreamAuthStartAttrs is the "apt-cacher-ultra starting" line's
// upstream_auth field: each rule's host, path_prefix, client_auth ("none"
// when unset) and whether it has a credentials_file. Nothing without rules,
// so the line of a daemon without [[upstream_auth]] is unchanged.
func upstreamAuthStartAttrs(rules []config.UpstreamAuthRule) []any {
	if len(rules) == 0 {
		return nil
	}
	out := make([]upstreamAuthStartRule, 0, len(rules))
	for _, r := range rules {
		clientAuth := r.ClientAuth
		if clientAuth == "" {
			clientAuth = "none"
		}
		out = append(out, upstreamAuthStartRule{
			Host:        r.Host,
			PathPrefix:  r.PathPrefix,
			ClientAuth:  clientAuth,
			Credentials: r.CredentialsFile != "",
		})
	}
	return []any{"upstream_auth", out}
}

// warnSuiteCaps logs WARN suite_caps_exceeded at startup when new suites
// are refused: the suite table holds more than freshness.max_suites rows
// (a lowered cap, or an upgraded v6 table), or a canonical host holds at
// least a tenth of it (ruling PD-12, narrowing PD-8). Above the global cap
// every creation attempt is refused but still evicts one suite idle for
// 24 h, so the table converges; a host at its cap never evicts and waits
// for the suite reaper (gc.suite_idle_ttl, 30 days by default; spec C9). A
// read error is logged and otherwise ignored: the caps hold either way.
//
// AIDEV-NOTE: a table at exactly the global cap logs nothing. That is
// normal operation for a full cache — a new suite evicts an idle one and
// is refused only when none qualifies (suite_seed_rejected says so at
// runtime) — and warning on every restart would steer operators to raise
// max_suites needlessly (PD-12).
func warnSuiteCaps(ctx context.Context, c *cache.Cache, maxSuites int, logger *slog.Logger) {
	// Validate keeps max_suites >= 10; an unvalidated configuration (the
	// tests' minimalCfg) has 0, which means no cap here, not "exceeded"
	// (deferred minor D-45).
	if maxSuites <= 0 {
		return
	}
	perHost := maxSuites / 10
	u, err := c.SuiteCapUsage(ctx, perHost)
	if err != nil {
		logger.Warn("suite_cap_usage_read_failed", "err", err)
		return
	}
	if u.Total <= maxSuites && u.HostsAtCap == 0 {
		return
	}
	logger.Warn("suite_caps_exceeded",
		"suites", u.Total,
		"max_suites", maxSuites,
		"hosts_at_cap", u.HostsAtCap,
		"per_host_cap", perHost,
		"fullest_host", u.FullestHost,
		"fullest_host_suites", u.FullestHostRows,
	)
}

// reaperConfig is the suite reaper's configuration (spec C9, C11:
// gc.suite_idle_ttl). Factored out, like checkerConfig, for the wiring
// tests.
func reaperConfig(cfg *config.Config, c *cache.Cache, checker *freshness.Checker, logger *slog.Logger) freshness.ReaperConfig {
	return freshness.ReaperConfig{Cache: c, Checker: checker, IdleTTL: cfg.GC.SuiteIdleTTL.Duration, Logger: logger}
}

// checkerConfig is the freshness checker's configuration (spec C4, C11:
// freshness.max_suites bounds the scheduler's queues). Factored out, like
// handlerConfig, for the wiring tests.
func checkerConfig(lifetimeCtx context.Context, cfg *config.Config, c *cache.Cache, fetchClient *fetch.Client,
	hostLimiter *hostsem.Sem, logger *slog.Logger, adopter *freshness.Adopter, ring *observability.Ring) freshness.Config {
	return freshness.Config{
		Cache:               c,
		Fetcher:             fetchClient,
		HostLimiter:         hostLimiter,
		Cooldown:            cfg.Freshness.Cooldown.Duration,
		Refresh:             cfg.Freshness.PeriodicRefresh.Duration,
		MaxSuites:           cfg.Freshness.MaxSuites,
		Adopter:             adopter,
		LifetimeCtx:         lifetimeCtx,
		Logger:              logger,
		AdoptionRing:        ring,
		GPGReasonClassifier: gpg.ClassifyVerifyErr,
	}
}

// handlerConfig assembles the request handler's configuration. The flip
// barrier is the adopter's — nil with adoption disabled — so anchor serves
// and commits meet at one gate (spec C8); retained by-hash searches the
// displaced snapshots GC keeps (gc.keep_displaced).
func handlerConfig(
	cfg *config.Config,
	parser *proxy.Parser,
	c *cache.Cache,
	fetchClient *fetch.Client,
	hostLimiter *hostsem.Sem,
	logger *slog.Logger,
	freshChecker *freshness.Checker,
	adopter *freshness.Adopter,
) handler.Config {
	// Spec C3: the checker holds an evicted suite's mutex. A nil checker
	// must stay a nil interface (a typed nil would be called).
	var guard cache.SuiteGuard
	if freshChecker != nil {
		guard = freshChecker
	}
	// Spec C10: strict mode waits for the checker's adoptions in flight;
	// with adoption disabled there are none (nil: no wait).
	var adoptions handler.AdoptionWaiter
	if freshChecker != nil && adopter != nil {
		adoptions = freshChecker
	}
	// Request-time revalidation (freshness.revalidate_wait): the same
	// check a client's request triggers, run before the anchor is served.
	// A nil checker must stay a nil interface here too.
	var revalidator handler.Revalidator
	if freshChecker != nil {
		revalidator = freshChecker
	}
	return handler.Config{
		Parser:                parser,
		Cache:                 c,
		Fetch:                 fetchClient,
		HostLimiter:           hostLimiter,
		Logger:                logger,
		Freshness:             freshChecker,
		Serve:                 cfg.Serve,
		RefuseUnvouchedDebs:   cfg.Integrity.RefuseUnvouchedDebs,
		AdoptionEnabled:       cfg.Adoption.Enabled,
		AdoptionArchitectures: cfg.Adoption.Architectures,
		FlipGate:              adopter.FlipGate(),
		KeepDisplaced:         cfg.GC.KeepDisplaced,
		MaxSuites:             cfg.Freshness.MaxSuites,
		SuiteGuard:            guard,
		Adoptions:             adoptions,
		Revalidator:           revalidator,
		RevalidateWait:        cfg.Freshness.RevalidateWait.Duration,
		// The client check of [[upstream_auth]] client_auth scopes; the rule
		// set itself is added by serveListeners. Checks get their own per-host
		// limit, so they never wait behind downloads. One budget,
		// CheckTimeout (a connect plus an idle read, capped at 30 s, apt's
		// own timeout), starts before a check asks for its slot and covers
		// the wait and the probe; running out is 502 auth_check_failed. The
		// client's own request ending first still ends the check.
		Prober: fetchClient,
		// Named apart from "host_slot" so a wait for a check slot carries its
		// own name in any wait tracker the context has. Check slots are taken
		// under client request contexts, which have none (TrackWait does
		// nothing there), so the name is not visible in
		// background_work_in_progress or the stall diagnostics today.
		CheckLimiter: hostsem.NewNamed(cfg.Upstream.MaxConcurrentPerHost, "auth_check_slot"),
		CheckTimeout: min(cfg.Upstream.ConnectTimeout.Duration+cfg.Upstream.IdleReadTimeout.Duration, 30*time.Second),
	}
}

// adoptionDrainNotice is how long the shutdown waits on in-flight
// adoptions before it explains the wait (deferred minor B-64).
const adoptionDrainNotice = 2 * time.Second

// waitAdoptionDrain runs wait (the adoption drain) and, once it has run
// for notice, logs shutdown_waiting_for_adoptions at INFO (once), so a
// slow stop is explained in the journal: the drain waits for adoption,
// repair and reconcile goroutines, and a commit already running is never
// cancelled and may take up to the 5-minute commit timeout. It returns
// when wait does; a panicking wait is logged with its stack (deferred
// minor C-30) and the shutdown carries on.
//
// AIDEV-NOTE: the 5-minute figure here, in the notice's detail, in the
// drain comment above and in docs/log-fields.md and docs/configuration.md
// is freshness's unexported commitTimeout (internal/freshness/adoption.go):
// change them together (deferred minor C-33).
func waitAdoptionDrain(wait func(), notice time.Duration, logger *slog.Logger) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				logger.Error("shutdown_wait_panicked", "panic", r, "stack", string(debug.Stack()))
			}
		}()
		wait()
	}()
	timer := time.NewTimer(notice)
	defer timer.Stop()
	select {
	case <-done:
		return
	case <-timer.C:
		logger.Info("shutdown_waiting_for_adoptions",
			"waited", notice,
			"detail", "an adoption, repair or reconcile is still finishing: a commit already running is never cancelled (spec C4) and takes at most the 5-minute commit timeout; other work stops at its next cancellation point")
	}
	<-done
}

// keyringProvider adapts a *gpg.Keyring to admin.KeyringProvider so
// the admin package can render the loaded entities without importing
// internal/gpg.
type keyringProvider struct {
	k *gpg.Keyring
}

func (p *keyringProvider) KeyringSnapshot() []admin.KeyringEntrySnapshot {
	if p == nil || p.k == nil {
		return nil
	}
	entries := p.k.Entries()
	out := make([]admin.KeyringEntrySnapshot, 0, len(entries))
	for _, e := range entries {
		subs := append([]string(nil), e.SubkeyFingerprints...)
		out = append(out, admin.KeyringEntrySnapshot{
			PrimaryFingerprint: e.PrimaryFingerprint,
			PrimaryUID:         e.PrimaryUID,
			SourcePath:         e.SourcePath,
			SubkeyFingerprints: subs,
		})
	}
	return out
}

// compilePins translates the validated config.TrustedSigner blocks
// into runtime gpg.SignerPin values: regex compiled once, fingerprints
// canonicalized to uppercase. config.Validate has already enforced
// regex syntax and 40-char-hex fingerprints, so unexpected errors
// here are surface-level and worth bubbling up.
func compilePins(in []config.TrustedSigner) ([]gpg.SignerPin, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]gpg.SignerPin, 0, len(in))
	for i, ts := range in {
		re, err := regexp.Compile(ts.MatchCanonicalHost)
		if err != nil {
			return nil, fmt.Errorf("trusted_signer[%d].match_canonical_host: %w", i, err)
		}
		fps := make(map[string]struct{}, len(ts.Fingerprints))
		for _, fp := range ts.Fingerprints {
			fps[strings.ToUpper(fp)] = struct{}{}
		}
		out = append(out, gpg.SignerPin{
			HostRegex:    re,
			Fingerprints: fps,
		})
	}
	return out, nil
}

func tlsAddrString(ln net.Listener) string {
	if ln == nil {
		return ""
	}
	return ln.Addr().String()
}

// buildInfo composes the SPEC5 §10.4.7 BuildInfo from main.Version
// (Makefile-injected via -ldflags) and runtime/debug.ReadBuildInfo
// (Go toolchain populates GoVersion + VCS revision automatically).
// Called once at startup and passed into the admin listener.
func buildInfo() admin.BuildInfo {
	bi := admin.BuildInfo{Version: Version}
	if di, ok := debug.ReadBuildInfo(); ok {
		bi.GoVersion = di.GoVersion
		for _, s := range di.Settings {
			if s.Key == "vcs.revision" {
				bi.VCSRevision = s.Value
				break
			}
		}
	}
	return bi
}

// newHTTPServer builds a *http.Server with the timeouts SPEC §9 implies.
// Notably there is no WriteTimeout: a large .deb stream is allowed to take
// arbitrarily long; the per-fetch budget belongs to fetch.TotalTimeout. A
// ReadHeaderTimeout *is* set because slowloris-style header dribbling is
// not part of any legitimate apt workload, and an IdleTimeout caps the
// lifetime of a keep-alive socket that an inbound client leaves idle —
// without it, an unauthenticated peer can hold file descriptors open
// indefinitely.
func newHTTPServer(h http.Handler, logger *slog.Logger) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
}

// wireTlsMitm assembles the SPEC6 §2.2 CONNECT pipeline and
// attaches it to the handler. Called from serveListeners when
// `tls_mitm.enabled = true`. The function performs:
//
//  1. CA materialization via tlsmitm.LoadOrGenerate (§4.2 — supplied
//     path or auto-generate under flock).
//  2. Leaf-cert cache wiring with a per-host generator that signs
//     ECDSA P-256 or RSA-2048 leaves per the configured leaf algo.
//  3. Signing-gate construction from the configured RE2 regex
//     (nil when the regex is empty, matching §5.1.2 vacuous-true).
//  4. proxy.NewConnectHandler with Dispatch=h.ServeHTTP — the
//     synthetic GET/HEAD recurses back through the existing
//     handler pipeline (Parse → Remap → cache lookup → fetch).
//  5. handler.SetConnectHandler under the BEFORE-Serve invariant.
//
// Step 5 is the wiring's load-bearing constraint: writing
// h.connect after the listener has started accepting traffic
// would race ServeHTTP's read of the same field.
// tlsMitmHandles bundles what wireTlsMitm hands back to the caller
// — the connect-outcome stats counter (for the §9.7.6 refresher),
// a closure that reports the current cert-cache size (for the §10.3
// acu_mitm_cert_cache_size gauge refresher), and the §10.4 status
// page snapshot inputs (CA source/fingerprint/expiry/regex,
// capacity).
type tlsMitmHandles struct {
	Stats *proxy.ConnectStats
	// CertCacheSize returns the current entry count. Implemented
	// as a closure rather than passing the *tlsmitm.Cache pointer
	// so callers don't need to import tlsmitm just for size.
	CertCacheSize func() int

	// SPEC6 §10.4 status-page inputs. These are stable across the
	// daemon's lifetime (the CA does not rotate without a restart),
	// so the snapshot copies them rather than holding the *CA.
	CASource            string
	CAFingerprintSHA256 string
	CANotBeforeUnixTime int64
	CANotAfterUnixTime  int64
	EffectiveAllowlist  string
	CertCacheCapacity   int

	// Manager is the SPEC6 §9.4 hijacked-CONNECT tunnel manager.
	// Constructed here with a parent ctx derived from the daemon
	// ctx so master-ctx cancellation propagates to live tunnels;
	// the daemon's shutdown sequence calls Manager.Drain between
	// http.Server.Close and Handler.Close to bound hijacked-conn
	// drain by the shutdown deadline (force-closing still-tracked
	// conns at deadline expiry).
	Manager *proxy.TunnelManager
}

func wireTlsMitm(ctx context.Context, cfg *config.Config, parser *proxy.Parser, fetchClient *fetch.Client, h *handler.Handler, logger *slog.Logger, preloadedCA *tlsmitm.CA) (*tlsMitmHandles, error) {
	tmCfg := cfg.TlsMitm

	// Production calls loadMitmCA before the proxy bind (SPEC6
	// §9.5 step 2); the result is threaded down here so we don't
	// LoadOrGenerate twice. Tests calling serveListeners directly
	// pass nil, in which case we materialize the CA on the spot —
	// the bind-then-fail concern doesn't apply to them.
	ca := preloadedCA
	if ca == nil {
		var err error
		ca, err = tlsmitm.LoadOrGenerate(tlsmitm.LoadOptions{
			SuppliedCertPath:     tmCfg.CaCert,
			SuppliedKeyPath:      tmCfg.CaKey,
			StorageDir:           cfg.EffectiveCaStorageDir(),
			AllowedHostRegex:     tmCfg.AllowedHostRegex,
			AllowUnconstrainedCA: tmCfg.AllowUnconstrainedCA,
			CALifetime:           tmCfg.CACertLifetime.Duration,
			LockTimeout:          caLockTimeoutForTest,
			LogFn: func(level, event string, fields map[string]any) {
				emitTlsMitmLog(logger, level, event, fields)
			},
		})
		if err != nil {
			return nil, err
		}
	}

	leafAlg, err := tlsmitm.ParseLeafAlgorithm(tmCfg.LeafAlgorithm)
	if err != nil {
		return nil, fmt.Errorf("invalid leaf_algorithm: %w", err)
	}
	leafLifetime := tmCfg.LeafCertLifetime.Duration
	leafAlgoLabel := leafAlg.String()
	// Wrap the gen function so each successful issuance bumps
	// acu_mitm_cert_issued_total{algorithm} AND emits the §10.2
	// `mitm_cert_issued` Debug log. Errors are not counted or logged
	// here — they're already captured by acu_mitm_connect_total
	// with outcome=cert_gen_failed.
	//
	// The Debug log is emitted BEFORE returning to LeafCache, which
	// then runs Cache.insert under its mutex — this satisfies §10.2's
	// "before insertion into the cache" ordering.
	lifetimeSeconds := int64(leafLifetime.Seconds())
	leafCache, err := tlsmitm.NewCache(tmCfg.CertCacheSize, func(host string) (*tls.Certificate, error) {
		genStart := time.Now()
		cert, err := tlsmitm.GenerateLeaf(host, ca.TLSCert, leafAlg, leafLifetime, genStart)
		if err != nil {
			return nil, err
		}
		genDur := time.Since(genStart)
		proxy.RecordCertIssued(leafAlgoLabel)
		emitTlsMitmLog(logger, "debug", "mitm_cert_issued", map[string]any{
			"host":             host,
			"algorithm":        leafAlgoLabel,
			"lifetime_seconds": lifetimeSeconds,
			"gen_duration_ms":  genDur.Milliseconds(),
		})
		// SPEC6 §10.4: status-page "Last cert issued" feed. The
		// host literal is the CONNECT target (single-SAN per
		// §5.1.4), so this is the same string the operator typed
		// (or what their client requested).
		proxy.NoteCertIssued(host, time.Now())
		// §11 F17 clock-skew detection lives in ServeCONNECT
		// after LeafCache.Get so it fires on every CONNECT
		// (issuance AND cache-reuse). Doing it here would skip
		// the cache-hit path, which is the more likely site for
		// a cached cert with future NotBefore to surface.
		return cert, nil
	})
	if err != nil {
		return nil, err
	}
	// SPEC6 §10.3 cache-side metric hooks + §10.2 eviction log.
	// Lookup hook fires hit/miss; evict hook fires lru/expired;
	// capacity is set once. Size is updated periodically by the
	// gauge refresher goroutine started in serveListeners.
	//
	// SPEC6 §10.2 mandates a `mitm_cert_cache_evicted` Info log
	// with fields {host, reason, age_seconds} on every eviction.
	// Both fires from this single callback so the metric counter
	// and the log line stay 1:1 with the cache's internal evict
	// event — no chance of one firing without the other.
	leafCache.SetOnLookup(proxy.RecordCertCacheLookup)
	leafCache.SetOnEvict(func(host string, reason tlsmitm.EvictReason, ageSeconds float64) {
		proxy.RecordCertEvicted(string(reason))
		emitTlsMitmLog(logger, "info", "mitm_cert_cache_evicted", map[string]any{
			"host":        host,
			"reason":      string(reason),
			"age_seconds": ageSeconds,
		})
	})
	proxy.SetCertCacheCapacity(tmCfg.CertCacheSize)
	proxy.SetCANotAfterUnixtime(ca.Cert.NotAfter.Unix())
	proxy.SetCertCacheSize(leafCache.Size())

	var signingGate func(string) bool
	if tmCfg.AllowedHostRegex != "" {
		re, err := regexp.Compile(tmCfg.AllowedHostRegex)
		if err != nil {
			// Validate already compiled it; this should be unreachable.
			return nil, fmt.Errorf("compile tls_mitm.allowed_host_regex: %w", err)
		}
		signingGate = func(literalHost string) bool {
			return re.MatchString(literalHost)
		}
	}

	tlsTemplate := &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
	}
	stats := proxy.NewConnectStats()
	// SPEC6 §9.4 tunnel manager. Parent ctx is derived from the
	// daemon ctx so SIGINT/SIGTERM-driven cancellation reaches every
	// live tunnel via the synthetic inner request ctx; the daemon's
	// shutdown sequence also calls Manager.Drain explicitly to bound
	// drain by the shutdown deadline and force-close stalled conns.
	tunnelMgr := proxy.NewTunnelManager(ctx)
	connectHandler, err := proxy.NewConnectHandler(proxy.HandlerDeps{
		CA:             ca,
		LeafCache:      leafCache,
		SigningGate:    signingGate,
		FetchGate:      fetchClient.HostAllowed,
		Canonicalize:   parser.CanonicalHost,
		Dispatch:       h.ServeHTTP,
		TLSConfig:      tlsTemplate,
		Stats:          stats,
		Manager:        tunnelMgr,
		ClockSkewNowFn: clockSkewNowForTest,
		LogFn: func(level, event string, fields map[string]any) {
			emitTlsMitmLog(logger, level, event, fields)
		},
	})
	if err != nil {
		return nil, err
	}
	h.SetConnectHandler(connectHandler)

	// SPEC6 §5.3 tls_mitm_enabled startup loud-config Info.
	// match_count is the count of Remap-canonical-host literals
	// that pass the EFFECTIVE allowlist — i.e. the §5.1.2
	// conjunction of the literal-host signing gate
	// (`tls_mitm.allowed_host_regex`) AND the canonical-host
	// fetch gate (`upstream.allowed_host_regex`). Counting only
	// the signing gate would be misleading when a wide MITM regex
	// is paired with a narrow upstream allowlist, since every
	// CONNECT for a host the fetch gate rejects ends in
	// `denied_gate=fetch` regardless of how permissive the
	// signing gate is. When both gates are vacuous-true, all
	// canonical hosts match.
	//
	// The pair is a sanity-check, NOT a correctness primitive — a
	// gate that matches zero of the closed canonical-host set may
	// still legitimately match the operator's intended hostname
	// (which need not be among the known canonicals).
	canonicalHosts := parser.CanonicalHosts()
	fetchGate := fetchClient.HostAllowed
	matchCount := 0
	for _, h := range canonicalHosts {
		if signingGate != nil && !signingGate(h) {
			continue
		}
		if !fetchGate(h) {
			continue
		}
		matchCount++
	}
	logger.Info("tls_mitm_enabled",
		"source", ca.Source.String(),
		"fingerprint_sha256", ca.FingerprintSHA256,
		"not_after_unixtime", ca.Cert.NotAfter.Unix(),
		"name_constraints", len(ca.NameConstraints) > 0,
		"allowed_host_regex_set", tmCfg.AllowedHostRegex != "",
		"match_count", matchCount,
		"total_canonical_hosts", len(canonicalHosts),
	)
	if tmCfg.AllowedHostRegex != "" {
		logger.Info("tls_mitm_narrowing_regex_set",
			"allowed_host_regex", tmCfg.AllowedHostRegex,
			"upstream_allowed_host_regex", cfg.Upstream.AllowedHostRegex,
		)
	}
	return &tlsMitmHandles{
		Stats:               stats,
		CertCacheSize:       leafCache.Size,
		CASource:            ca.Source.String(),
		CAFingerprintSHA256: ca.FingerprintSHA256,
		CANotBeforeUnixTime: ca.Cert.NotBefore.Unix(),
		CANotAfterUnixTime:  ca.Cert.NotAfter.Unix(),
		EffectiveAllowlist:  tmCfg.AllowedHostRegex,
		CertCacheCapacity:   tmCfg.CertCacheSize,
		Manager:             tunnelMgr,
	}, nil
}

// tlsMitmProvider adapts a *tlsMitmHandles into the
// admin.TLSMITMProvider interface. Stable inputs (CA source,
// fingerprint, capacity) are captured at construction; live signals
// (cert cache size, last-issued, hit rate) are sampled per call so
// the status page reflects current state. nil receiver returns the
// disabled snapshot — supports the tls_mitm.enabled = false branch
// uniformly.
type tlsMitmProvider struct {
	h *tlsMitmHandles
}

func (p *tlsMitmProvider) TLSMITMSnapshot() admin.TLSMITMSnapshot {
	if p == nil || p.h == nil {
		return admin.TLSMITMSnapshot{Enabled: false}
	}
	hits, misses := proxy.CertHitRate60s()
	host, at, _ := proxy.LastCertIssued()
	return admin.TLSMITMSnapshot{
		Enabled:             true,
		CASource:            p.h.CASource,
		CAFingerprintSHA256: p.h.CAFingerprintSHA256,
		CANotAfterUnixTime:  p.h.CANotAfterUnixTime,
		EffectiveAllowlist:  p.h.EffectiveAllowlist,
		CertCacheSize:       p.h.CertCacheSize(),
		CertCacheCapacity:   p.h.CertCacheCapacity,
		LastIssuedHost:      host,
		LastIssuedAt:        at,
		HitRate60sHits:      hits,
		HitRate60sMisses:    misses,
	}
}

// runCertCacheSizeRefresher wakes at every `interval` boundary and
// writes the current cache size to the §10.3
// acu_mitm_cert_cache_size gauge. Returns when ctx is cancelled.
// One initial sample fires on entry so the gauge is populated
// immediately rather than after the first tick.
func runCertCacheSizeRefresher(ctx context.Context, sizer func() int, interval time.Duration) {
	if sizer == nil || interval <= 0 {
		return
	}
	proxy.SetCertCacheSize(sizer())
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			proxy.SetCertCacheSize(sizer())
		}
	}
}

// emitTlsMitmLog forwards a structured event from internal/proxy or
// internal/proxy/tlsmitm to the daemon's slog.Logger. The event
// names + level strings are spec-locked (§10.1, §10.2) — main.go
// is just a transport.
func emitTlsMitmLog(logger *slog.Logger, level, event string, fields map[string]any) {
	attrs := make([]any, 0, len(fields)*2)
	for k, v := range fields {
		attrs = append(attrs, k, v)
	}
	switch level {
	case "error":
		logger.Error(event, attrs...)
	case "warn":
		logger.Warn(event, attrs...)
	case "debug":
		logger.Debug(event, attrs...)
	default:
		logger.Info(event, attrs...)
	}
}

func newLogger(c config.LogConfig, w io.Writer) *slog.Logger {
	var level slog.Level
	switch c.Level {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{
		Level: level,
		// Drop slog's built-in top-level "time" attribute: we log to
		// stderr, which the logging daemon (systemd-journald / syslog)
		// already timestamps on ingest, so emitting our own would double
		// the timestamp on every line. groups check keeps any nested
		// user attr literally named "time" intact.
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	}
	// "text" is the default (see config.Defaults); "json" is opt-in for
	// structured/machine ingestion. An empty/unset Format yields text so a
	// zero-value LogConfig matches the documented default.
	if c.Format == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}
