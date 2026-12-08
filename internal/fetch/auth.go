package fetch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/linsomniac/apt-cacher-ultra/internal/observability"
)

// AIDEV-NOTE: this file and the redirect rules in New's two CheckRedirects
// (httpClient's for downloads, probeClient's for Probe) are the one place
// that decides when a credential may leave the process. Two rules:
//
//  1. Sending (authorize): the header is set only for an https URL whose host
//     is the target's canonical host. Its value is the Target's own (a
//     client's header) or, failing that, the Authorizer's (the cache's own
//     credentials, [[upstream_auth]] credentials_file).
//  2. Redirects (CheckRedirect -> reauthorizeHop, using sameOrigin): once
//     any hop of a fetch left the original scheme, host or port the header
//     is stripped, and it is never put back (the A -> B -> A case) because
//     every hop is compared with the first request and with every hop in
//     between. While the chain stays the same origin, a header that is the
//     Authorizer's is decided again for each hop by HopAuthorization (only
//     inside the first URL's own rule); a Target's own header follows the
//     hop unchanged; a request that started without one never gains one
//     from this process. (On a download, net/http still turns a user and
//     password that upstream wrote into a Location into a Basic header for
//     a hop without one, as it always did; Probe drops them.)
//
// Both rules have table tests in auth_test.go; change them together.

// Authorizer supplies the cache's own credentials ([[upstream_auth]]
// credentials_file). *upstreamauth.Set implements it.
type Authorizer interface {
	// Authorization is the header value for u, the first request of a
	// fetch to canonicalHost, or "" for none.
	Authorization(canonicalHost string, u *url.URL) string
	// HopAuthorization is the header value for hop, a same-origin redirect
	// hop of a fetch that started at first and was sent a credential, or ""
	// for none. It must answer "" unless hop is inside the same scope (the
	// same [[upstream_auth]] rule) as first: a hop never gains or switches
	// scope (see upstreamauth.Set.HopAuthorization).
	HopAuthorization(canonicalHost string, first, hop *url.URL) string
}

// authorize sets the Authorization header on req when that is allowed: the
// request is https, its host is the target's canonical host, and there is a
// value. The value is target.Authorization (a client's own header) when set;
// otherwise, unless target.NoAuthorizer, the client's Authorizer's answer
// for req.URL (the cache's own credentials). Otherwise no header is sent.
// Request construction calls it for each request a fetch starts (each
// attempt, each probe) and uses the request it returns. When the header is
// the Authorizer's (it answered a value), the returned request's context
// records that, and CheckRedirect asks its HopAuthorization for each
// same-origin redirect hop (reauthorizeHop). A request it gave nothing is
// not marked, so none of its hops can gain a credential.
//
// AIDEV-NOTE: security-relevant. The sending rule is checked BEFORE the
// Authorizer is asked and applies to both sources alike: an Authorizer
// that answered for an http URL or another host would still send nothing.
// Target.Authorization winning keeps a client-only scope's header on its
// own download; NoAuthorizer keeps the cache's credentials off the
// handler's client check (otherwise every client would pass it).
func (c *Client) authorize(req *http.Request, target *Target) *http.Request {
	if req.URL.Scheme != "https" {
		return req
	}
	if normalizeHost(req.URL.Hostname()) != normalizeHost(target.CanonicalHost) {
		return req
	}
	value := target.Authorization
	if value == "" && !target.NoAuthorizer && c.authorizer != nil {
		value = c.authorizer.Authorization(target.CanonicalHost, req.URL)
		if value != "" {
			req = req.WithContext(context.WithValue(req.Context(), authorizerSourceKey{}, target.CanonicalHost))
		}
	}
	if value != "" {
		req.Header.Set("Authorization", value)
	}
	return req
}

// authorizerSourceKey marks, in a request's context, a request whose
// Authorization header is the client's Authorizer's answer; its value is
// the target's canonical host. net/http gives every redirect hop the first
// request's context, so CheckRedirect sees it on each hop.
type authorizerSourceKey struct{}

// reauthorizeHop applies the redirect rule to hop req (via[0] is the first
// request of the fetch):
//
//   - once the chain has left the first request's origin, no header, ever
//     again (sameOriginChain);
//   - otherwise, when the first request's header is the Authorizer's,
//     exactly what HopAuthorization answers for (first URL, hop URL): a
//     value only inside the first URL's own rule, re-picked for the hop;
//     none for "";
//   - otherwise (a Target's own header, or none) the header net/http copied
//     stays as it is: a request that started without a header has none to
//     copy, and is never given one.
//
// AIDEV-NOTE: security-relevant (Fix round 1, ruling R2 as amended by R2').
// The cache's credentials are scoped by rule (path_prefix) and by the
// credentials file's own entries; net/http copies the first request's
// header to a same-origin hop whatever its path, so without the re-decision
// a 302 from /public/r to /private/y would carry /public/'s credentials out
// of their scope. The re-decision never moves a hop into ANOTHER rule
// (rules differ in policy: an unchecked request redirected into a
// client_auth scope must not get that scope's credential). The source
// travels in the request context (set by authorize, read-only here), so
// concurrent fetches on one Client cannot see each other's. A NoAuthorizer
// or Target-header request carries no mark. Probe's client (probeClient)
// calls this too, for the same-origin redirects it follows; it never
// follows one that leaves the origin.
//
// AIDEV-NOTE (final review F5): a hop of a fetch that started with the
// Authorizer's credential and goes without it logs DEBUG
// upstream_auth_credentials_dropped_on_redirect (reason left_origin or
// outside_rule; the hop's host and escaped path, never its query or any
// header value), so an upstream's later 401 does not read, in the logs, as
// a refused credential. Only marked requests log: a Target's own header
// and a request without one are unchanged and silent.
func reauthorizeHop(a Authorizer, logger *slog.Logger, req *http.Request, via []*http.Request) {
	host, marked := req.Context().Value(authorizerSourceKey{}).(string)
	if !sameOriginChain(req, via) {
		req.Header.Del("Authorization")
		if marked {
			logCredentialsDropped(logger, req, host, "left_origin")
		}
		return
	}
	if !marked || a == nil {
		return
	}
	req.Header.Del("Authorization")
	// sameOriginChain made this hop https on the first request's host and
	// port, and authorize marked the first request only after checking that
	// host is the canonical host: the sending rule holds for the hop.
	if v := a.HopAuthorization(host, via[0].URL, req.URL); v != "" {
		req.Header.Set("Authorization", v)
		return
	}
	logCredentialsDropped(logger, req, host, "outside_rule")
}

// logCredentialsDropped logs that hop req goes without the cache's own
// credential its fetch started with (reauthorizeHop's AIDEV-NOTE).
func logCredentialsDropped(logger *slog.Logger, req *http.Request, canonicalHost, reason string) {
	if logger == nil {
		return
	}
	ctx := req.Context()
	observability.AdoptionLogger(ctx, observability.WorkLogger(ctx, logger)).Debug(
		"upstream_auth_credentials_dropped_on_redirect",
		"canonical_host", canonicalHost,
		"host", req.URL.Host,
		"path", req.URL.EscapedPath(),
		"reason", reason)
}

// sameOrigin reports whether a and b are both https and have the same host
// (case-blind, trailing dot ignored) and the same effective port (an absent
// port is 443).
func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	if !strings.EqualFold(a.Scheme, "https") || !strings.EqualFold(b.Scheme, "https") {
		return false
	}
	return normalizeHost(a.Hostname()) == normalizeHost(b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

// sameOriginChain reports whether req and every request in via[1:] are the
// same origin as via[0], the request the fetch started with.
func sameOriginChain(req *http.Request, via []*http.Request) bool {
	if len(via) == 0 {
		return false
	}
	first := via[0].URL
	if !sameOrigin(req.URL, first) {
		return false
	}
	for _, v := range via[1:] {
		if !sameOrigin(v.URL, first) {
			return false
		}
	}
	return true
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	return "443"
}

// maxProbeRedirects is the most same-origin redirects Probe follows before
// it gives up with ErrProbeRedirect.
const maxProbeRedirects = 5

// ErrProbeRedirect is Probe's error for a 3xx answer that decides nothing:
// more than maxProbeRedirects same-origin redirects in a row, a redirect
// without a usable Location, a redirect to another scheme or port of the
// same host, or a 3xx that is neither 304 nor a redirect.
var ErrProbeRedirect = errors.New("fetch: probe: redirect cannot be followed")

// ProbeResult is upstream's answer to Probe.
type ProbeResult struct {
	Status          int
	WWWAuthenticate []string // upstream's values, in order; nil when none
	RangeFallback   bool     // Status is the answer to the Range GET, not to a HEAD
}

// Probe asks upstream about target.URL without downloading it: one HEAD, or,
// when the HEAD's answer is 405 or 501, one GET with "Range: bytes=0-0"
// whose body is not read. Each of the two follows redirects that stay on
// target.URL's origin (https, same host and port), at most
// maxProbeRedirects, and the result is the last answer; a redirect to
// another host is not followed and is itself the result. No retries. The
// caller's ctx is the deadline for all of it. An upstream status is a
// result, not an error, except a 3xx that decides nothing
// (ErrProbeRedirect).
//
// The error may quote a URL or a Location header (net/http's own errors
// do): it is for errors.Is, not for a log line or a response body.
//
// AIDEV-NOTE: Probe is how the handler asks "may this client have this URL"
// before serving from cache. It uses probeClient (shared transport, so deny
// ranges, upstream.proxy, unreachable tracking and usage accounting apply).
// Same-origin redirects are followed because a server may redirect before
// it authenticates (nginx's rewrite phase runs before its access phase): the
// redirect says nothing about the client, its target's answer does. A
// redirect to another host stays "the answer" (a repository that sends an
// authorized download to a CDN), and so the only 3xx results are 304 and
// such a redirect (probe3xxIsAnAnswer). The last response's body is closed
// unread; draining it would download the object. (net/http itself reads at
// most 2 KiB of the body of a redirect it follows, to reuse the connection.)
func (c *Client) Probe(ctx context.Context, target *Target) (*ProbeResult, error) {
	if target == nil {
		return nil, errors.New("fetch: nil target")
	}
	ctx = withTransfer(ctx, target.CanonicalHost, "client_auth_check")
	if err := c.preflight(target); err != nil {
		return nil, err
	}
	res, err := c.probeOnce(ctx, target, http.MethodHead)
	if err != nil {
		return nil, err
	}
	if res.Status != http.StatusMethodNotAllowed && res.Status != http.StatusNotImplemented {
		return res, nil
	}
	// The HEAD result (including its WWW-Authenticate) is dropped on
	// purpose: the Range GET is upstream's answer to the question.
	res, err = c.probeOnce(ctx, target, http.MethodGet)
	if err != nil {
		return nil, err
	}
	res.RangeFallback = true
	return res, nil
}

// probe3xxIsAnAnswer returns nil when resp, the last response of a probe
// that started at first, may be the probe's result: any status outside
// 3xx, a 304, or a redirect (301, 302, 303, 307, 308) whose Location names
// another host than first (case-blind, trailing dot ignored). Every other
// 3xx is ErrProbeRedirect.
//
// AIDEV-NOTE: security-relevant. The handler's client check counts a 3xx
// result as "allowed", so this is the one place that says which 3xx may
// reach it. What comes back from probeClient unfollowed and must not pass
// as a "yes" nobody gave:
//   - a redirect without a Location, and a 3xx net/http does not treat as a
//     redirect (300, 305);
//   - a redirect to the first URL's own host on another scheme or port.
//     It is not a CDN hand-off, and it is what a server that redirects
//     before it authenticates answers behind a TLS-terminating load
//     balancer (nginx builds "http://host:8080/..." from its own listener).
//     The client's header must not go to another scheme or port, so it
//     cannot be followed and judged; it fails the check instead;
//   - a redirect to the same origin, which cannot come back while
//     probeClient's CheckRedirect follows every one; refused here so that a
//     change there fails closed.
//
// The errors made here name the status only, never the Location.
func probe3xxIsAnAnswer(first *url.URL, resp *http.Response) error {
	switch s := resp.StatusCode; {
	case s < 300 || s >= 400 || s == http.StatusNotModified:
		return nil
	case s != http.StatusMovedPermanently && s != http.StatusFound && s != http.StatusSeeOther &&
		s != http.StatusTemporaryRedirect && s != http.StatusPermanentRedirect:
		return fmt.Errorf("%w: status %d is not a redirect", ErrProbeRedirect, s)
	}
	loc, err := resp.Location()
	if err != nil {
		return fmt.Errorf("%w: status %d without a usable Location", ErrProbeRedirect, resp.StatusCode)
	}
	if normalizeHost(loc.Hostname()) == normalizeHost(first.Hostname()) {
		return fmt.Errorf("%w: status %d to the same host was not followed", ErrProbeRedirect, resp.StatusCode)
	}
	return nil
}

func (c *Client) probeOnce(ctx context.Context, target *Target, method string) (*ProbeResult, error) {
	req, err := http.NewRequestWithContext(ctx, method, target.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("fetch: new request: %w", err)
	}
	req.Header.Set("User-Agent", c.userAgent)
	if method == http.MethodGet {
		req.Header.Set("Range", "bytes=0-0")
	}
	req = c.authorize(req, target)
	resp, err := c.probeClient.Do(req)
	if err != nil {
		if errors.Is(err, errDialDenied) {
			return nil, fmt.Errorf("%w: %v", ErrTargetDenied, err)
		}
		return nil, err
	}
	_ = resp.Body.Close() // unread on purpose
	if c.proxyEnabled && resp.StatusCode == http.StatusProxyAuthRequired {
		return nil, ErrProxyAuthRequired
	}
	if err := probe3xxIsAnAnswer(req.URL, resp); err != nil {
		return nil, err
	}
	return &ProbeResult{
		Status:          resp.StatusCode,
		WWWAuthenticate: append([]string(nil), resp.Header.Values("WWW-Authenticate")...),
	}, nil
}
