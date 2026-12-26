// Package fetch is the upstream HTTP client. It enforces SPEC §6.6
// hardening (host allowlist + post-resolution deny CIDRs) before any
// connection, and implements SPEC §6.3 resumable Range retries with
// If-Range validators for transient upstream failures.
//
// The package is decoupled from cache.BlobWriter: callers hand Fetch any
// FetchDst implementation (an io.Writer with Written/Truncate hooks).
// That keeps the fetcher unit-testable in isolation and lets a future
// freshness-checker plug in a /dev/null-style destination for HEAD-like
// validation requests.
package fetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/observability"
	"github.com/linsomniac/apt-cacher-ultra/internal/upstreamproxy"
	"github.com/linsomniac/apt-cacher-ultra/internal/usage"
)

// Sentinel errors. Callers identify retryable-vs-fatal failures with
// errors.Is.
var (
	ErrHostNotAllowed      = errors.New("fetch: upstream host not allowed by allowlist")
	ErrTargetDenied        = errors.New("fetch: resolved IP is in deny range")
	ErrUpstreamUnavailable = errors.New("fetch: upstream unavailable after retries")
	// Proxy credentials are cache configuration, not client authentication.
	// Classify a 407 as unavailable so clients get stale data or 502, not 407.
	ErrProxyAuthRequired   = fmt.Errorf("%w: upstream proxy authentication required (407)", ErrUpstreamUnavailable)
	ErrUpstreamStatus      = errors.New("fetch: upstream returned non-success status")
	ErrUpstreamServerError = errors.New("fetch: upstream returned 5xx")
	ErrSizeMismatch        = errors.New("fetch: response body length disagrees with declared length")
	ErrInvalidContentRange = errors.New("fetch: upstream Content-Range header invalid or unexpected")
	ErrTotalSizeMismatch   = errors.New("fetch: 206 total size differs from initial 200 length")
	ErrInvalidURL          = errors.New("fetch: invalid target URL")
	ErrRedirectBlocked     = errors.New("fetch: upstream redirect blocked")
	ErrCacheWriteFailed    = errors.New("fetch: cache write failed")
	ErrBodyTooLarge        = errors.New("fetch: response body exceeds the size expected")
	// ErrIdleTimeout: upstream sent nothing — no response headers, or no
	// further body bytes — for upstream.idle_read_timeout. Retryable, like
	// a dropped connection. It never wraps a context error (idle.go).
	ErrIdleTimeout = errors.New("fetch: upstream sent nothing within the idle read timeout")
)

// StatusError carries the upstream HTTP status code from any non-success
// response. The handler layer needs the actual status so it can
// passthrough an upstream 404 (apt frequently probes for index variants
// that don't exist), AND so the SPEC §10 upstream_status log field
// carries the real upstream code on 502-after-retries paths.
//
// errors.Is dispatches by code range:
//   - 4xx: matches ErrUpstreamStatus (passthrough path).
//   - 5xx: matches ErrUpstreamServerError (treat as upstream-down).
//   - 3xx (only seen wrapped with ErrRedirectBlocked): matches neither
//     status sentinel; the redirect sentinel routes the dispatch.
//
// "Any HTTP status carrier" lookups use errors.As(*StatusError) — that
// recovers the code regardless of which range it falls in (e.g. the
// handler's runFetch needs the status for X-Upstream-Status whether the
// upstream returned 5xx or a blocked-3xx).
type StatusError struct {
	Code int
	// WWWAuthenticate holds upstream's WWW-Authenticate values, in order,
	// on a 401 or 403 download (nil otherwise, and nil when it sent none).
	// They are upstream's challenges, not a credential; the handler passes
	// them on to a client in a client_auth scope. Not part of Error().
	WWWAuthenticate []string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("fetch: upstream status=%d", e.Code)
}

func (e *StatusError) Is(target error) bool {
	switch target {
	case ErrUpstreamStatus:
		return e.Code >= 400 && e.Code < 500
	case ErrUpstreamServerError:
		return e.Code >= 500 && e.Code < 600
	}
	return false
}

const defaultUserAgent = "apt-cacher-ultra/0.1"

// Options carries the configurable knobs read from config.UpstreamConfig.
// Fetch expects these to be already-defaulted by config.Defaults() — zero
// timeouts mean "no timeout" at the transport level and rely on
// TotalTimeout (set by Defaults) for the overall budget.
type Options struct {
	Usage          *usage.Collector // optional aggregate accounting shared with the cache handler
	Proxy          string           // explicit HTTP(S) proxy URL; empty means direct; may contain credentials
	ConnectTimeout time.Duration
	TotalTimeout   time.Duration
	// IdleReadTimeout is upstream.idle_read_timeout: an attempt whose
	// upstream sends nothing for this long — no response headers, or no
	// further body bytes — is abandoned with ErrIdleTimeout and retried
	// like any dropped connection (idle.go). Zero is no bound; config
	// defaults it to 60s.
	IdleReadTimeout  time.Duration
	MaxRetries       int
	AllowedHostRegex []string
	DenyTargetRanges []string
	UserAgent        string

	// UnreachableCooldown gates the per-host fast-fail mechanism. When
	// > 0, a host whose dial just failed has subsequent dials within
	// this window collapsed to a single probe attempt of
	// UnreachableProbeTimeout, with retries suppressed on probe failure.
	// Zero disables the feature (legacy behavior — full ConnectTimeout
	// × MaxRetries budget on every miss). SPEC §1 "never hang."
	UnreachableCooldown     time.Duration
	UnreachableProbeTimeout time.Duration

	// AllowHTTPSToHTTPRedirect, when true, lets CheckRedirect follow a
	// 3xx that drops scheme from https:// to http://. False refuses the
	// redirect with ErrRedirectBlocked. The host-allowlist gate (and
	// the dial-side deny-CIDR check) still runs regardless. See
	// config.UpstreamConfig.AllowHTTPSToHTTPRedirect for the threat-
	// model rationale; default at the config layer is true.
	AllowHTTPSToHTTPRedirect bool

	// Logger sinks the per-retry "fetch retry" Info line (SPEC §10).
	// nil falls back to slog.Default() — production main.run sets the
	// default before fetch.New is called.
	Logger *slog.Logger

	// Authorizer, when non-nil, supplies the cache's own Authorization
	// header for a request whose Target carries none (see authorize). nil,
	// or an Authorizer that answers "", sends no header. A typed-nil
	// pointer is fine when its method is nil-safe (*upstreamauth.Set is).
	Authorizer Authorizer

	// dialContext, when non-nil, replaces the deny-CIDR-protected dialer.
	// Test seam: httptest binds 127.0.0.1, which is in the default deny
	// list, so tests pass an empty list (or set this) to bypass.
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error)

	// now, when non-nil, replaces time.Now in the unreachableTracker.
	// Test seam for deterministic cooldown-window assertions.
	now func() time.Time
}

// Client is a configured upstream fetcher: one *http.Client, a compiled
// allowlist, and a deny-CIDR list applied at dial time.
type Client struct {
	httpClient   *http.Client
	probeClient  *http.Client // same transport as httpClient; follows same-origin redirects only (Probe)
	proxyEnabled bool
	allow        []*regexp.Regexp
	maxRetries   int
	totalTimeout time.Duration
	idleTimeout  time.Duration // upstream.idle_read_timeout; 0 = no bound
	userAgent    string
	logger       *slog.Logger
	unreachable  *unreachableTracker // nil when UnreachableCooldown <= 0
	authorizer   Authorizer          // the cache's own credentials; nil: none
}

// Target identifies what to fetch. CanonicalHost is the cache-key host
// (the value the allowlist regex matches against). URL is the literal
// upstream URL the client GETs — typically scheme://host[:port]/path
// where host has been carried through Remap canonicalization but the
// authority may carry a port the cache key doesn't (proxy.Request's
// UpstreamURL does this split).
type Target struct {
	CanonicalHost string
	URL           string

	// MaxBytes, when > 0, is the most body bytes the fetch accepts: a
	// response whose declared length exceeds it fails before its body is
	// read, and a body that runs past it fails as soon as it does, both
	// with ErrBodyTooLarge, which is not retried. 0 is no limit. Only
	// Fetch honours it: Conditional ignores it and takes its own maxBody.
	MaxBytes int64

	// Authorization, when non-empty, is the Authorization header value to
	// send with this fetch (a client's own header); it wins over the
	// client's Authorizer. "" asks the Authorizer, if any. authorize decides
	// whether a value is actually sent (https, and only to CanonicalHost).
	Authorization string

	// NoAuthorizer, when true, keeps the client's Authorizer (the cache's
	// own credentials) out of this request: only Authorization, if set, is
	// sent. The handler's client check sets it, so that a client without a
	// header is asked about as that client, never with the cache's
	// credentials.
	NoAuthorizer bool

	// NoIdleRetry ends the fetch at its first idle read timeout instead of
	// retrying it once (see the retry loop in Fetch). For a caller that
	// goes on without the file — hot prefetch, an adoption's optional
	// members — and should not wait out a second idle timeout for it.
	// Every other retryable failure keeps its retries. Only Fetch honours
	// it.
	NoIdleRetry bool

	// IfNoneMatch and IfModifiedSince, when either is set, make the fetch a
	// conditional download: they are the validators (an ETag, an HTTP date)
	// of a copy the caller already holds, sent as If-None-Match and
	// If-Modified-Since. Upstream answers 304 when that copy is current —
	// the fetch then succeeds with FetchResult.NotModified and no body — or
	// 200 with the new body, downloaded as any other. Only Fetch honours
	// them, and only on a request that starts at byte 0 (see doAttempt).
	IfNoneMatch     string
	IfModifiedSince string
}

// conditional reports whether t carries a validator of the caller's copy.
func (t *Target) conditional() bool {
	return t.IfNoneMatch != "" || t.IfModifiedSince != ""
}

// FetchDst is the destination for the response body. Truncate must reset
// the destination to its zero state — used when a resume retry returns
// 200 (validator changed) or 204 instead of 206, or when no validator was
// ever captured and a retry can't safely resume.
type FetchDst interface {
	io.Writer
	Written() int64
	Truncate() error
}

// FetchResult is the response metadata from a successful fetch. The body
// itself has already been streamed into the caller-supplied FetchDst.
//
// Status is 200 on success — the internal resume mechanics (a 206
// partial response or a validator-induced restart) are hidden from the
// caller — except for a conditional download that upstream answered 304
// (NotModified): its Status is 304 and no body was streamed. An upstream
// 204 is normalized to an empty 200 response, discarding any partial
// download, and sets NoContent. ContentLength is the declared full object
// size, or -1 when the initial response length was unknown; a normalized
// 204 always has ContentLength 0.
type FetchResult struct {
	Status        int
	ContentType   string
	ContentLength int64
	ETag          string
	LastModified  string

	// NoContent reports that upstream answered 204 No Content, so the
	// (empty) body is the 204's, not a 200's. Fetch accepts a 204 for
	// every caller; each caller decides by its class whether an empty
	// object is acceptable (see the AIDEV-NOTE in doAttempt).
	NoContent bool

	// NotModified reports that upstream answered 304 to the Target's
	// validators: the caller's copy is current, dst holds nothing, and
	// ETag and LastModified are what the 304 carried (often nothing).
	NotModified bool
}

// UpstreamStatus is the status upstream answered with, for logs and the
// X-Upstream-Status header: 204 for a NoContent result, otherwise Status.
func (r *FetchResult) UpstreamStatus() int {
	if r.NoContent {
		return http.StatusNoContent
	}
	return r.Status
}

// New constructs a Client from validated upstream options.
func New(opts Options) (*Client, error) {
	proxyURL, err := upstreamproxy.Parse(opts.Proxy, opts.DenyTargetRanges)
	if err != nil {
		return nil, err
	}
	if opts.MaxRetries < 0 {
		return nil, fmt.Errorf("fetch: max_retries must be >= 0, got %d", opts.MaxRetries)
	}
	if opts.TotalTimeout < 0 {
		return nil, fmt.Errorf("fetch: total_timeout must be >= 0, got %v", opts.TotalTimeout)
	}
	if opts.IdleReadTimeout < 0 {
		return nil, fmt.Errorf("fetch: idle_read_timeout must be >= 0, got %v", opts.IdleReadTimeout)
	}
	if opts.ConnectTimeout < 0 {
		return nil, fmt.Errorf("fetch: connect_timeout must be >= 0, got %v", opts.ConnectTimeout)
	}
	if opts.UnreachableCooldown < 0 {
		return nil, fmt.Errorf("fetch: unreachable_cooldown must be >= 0, got %v", opts.UnreachableCooldown)
	}
	if opts.UnreachableProbeTimeout < 0 {
		return nil, fmt.Errorf("fetch: unreachable_probe_timeout must be >= 0, got %v", opts.UnreachableProbeTimeout)
	}
	allow, err := compileAllow(opts.AllowedHostRegex)
	if err != nil {
		return nil, err
	}
	deny, err := parseDenyCIDRs(opts.DenyTargetRanges)
	if err != nil {
		return nil, err
	}
	allowDowngrade := opts.AllowHTTPSToHTTPRedirect
	tracker := newUnreachableTracker(opts.UnreachableCooldown, opts.UnreachableProbeTimeout, opts.now)
	transport := newTransport(opts, deny, tracker, proxyURL)
	ua := opts.UserAgent
	if ua == "" {
		ua = defaultUserAgent
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	transport = usage.Transport{Base: transport, Usage: opts.Usage, Observe: logResponse(logger)}
	return &Client{
		probeClient: &http.Client{
			Transport: transport,
			// AIDEV-NOTE: security-relevant; Probe's redirect rule. A
			// redirect that stays on the first URL's origin (https, same
			// host and port, every hop so far included) is followed, at
			// most maxProbeRedirects times, and its hop gets the header the
			// download's hop would get (reauthorizeHop: a Target's own
			// header follows, the Authorizer's is decided again, none is
			// ever gained). A redirect that leaves the origin is not
			// followed and comes back as the last response:
			// probe3xxIsAnAnswer then says whether that 3xx is an answer
			// (another host) or a failure (the same host on another scheme
			// or port). Same origin means the same allowlisted host, so the
			// httpClient's host and scheme checks have nothing to add here.
			//
			// A user and password in the Location are dropped: net/http
			// would turn them into a Basic header on a hop that has none,
			// and a probe asks with its Target's header or with none, never
			// with one upstream supplied. (A Location that spells the host
			// with a trailing dot is followed, but net/http does not copy
			// the header to it: an authorized client is then refused, which
			// fails closed.)
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if !sameOriginChain(req, via) {
					return http.ErrUseLastResponse
				}
				if len(via) > maxProbeRedirects {
					return fmt.Errorf("%w: more than %d same-origin redirects", ErrProbeRedirect, maxProbeRedirects)
				}
				req.URL.User = nil
				reauthorizeHop(opts.Authorizer, logger, req, via)
				return nil
			},
		},
		httpClient: &http.Client{
			Transport: transport,
			// AIDEV-NOTE: no http.Client.Timeout. Per-fetch budget comes
			// from the ctx we wrap with TotalTimeout in Fetch. Setting
			// Client.Timeout in addition would fire even after our own
			// ctx cancel, double-cancelling for no benefit.
			//
			// Follow upstream redirects only when the redirect target's
			// host is itself in allowed_host_regex. Real-world archives
			// (packages.microsoft.com → an azureedge CDN, debian
			// security mirrors → regional pools) routinely 30x to a
			// sibling host the operator has already vouched for, and
			// blanket-rejecting forced operators to mirror every
			// possible CDN target with a Remap rule.
			//
			// The allowlist is the host-policy security boundary: a
			// redirect to an un-allowlisted host is still refused with
			// ErrRedirectBlocked, the dial-side deny-CIDR check still
			// runs on the redirected dial (so SSRF protection holds),
			// and a non-http(s) scheme is refused outright.
			//
			// HTTPS→HTTP scheme downgrades are gated by
			// opts.AllowHTTPSToHTTPRedirect (config:
			// upstream.allow_https_to_http_redirect, default true).
			// When false, the cache refuses the downgrade — useful for
			// operators caching content that is NOT covered by an
			// apt-secure signature chain. When true (default), the
			// cache follows the downgrade and relies on apt's GPG-
			// signed InRelease + per-artifact hash pins to catch any
			// poisoning on the plaintext hop.
			//
			// We also enforce a 10-redirect cap. net/http's default
			// CheckRedirect (which we replace) enforces this; once we
			// substitute our own, the cap is on us.
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return fmt.Errorf("%w: stopped after 10 redirects (last: %s)",
						ErrRedirectBlocked, sanitizeURL(req.URL))
				}
				scheme := strings.ToLower(req.URL.Scheme)
				if scheme != "http" && scheme != "https" {
					return fmt.Errorf("%w: redirect to unsupported scheme %q (%s)",
						ErrRedirectBlocked, scheme, sanitizeURL(req.URL))
				}
				// CheckRedirect is invoked only on a 3xx, so via is
				// always non-empty.
				prevScheme := strings.ToLower(via[len(via)-1].URL.Scheme)
				if !allowDowngrade && prevScheme == "https" && scheme == "http" {
					return fmt.Errorf("%w: scheme downgrade %s -> %s (%s -> %s) "+
						"(set upstream.allow_https_to_http_redirect = true to follow)",
						ErrRedirectBlocked, prevScheme, scheme,
						sanitizeURL(via[len(via)-1].URL), sanitizeURL(req.URL))
				}
				target := normalizeHost(req.URL.Hostname())
				if target == "" || !hostAllowed(allow, target) {
					return fmt.Errorf("%w: %s -> %s (target host not in allowed_host_regex)",
						ErrRedirectBlocked, sanitizeURL(via[len(via)-1].URL), sanitizeURL(req.URL))
				}
				// AIDEV-NOTE: credential redirect rule. net/http keeps
				// Authorization for a subdomain of the original host and for
				// another port of it; that is not strict enough for a
				// credential. Drop it unless this hop and every hop so far
				// (via[0] is the original request) is the same origin as the
				// original, so it is never restored after leaving and
				// returning (A -> B -> A). While it is the same origin, the
				// cache's own credentials are decided again for the hop's
				// URL (Fix round 1, R2). See auth.go, reauthorizeHop.
				reauthorizeHop(opts.Authorizer, logger, req, via)
				return nil
			},
		},
		allow:        allow,
		proxyEnabled: proxyURL != nil,
		maxRetries:   opts.MaxRetries,
		totalTimeout: opts.TotalTimeout,
		idleTimeout:  opts.IdleReadTimeout,
		userAgent:    ua,
		logger:       logger,
		unreachable:  tracker,
		authorizer:   opts.Authorizer,
	}, nil
}

// preflight is the check every upstream request starts with, before any I/O:
// target.URL must be http or https, its host must equal target.CanonicalHost,
// and the allowlist must permit that host (ErrInvalidURL, ErrHostNotAllowed).
// Defense-in-depth: the fetch package is security-sensitive and does not
// rely on a caller invariant for SSRF posture.
func (c *Client) preflight(target *Target) error {
	u, err := url.Parse(target.URL)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: scheme %q (only http/https supported)", ErrInvalidURL, scheme)
	}
	urlHost := normalizeHost(u.Hostname())
	if urlHost == "" {
		return fmt.Errorf("%w: empty host in %q", ErrInvalidURL, target.URL)
	}
	canonHost := normalizeHost(target.CanonicalHost)
	if urlHost != canonHost {
		return fmt.Errorf("%w: URL host %q != canonical host %q",
			ErrInvalidURL, urlHost, canonHost)
	}
	return c.checkAllowed(canonHost)
}

// Fetch streams target.URL into dst, applying SPEC §6.6 hardening (host
// allowlist + deny-CIDR check) and SPEC §6.3 resumable retries.
// A 204 No Content is a successful empty fetch with FetchResult.NoContent
// set (counted as outcome no_content); callers decide whether an empty
// object is acceptable for what they fetched, and remain responsible for
// checking the body against any declared size and hash. A Target with
// validators makes it a conditional download: a 304 is a successful fetch
// with FetchResult.NotModified set and no body (counted as outcome
// cond_unchanged).
//
// Errors are classified for callers via errors.Is:
//
//   - ErrHostNotAllowed, ErrTargetDenied: hardening rejected the fetch
//     before any network I/O. Caller should surface 403.
//   - ErrUpstreamStatus: 4xx from upstream. Not retryable.
//   - ErrUpstreamUnavailable: ran out of retries on transient failures.
//     Caller may serve stale (metadata) or 502 (blob).
//   - context.Canceled / context.DeadlineExceeded: the ctx fired.
func (c *Client) Fetch(ctx context.Context, target *Target, dst FetchDst) (result *FetchResult, retErr error) {
	defer observability.TrackWait(ctx, "upstream_fetch")()
	// SPEC5 §10.4.2: every Fetch terminal return drives one
	// fetch-counter increment and one duration observation. The
	// classifier is a total function, so the sum across outcome
	// values equals the number of Fetch calls completed.
	start := time.Now()
	host := hostLabel(target)
	defer func() {
		outcome := ClassifyFetchOutcome(retErr)
		// F2-M3: an upstream 204 is a success Fetch counts apart, so
		// an operator can see it (ClassifyFetchOutcome sees only the
		// error, and a 204's is nil).
		if retErr == nil && result != nil && result.NoContent {
			outcome = "no_content"
		}
		// A conditional download answered 304 counts as the freshness
		// probe's 304 does (Conditional): upstream was asked and the copy
		// held is current.
		if retErr == nil && result != nil && result.NotModified {
			outcome = "cond_unchanged"
		}
		fetchTotal.Inc(outcome, host)
		fetchDurationSeconds.Observe(time.Since(start).Seconds(), outcome, host)
	}()

	if target == nil {
		return nil, errors.New("fetch: nil target")
	}
	ctx = withTransfer(ctx, target.CanonicalHost, "fetch")
	if dst == nil {
		return nil, errors.New("fetch: nil dst")
	}
	// Defense-in-depth: parse target.URL and require URL.Hostname() to
	// match target.CanonicalHost. The proxy package always keeps these
	// aligned, but the fetch package is security-sensitive and should
	// not rely on a caller invariant for SSRF posture.
	if err := c.preflight(target); err != nil {
		return nil, err
	}
	if c.totalTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.totalTimeout)
		defer cancel()
	}

	var (
		haveInitial bool
		initial     *FetchResult
		attempts    int
		lastErr     error
		idled       bool // an attempt of this fetch already ended at the idle read timeout
	)

	for {
		if attempts > c.maxRetries {
			if lastErr == nil {
				lastErr = errors.New("retries exhausted with no error captured")
			}
			// Multi-%w preserves lastErr's chain (in particular a
			// *StatusError carrying the upstream 5xx code) so the
			// handler's errors.As lookup in runFetch still surfaces the
			// real upstream status for the X-Upstream-Status header and
			// the SPEC §10 upstream_status log field. Single-%w-with-%v
			// would drop the StatusError on retry exhaustion.
			return nil, fmt.Errorf("%w: %w", ErrUpstreamUnavailable, lastErr)
		}

		sendRange := haveInitial && dst.Written() > 0
		var validator string
		if sendRange {
			validator = initial.ETag
			if validator == "" {
				validator = initial.LastModified
			}
			if validator == "" {
				// No validator captured — can't safely resume per SPEC
				// §6.3. Truncate and start over without spending another
				// retry: the failed attempt was already counted below.
				if terr := dst.Truncate(); terr != nil {
					return nil, fmt.Errorf("%w: truncate (no validator): %v", ErrCacheWriteFailed, terr)
				}
				haveInitial = false
				initial = nil
				continue
			}
		}
		var expectedTotal int64
		if haveInitial {
			expectedTotal = initial.ContentLength
		}

		out, err := c.doAttempt(ctx, target, dst, sendRange, dst.Written(), validator, expectedTotal)

		// Capture (or refresh) initial when this attempt produced fresh
		// 200 headers (including a normalized 204) — the first response,
		// or a restart's new response. doAttempt has already truncated dst
		// in the restart case, so this assignment never trails stale bytes.
		if out != nil && out.Status == http.StatusOK {
			initial = out
			haveInitial = true
		}

		if err == nil && out != nil && out.Status == http.StatusNotModified {
			// The caller's copy is current. doAttempt answers 304 only to
			// a request that carried the Target's validators, which starts
			// at byte 0; dst can still hold bytes of an earlier attempt
			// whose 200 was cut off and could not be resumed.
			if dst.Written() > 0 {
				if terr := dst.Truncate(); terr != nil {
					return nil, fmt.Errorf("%w: truncate dst on 304: %v", ErrCacheWriteFailed, terr)
				}
			}
			return &FetchResult{
				Status:       http.StatusNotModified,
				ETag:         out.ETag,
				LastModified: out.LastModified,
				NotModified:  true,
			}, nil
		}
		if err == nil {
			return &FetchResult{
				Status:        http.StatusOK,
				ContentType:   initial.ContentType,
				ContentLength: initial.ContentLength,
				ETag:          initial.ETag,
				LastModified:  initial.LastModified,
				NoContent:     initial.NoContent,
			}, nil
		}
		if !isRetryable(err) {
			return nil, err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		// AIDEV-NOTE: an idle timeout is retried once, whatever max_retries
		// allows. The retry is for a silence that was the connection's (a
		// stuck backend, a dead path): a fresh attempt then answers at once.
		// A second silence says upstream is not answering for this URL, and
		// every further retry would wait out idle_read_timeout again: with
		// the default three retries a stalled file cost four idle timeouts
		// (240 s), which held an adoption that long (the freshness lab,
		// 2026-11-15). A caller that goes on without the file gives up at
		// the first silence (Target.NoIdleRetry): the lab's stalled hot
		// package still held its release two idle timeouts. Other failures
		// keep all their retries.
		if errors.Is(err, ErrIdleTimeout) {
			if idled || target.NoIdleRetry {
				return nil, fmt.Errorf("%w: %w", ErrUpstreamUnavailable, err)
			}
			idled = true
		}
		// SPEC §10: emit one structured log per retry attempt so an
		// operator watching upstream flap can quantify it.
		c.logger.Info("fetch retry",
			"attempt", attempts+1,
			"max_retries", c.maxRetries,
			"canonical_host", target.CanonicalHost,
			"err", SanitizeError(err),
		)
		// SPEC5 §10.4.2: one increment per retry-log emit, NOT per
		// failed attempt. Operators correlate this counter with the
		// "fetch retry" structured log and the per-host fetch_total
		// outcomes to bucket transient flap.
		fetchRetriesTotal.Inc(target.CanonicalHost)
		lastErr = err
		attempts++
	}
}

// doAttempt issues one HTTP GET, optionally with Range/If-Range, and
// streams the response body into dst. A request that starts at byte 0
// carries the Target's validators, if it has any (a conditional download);
// a 304 to it returns out with Status 304 and a nil error, and nothing is
// streamed. Returns a partially-filled
// *FetchResult plus an error when the response headers arrived but body
// streaming failed; the outer loop uses this to capture validators for
// the next retry.
//
// The attempt runs under upstream.idle_read_timeout (idle.go): silence
// from upstream for that long ends it with ErrIdleTimeout, which the outer
// loop retries, resuming from the bytes already written.
func (c *Client) doAttempt(
	parent context.Context,
	target *Target,
	dst FetchDst,
	sendRange bool,
	rangeStart int64,
	validator string,
	expectedTotal int64,
) (out *FetchResult, retErr error) {
	ctx, idle := watchIdle(parent, c.idleTimeout)
	defer func() {
		idle.stop()
		retErr = idle.attemptErr(parent, retErr)
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("fetch: new request: %w", err)
	}
	req.Header.Set("User-Agent", c.userAgent)
	req = c.authorize(req, target)
	// AIDEV-NOTE: the caller's validators go only on a request that starts
	// at byte 0. A resume (Range + If-Range) continues a 200 that already
	// said the caller's copy is out of date, and its If-Range names the new
	// body: adding If-None-Match of the old copy there would let upstream
	// answer 304 for a download that is half done
	// (TestFetch_ResumeOfAConditionalDownloadIsNotConditional).
	conditional := !sendRange && target.conditional()
	if sendRange {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(rangeStart, 10)+"-")
		req.Header.Set("If-Range", validator)
	}
	if conditional {
		if target.IfNoneMatch != "" {
			req.Header.Set("If-None-Match", target.IfNoneMatch)
		}
		if target.IfModifiedSince != "" {
			req.Header.Set("If-Modified-Since", target.IfModifiedSince)
		}
	}
	idle.arm() // the wait for the response headers
	resp, err := c.httpClient.Do(req)
	idle.disarm()
	if err != nil {
		err = SanitizeError(err)
		if errors.Is(err, errDialDenied) {
			return nil, fmt.Errorf("%w: %v", ErrTargetDenied, err)
		}
		// On a CheckRedirect rejection, http.Client returns both the
		// 3xx response and the wrapped error (with the body already
		// closed). Preserve the upstream status code as a StatusError
		// in the chain so SPEC §10 upstream_status reflects the real
		// 3xx the upstream emitted instead of 0. The narrowed
		// StatusError.Is keeps 3xx out of the ErrUpstreamStatus /
		// ErrUpstreamServerError dispatch — handler routing keys off
		// ErrRedirectBlocked, status carrier is errors.As-only.
		if errors.Is(err, ErrRedirectBlocked) && resp != nil {
			return nil, fmt.Errorf("%w: %w", err, &StatusError{Code: resp.StatusCode})
		}
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if c.proxyEnabled && resp.StatusCode == http.StatusProxyAuthRequired {
		return nil, ErrProxyAuthRequired
	}

	body := idle.reader(resp.Body)
	out = &FetchResult{
		Status:        resp.StatusCode,
		ContentType:   resp.Header.Get("Content-Type"),
		ContentLength: resp.ContentLength,
		ETag:          resp.Header.Get("ETag"),
		LastModified:  resp.Header.Get("Last-Modified"),
	}

	if resp.StatusCode == http.StatusNotModified && conditional {
		// The caller's copy is current; a 304 has no body. A 304 to a
		// request that sent no validator is upstream's error and falls to
		// the default case below.
		return out, nil
	}
	switch resp.StatusCode {
	case http.StatusNoContent:
		// Some repositories serve empty index files as 204. Treat this
		// as a complete empty object, even after a partial download: a
		// 204 cannot supply the remainder of a Range request. Reset the
		// bytes and hash state before reporting success. A local reset
		// failure must not be retried as an upstream failure.
		//
		// AIDEV-NOTE: the maintainer's rulings of 2026-11-05 (final
		// review 2's F2-I1, D2-M2, F2-M3 and F2-R1-M1; the history and
		// the rule not to flip are in handler.runFetch's AIDEV-NOTE).
		// Fetch accepts a 204 for every caller but marks it NoContent;
		// the callers decide by class. An empty success only for
		// indexes and metadata: the adoption path's Release members
		// (verifyMember checks their declared size and hashes, so a
		// member declared size 0 is the one a 204 can satisfy), the
		// handler's metadata recovery (runSnapshotMemberFetch, declared
		// hash) and the client path's proxy.IsMetadata paths that are
		// no anchor (runFetch). For a .deb or any other package file,
		// and for an anchor (InRelease, Release, Release.gpg), a 204 is
		// an upstream error, as before commit 3a6d5ba: runFetch answers
		// 502 and caches nothing (ErrUpstreamNoContent), and hot
		// prefetch counts a failed warm. Status stays 200 so the resume
		// loop above treats the 204 as fresh headers; UpstreamStatus
		// reports the 204.
		if dst.Written() > 0 {
			if err := dst.Truncate(); err != nil {
				return out, fmt.Errorf("%w: truncate dst on 204: %v", ErrCacheWriteFailed, err)
			}
		}
		out.Status = http.StatusOK
		out.ContentLength = 0
		out.NoContent = true
		return out, nil
	case http.StatusOK:
		if target.MaxBytes > 0 && resp.ContentLength > target.MaxBytes {
			return out, fmt.Errorf("%w: declared %d bytes, at most %d expected",
				ErrBodyTooLarge, resp.ContentLength, target.MaxBytes)
		}
		if sendRange {
			// Server invalidated our resume (If-Range mismatch or just
			// ignored the Range header). SPEC §6.3: "the partial file is
			// discarded and the fetch restarts from byte 0".
			if err := dst.Truncate(); err != nil {
				return out, fmt.Errorf("%w: truncate dst on restart: %v", ErrCacheWriteFailed, err)
			}
		}
		if err := streamBody(body, dst, target.MaxBytes); err != nil {
			return out, err
		}
		if resp.ContentLength > 0 && dst.Written() != resp.ContentLength {
			return out, fmt.Errorf("%w: wrote %d, declared %d",
				ErrSizeMismatch, dst.Written(), resp.ContentLength)
		}
		return out, nil
	case http.StatusPartialContent:
		if !sendRange {
			return out, fmt.Errorf("%w: 206 to non-Range request", ErrInvalidContentRange)
		}
		first, last, total, err := parseContentRange(resp.Header.Get("Content-Range"))
		if err != nil {
			return out, err
		}
		if first != rangeStart {
			return out, fmt.Errorf("%w: 206 first=%d, expected %d",
				ErrInvalidContentRange, first, rangeStart)
		}
		// SPEC §6.3 requires the 206 total to match the initial 200's
		// Content-Length. A "*" total (unknown) cannot satisfy that, so
		// reject it whenever we have something to compare against.
		if expectedTotal > 0 {
			if total < 0 {
				return out, fmt.Errorf("%w: 206 total=* but expected %d",
					ErrInvalidContentRange, expectedTotal)
			}
			if total != expectedTotal {
				return out, fmt.Errorf("%w: 206 total=%d, expected %d",
					ErrTotalSizeMismatch, total, expectedTotal)
			}
		}
		if total > 0 && last >= total {
			return out, fmt.Errorf("%w: 206 last=%d >= total=%d",
				ErrInvalidContentRange, last, total)
		}
		// last is an index: the resumed object ends at byte last+1, so a
		// resume that reaches exactly MaxBytes passes.
		if target.MaxBytes > 0 && (total > target.MaxBytes || last >= target.MaxBytes) {
			return out, fmt.Errorf("%w: 206 Content-Range %q, at most %d bytes expected",
				ErrBodyTooLarge, resp.Header.Get("Content-Range"), target.MaxBytes)
		}
		out.ContentLength = total
		if err := streamBody(body, dst, target.MaxBytes); err != nil {
			return out, err
		}
		// The response covered [first, last] inclusive. Combined with
		// dst's pre-attempt cursor of `first`, dst.Written() must be
		// exactly last+1 — otherwise the body was short or long for
		// the declared range.
		if dst.Written() != last+1 {
			return out, fmt.Errorf("%w: 206 wrote up to %d, declared last=%d",
				ErrSizeMismatch, dst.Written()-1, last)
		}
		if total > 0 && dst.Written() != total {
			return out, fmt.Errorf("%w: wrote %d, declared total %d",
				ErrSizeMismatch, dst.Written(), total)
		}
		return out, nil
	default:
		// Both 4xx and 5xx return a *StatusError so the upstream code
		// is recoverable via errors.As anywhere up the chain (handler
		// runFetch needs this for X-Upstream-Status and SPEC §10
		// upstream_status). The Is method satisfies the
		// ErrUpstreamServerError sentinel for 5xx, which the handler
		// uses to route into respondUpstreamUnreachable. A 401/403 also
		// carries upstream's WWW-Authenticate challenges.
		se := &StatusError{Code: resp.StatusCode}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			if vals := resp.Header.Values("WWW-Authenticate"); len(vals) > 0 {
				se.WWWAuthenticate = slices.Clone(vals)
			}
		}
		return out, se
	}
}

// streamBody copies resp.Body into dst, tagging dst-side write failures
// with ErrCacheWriteFailed so callers can distinguish a cache-side fault
// (e.g. disk full) from an upstream-side fault. Without this distinction
// io.Copy returns the first error from either side; the outer retry loop
// would then re-attempt on a cache write failure that won't recover by
// re-asking the upstream. With max > 0 it reads at most one byte past max
// and fails with ErrBodyTooLarge when dst then holds more than max bytes.
func streamBody(body io.Reader, dst FetchDst, max int64) error {
	src := body
	if max > 0 {
		// max bounds what dst holds in all: a resume's prefix counts.
		left := max - dst.Written()
		if left < 0 {
			left = 0
		}
		// AIDEV-NOTE: one byte past max tells "runs over" from "ends
		// there", but at math.MaxInt64 that byte would wrap the limit
		// negative and LimitReader would read nothing; no body runs past
		// that max anyway (TestFetch_MaxBytesAtMaxInt64ReadsTheWholeBody).
		n := left
		if n < math.MaxInt64 {
			n++
		}
		src = io.LimitReader(body, n)
	}
	if _, err := io.Copy(&writeErrTagger{w: dst}, src); err != nil {
		return err
	}
	if max > 0 && dst.Written() > max {
		return fmt.Errorf("%w: more than %d bytes", ErrBodyTooLarge, max)
	}
	return nil
}

// writeErrTagger wraps an io.Writer so any Write error is wrapped with
// ErrCacheWriteFailed. Read-side errors from io.Copy still bubble up
// unwrapped, so the outer Fetch loop retries those (network blips) and
// stops on cache write errors (no point re-fetching when our disk is full).
type writeErrTagger struct {
	w io.Writer
}

func (t *writeErrTagger) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	if err != nil {
		return n, fmt.Errorf("%w: %v", ErrCacheWriteFailed, err)
	}
	return n, nil
}

// normalizeHost canonicalizes a hostname for equality comparison: lowercase
// + strip trailing FQDN dot + strip IPv6 brackets. The result is suitable
// for comparing url.URL.Hostname() (already bracket-stripped) with the
// canonical host carried in Target (which may keep brackets after passing
// through proxy.canonicalize for IPv6 literals).
func normalizeHost(h string) string {
	h = strings.ToLower(strings.TrimSuffix(h, "."))
	if len(h) >= 2 && h[0] == '[' && h[len(h)-1] == ']' {
		h = h[1 : len(h)-1]
	}
	return h
}

// sanitizeURL returns scheme + host + escaped path for u, stripping User,
// RawQuery, Fragment, and Opaque so pre-signed CDN query tokens and redirect
// credentials never leak into errors or logs.
func sanitizeURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	clean := url.URL{
		Scheme:   u.Scheme,
		Host:     u.Host,
		Path:     u.Path,
		RawPath:  u.RawPath,
		OmitHost: u.OmitHost,
	}
	return clean.String()
}

func sanitizeURLString(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid URL>"
	}
	return sanitizeURL(u)
}

// SanitizeError returns an error equivalent to err whose *url.Error URLs
// have userinfo, query parameters, and fragments stripped (via sanitizeURL),
// without mutating err or breaking errors.Is / errors.As unwrapping.
func SanitizeError(err error) error {
	sanitized, _ := sanitizeError(err)
	return sanitized
}

type sanitizedError struct {
	msg string
	err error
}

func (e *sanitizedError) Error() string { return e.msg }
func (e *sanitizedError) Unwrap() error { return e.err }

func (e *sanitizedError) As(target any) bool {
	if dst, ok := target.(**url.Error); ok {
		var ue *url.Error
		if errors.As(e.err, &ue) && ue != nil {
			cp := *ue
			cp.URL = sanitizeURLString(ue.URL)
			cp.Err = SanitizeError(ue.Err)
			*dst = &cp
			return true
		}
	}
	return false
}

func sanitizeError(err error) (error, bool) {
	if err == nil {
		return nil, false
	}
	if _, ok := err.(*sanitizedError); ok {
		return err, false
	}
	if ue, ok := err.(*url.Error); ok {
		if ue == nil {
			return nil, false
		}
		cleanURL := sanitizeURLString(ue.URL)
		cleanErr, errChanged := sanitizeError(ue.Err)
		if cleanURL == ue.URL && !errChanged {
			return err, false
		}
		cp := *ue
		cp.URL = cleanURL
		cp.Err = cleanErr
		return &cp, true
	}
	var urlErrs []*url.Error
	collectURLErrors(err, &urlErrs)
	if len(urlErrs) == 0 {
		return err, false
	}
	type pair struct{ raw, clean string }
	var replacements []pair
	for _, ue := range urlErrs {
		clean := sanitizeURLString(ue.URL)
		if clean != ue.URL {
			replacements = append(replacements, pair{raw: ue.URL, clean: clean})
		}
	}
	if len(replacements) == 0 {
		return err, false
	}
	msg := err.Error()
	for _, r := range replacements {
		msg = strings.ReplaceAll(msg, strconv.Quote(r.raw), strconv.Quote(r.clean))
	}
	// Replace longest raw URL first so a shorter URL cannot partially
	// rewrite a longer one in any unquoted occurrence.
	slices.SortFunc(replacements, func(a, b pair) int {
		return len(b.raw) - len(a.raw)
	})
	for _, r := range replacements {
		if r.raw != "" {
			msg = strings.ReplaceAll(msg, r.raw, r.clean)
		}
	}
	return &sanitizedError{msg: msg, err: err}, true
}

func collectURLErrors(err error, out *[]*url.Error) {
	if err == nil {
		return
	}
	if _, ok := err.(*sanitizedError); ok {
		return
	}
	if ue, ok := err.(*url.Error); ok {
		if ue != nil {
			*out = append(*out, ue)
			collectURLErrors(ue.Err, out)
		}
		return
	}
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		collectURLErrors(u.Unwrap(), out)
	case interface{ Unwrap() []error }:
		for _, child := range u.Unwrap() {
			collectURLErrors(child, out)
		}
	}
}

// parseContentRange parses "bytes <first>-<last>/<total>" or
// "bytes <first>-<last>/*" (returning total = -1 in the latter case).
//
// AIDEV-NOTE: we don't use net/http's internal parser because it's not
// exported. The format is narrow enough to handle inline.
func parseContentRange(s string) (int64, int64, int64, error) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "bytes ") {
		return 0, 0, 0, fmt.Errorf("%w: %q", ErrInvalidContentRange, s)
	}
	rest := strings.TrimPrefix(s, "bytes ")
	slash := strings.Index(rest, "/")
	if slash < 0 {
		return 0, 0, 0, fmt.Errorf("%w: %q", ErrInvalidContentRange, s)
	}
	span := rest[:slash]
	totalStr := rest[slash+1:]
	dash := strings.Index(span, "-")
	if dash < 0 {
		return 0, 0, 0, fmt.Errorf("%w: %q", ErrInvalidContentRange, s)
	}
	first, err := strconv.ParseInt(span[:dash], 10, 64)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("%w: %q", ErrInvalidContentRange, s)
	}
	last, err := strconv.ParseInt(span[dash+1:], 10, 64)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("%w: %q", ErrInvalidContentRange, s)
	}
	var total int64
	if totalStr == "*" {
		total = -1
	} else {
		total, err = strconv.ParseInt(totalStr, 10, 64)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("%w: %q", ErrInvalidContentRange, s)
		}
	}
	if last < first {
		return 0, 0, 0, fmt.Errorf("%w: last < first in %q", ErrInvalidContentRange, s)
	}
	return first, last, total, nil
}

// isRetryable reports whether err merits another attempt. Not retryable:
// an allowlist or deny-range refusal, a cancelled or expired context, an
// upstream status other than 5xx (a 4xx, or a blocked redirect's 3xx), a
// 407 from the configured proxy, a blocked redirect, an invalid URL, a
// failed cooldown probe (ErrHostUnreachable), a cache write failure and a
// body over Target.MaxBytes. Retryable: 5xx, header anomalies, size
// mismatches, and generic IO/net errors.
func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, ErrHostNotAllowed) || errors.Is(err, ErrTargetDenied) {
		return false
	}
	if errors.Is(err, ErrProxyAuthRequired) {
		return false // Repeating the same configured credentials cannot fix a 407.
	}
	// HTTP-status carriers: 4xx is not retryable (apt-style probing of
	// non-existent index variants must surface to the caller); 5xx is
	// retryable (transient upstream error). Production code emits
	// *StatusError values for both; check that path first so we recover
	// the code via errors.As. Fall through to the bare-sentinel check
	// for any error wrapping ErrUpstreamStatus without a StatusError in
	// its chain (e.g. external callers, fmt.Errorf-style wraps).
	var se *StatusError
	if errors.As(err, &se) {
		return se.Code >= 500 && se.Code < 600
	}
	if errors.Is(err, ErrUpstreamStatus) {
		return false
	}
	if errors.Is(err, ErrRedirectBlocked) || errors.Is(err, ErrInvalidURL) {
		return false
	}
	if errors.Is(err, ErrHostUnreachable) {
		// Probe-attempt failure under an active cooldown. Retrying buys
		// nothing — we just consumed our short probe budget; the outer
		// loop should fail fast (SPEC §1 "never hang"). Without this,
		// the connect_timeout × max_retries hang returns whenever the
		// probe path also times out, defeating the cooldown's purpose.
		return false
	}
	if errors.Is(err, ErrCacheWriteFailed) {
		// SPEC §11 row 14: a cache-side write failure (disk full, I/O
		// error) won't get better by re-asking upstream. Surface it
		// fast so the handler can log loudly and 502.
		return false
	}
	if errors.Is(err, ErrBodyTooLarge) {
		// The upstream declared or sent more than the caller expects (for
		// adoption, more than the Release declares): asking again only
		// downloads the excess again (ruling HD-5).
		return false
	}
	return true
}
