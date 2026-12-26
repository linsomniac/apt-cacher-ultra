package fetch

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// rootCAsForTest, when non-nil, is installed as the *http.Transport's
// TLSClientConfig.RootCAs for upstream-fetch HTTPS handshakes. Tests
// inject the test httptest.Server's CA so a real verification path
// (not InsecureSkipVerify) succeeds against the synthetic upstream.
//
// Production: nil → no TLSClientConfig is set, so the stdlib falls
// back to system roots and full peer verification, identical to
// pre-Phase-6 behavior. Read once per Client construction inside
// newTransport — no per-request hot-path cost.
//
// Concurrency: read via atomic.Pointer.Load. Test-only writers
// (SetRootCAsForTest) overwrite atomically before booting the
// daemon-under-test, then restore on cleanup. The unit-level smoke
// test asserts both the fail-closed default (no seam → handshake
// fails) and the seam-enabled positive path.
var rootCAsForTest atomic.Pointer[x509.CertPool]

// SetRootCAsForTest sets the *x509.CertPool used as TLSClientConfig
// .RootCAs for the upstream-fetch transport. Returns a restore
// closure the caller defers to clear the seam at test teardown.
// Test-only entry point — production code never calls this.
//
// SPEC6 §15 #2 enabling primitive: lets §12.2 integration tests
// stand up an httptest TLS upstream with a self-signed cert and
// fetch through fetch.Client without bypassing peer verification.
// The test's cert pool is bounded to the test's CA so a regression
// that accidentally accepts unrelated certs would still fail
// verification.
func SetRootCAsForTest(p *x509.CertPool) func() {
	prev := rootCAsForTest.Swap(p)
	return func() { rootCAsForTest.Store(prev) }
}

// errDialDenied is the sentinel returned from Dialer.ControlContext when a
// resolved address falls inside one of the configured deny CIDRs. Fetch
// translates it to ErrTargetDenied for caller-facing errors.Is checks.
var errDialDenied = errors.New("fetch: dial address in deny range")

// parseDenyCIDRs compiles CIDR strings into netip.Prefix values.
func parseDenyCIDRs(cidrs []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(cidrs))
	for i, s := range cidrs {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Errorf("fetch: deny_target_ranges[%d] %q: %w", i, s, err)
		}
		out = append(out, p)
	}
	return out, nil
}

// addrInDeny reports whether addr falls in any deny prefix and returns
// the matching prefix for diagnostic logging.
//
// IPv6 zone identifiers (RFC 4007 / RFC 6874, e.g. ::1%x or fe80::1%eth0)
// are stripped before prefix matching because netip.Prefix.Contains always
// returns false for zoned addresses.
//
// IPv4-mapped IPv6 addresses (::ffff:a.b.c.d) are checked against IPv4
// prefixes after Unmap() so an attacker can't dodge an IPv4 deny entry
// by reaching us over a dual-stack socket. Without this, a target like
// ::ffff:169.254.169.254 (cloud metadata via IPv6) would slip past a
// 169.254.0.0/16 deny rule. Addresses that are not 4-in-6 fall through
// the original loop unchanged.
func addrInDeny(addr netip.Addr, deny []netip.Prefix) (bool, netip.Prefix) {
	addr = addr.WithZone("")
	for _, p := range deny {
		if p.Contains(addr) {
			return true, p
		}
	}
	if addr.Is4In6() {
		unmapped := addr.Unmap()
		for _, p := range deny {
			if p.Contains(unmapped) {
				return true, p
			}
		}
	}
	return false, netip.Prefix{}
}

// parseControlAddr parses the host extracted from net.Dialer.ControlContext's
// address argument. Go's net.TCPAddr.String formats a zoned IPv4-mapped IPv6
// address (e.g. ::ffff:127.0.0.1%x) as "127.0.0.1%x", which netip.ParseAddr
// rejects because IPv4 addresses cannot carry a zone. Reconstructing the
// 4-in-6 address lets addrInDeny classify it against both IPv6 and IPv4 deny
// prefixes and return errDialDenied instead of a retryable parse error.
func parseControlAddr(host string) (netip.Addr, error) {
	ip, err := netip.ParseAddr(host)
	if err == nil {
		return ip, nil
	}
	if base, zone, ok := strings.Cut(host, "%"); ok && zone != "" {
		if v4, v4err := netip.ParseAddr(base); v4err == nil && v4.Is4() {
			return netip.AddrFrom16(v4.As16()).WithZone(zone), nil
		}
	}
	return netip.Addr{}, err
}

// newTransport builds the *http.Transport used by Client. The dialer's
// ControlContext callback enforces the deny-CIDR list immediately after
// DNS resolution and before the connect syscall — the right hook to
// defend against DNS rebinding (the recursive resolver's result is what
// `address` carries here) and against direct-IP requests like
// http://10.0.0.1/.
//
// When tracker is non-nil, the dialContext is wrapped so per-host dial
// failures register a cooldown (next dial within UnreachableCooldown
// runs as a single short-deadline probe and surfaces ErrHostUnreachable
// instead of consuming the full retry budget).
//
// Only an explicitly configured proxy is used; environment proxy settings
// never affect routing. With a proxy, DNS and destination IP policy belong
// to that proxy. New rejects combining a proxy with a nonempty deny list.
// The dial tracker then observes the proxy endpoint, shared by all origins.
func newTransport(opts Options, deny []netip.Prefix, tracker *unreachableTracker, proxyURL *url.URL) http.RoundTripper {
	dialer := &net.Dialer{
		Timeout:   opts.ConnectTimeout,
		KeepAlive: 30 * time.Second,
		ControlContext: func(_ context.Context, _, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return fmt.Errorf("fetch: ControlContext SplitHostPort %q: %w", address, err)
			}
			ip, err := parseControlAddr(host)
			if err != nil {
				return fmt.Errorf("fetch: ControlContext ParseAddr %q: %w", host, err)
			}
			if hit, p := addrInDeny(ip, deny); hit {
				return fmt.Errorf("%w: %s in %s", errDialDenied, ip, p)
			}
			return nil
		},
	}
	dialContext := dialer.DialContext
	if opts.dialContext != nil {
		dialContext = opts.dialContext
	}
	if tracker != nil {
		dialContext = wrapDialWithTracker(dialContext, tracker)
	}
	var tlsCfg *tls.Config
	if pool := rootCAsForTest.Load(); pool != nil {
		tlsCfg = &tls.Config{RootCAs: pool}
	}
	var proxy func(*http.Request) (*url.URL, error)
	if proxyURL != nil {
		// net/http scopes Basic credentials to the proxy hop (or CONNECT),
		// and verifies TLS for both HTTPS proxies and tunneled origins.
		proxy = http.ProxyURL(proxyURL)
	}
	transport := &http.Transport{
		Proxy:                 proxy,
		DialContext:           dialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   opts.ConnectTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig:       tlsCfg,
		// AIDEV-NOTE: the 2026-09 security review's VA-3/VA-4 (ruling HD-5).
		// With compression enabled Go asks every upstream for gzip and
		// decodes it in transit: the decoded body has ContentLength -1, which
		// skipped the size check, and a resumed download (Go does not ask for
		// gzip on a Range request) appended compressed bytes to a decoded
		// prefix. The cache stores and serves bytes as the upstream sent
		// them, never with a Content-Encoding, so it must not ask for any —
		// as apt's own http method does not. The HTTP/2 transport honours it.
		DisableCompression: true,
	}
	if proxyURL != nil {
		transport.OnProxyConnectResponse = func(_ context.Context, _ *url.URL, _ *http.Request, resp *http.Response) error {
			if resp.StatusCode == http.StatusProxyAuthRequired {
				return ErrProxyAuthRequired
			}
			return nil
		}
	}
	if proxyURL != nil && proxyURL.Scheme == "https" {
		// net/http sends HTTP/1 forwarding requests and CONNECT to the
		// proxy. Do not negotiate h2 on that TLS hop, even if offered.
		transport.Protocols = new(http.Protocols)
		transport.Protocols.SetHTTP1(true)
	}
	return transport
}

// wrapDialWithTracker returns a DialContext that consults tracker before
// each dial: a host within cooldown gets a single probe with a short
// deadline; a probe failure surfaces ErrHostUnreachable (non-retryable)
// instead of the original timeout error so the outer Fetch loop bails
// fast. Successful dials clear the marker; deny-CIDR rejections do not
// touch it (the failure mode is config, not network).
//
// AIDEV-NOTE: Per-Fetch retry interaction. Because markFailed runs
// inside the dialer (one layer below the Fetch retry loop), the FIRST
// failed dial in a single Fetch puts the host in cooldown immediately,
// so the SECOND attempt of that same Fetch already hits the probe
// path and bails. Effectively MaxRetries collapses to 1 probe-retry on
// dial failures (it remains in full effect for non-dial retryable
// errors like 5xx or partial reads). This is intentional — SPEC §1
// "never hang" prefers fast aggregate failure over a single Fetch
// burning the full ConnectTimeout × MaxRetries budget on a host that
// already proved unreachable. Operators who want the legacy budget
// can set upstream.unreachable_cooldown = "0s".
func wrapDialWithTracker(
	inner func(ctx context.Context, network, addr string) (net.Conn, error),
	tracker *unreachableTracker,
) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, splitErr := net.SplitHostPort(addr)
		// If we can't extract the host, fall through unmodified — the
		// inner dialer's own error will surface and the request fails as
		// it would today. The tracker is best-effort, never load-bearing.
		if splitErr != nil {
			return inner(ctx, network, addr)
		}
		inCooldown, probeT := tracker.inCooldown(host)
		if inCooldown && probeT > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, probeT)
			defer cancel()
		}
		conn, err := inner(ctx, network, addr)
		if err != nil {
			// Don't penalize the host for a deny-CIDR rejection — that's
			// configuration, not unreachability. Every other dial-layer
			// error counts as a network failure.
			if !errors.Is(err, errDialDenied) {
				tracker.markFailed(host)
				if inCooldown {
					// Wrap with both sentinels so errors.Is handles two
					// dispatches: ErrHostUnreachable surfaces the
					// fast-fail diagnosis to anyone who cares, and
					// ErrUpstreamUnavailable routes the response
					// through the same handler path as a normal
					// upstream-down miss (502 + Retry-After, with
					// tryServeStale eligibility on metadata).
					return nil, fmt.Errorf("%w: %w: %v",
						ErrUpstreamUnavailable, ErrHostUnreachable, err)
				}
			}
			return nil, err
		}
		tracker.markOK(host)
		return conn, nil
	}
}
