package fetch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// AIDEV-NOTE: this file and the redirect rule in New's CheckRedirect are the
// one place that decides when a credential may leave the process. Two rules:
//
//  1. Sending (authorize): the header is set only for an https URL whose host
//     is the target's canonical host. Its value is the Target's own (a
//     client's header) or, failing that, the Authorizer's (the cache's own
//     credentials, [[upstream_auth]] credentials_file).
//  2. Redirects (CheckRedirect, using sameOrigin): once any hop of a fetch
//     left the original scheme, host or port the header is stripped, and it
//     is never put back (the A -> B -> A case) because every hop is compared
//     with the first request and with every hop in between.
//
// Both rules have table tests in auth_test.go; change them together.

// Authorizer supplies the cache's own credentials ([[upstream_auth]]
// credentials_file): the Authorization header value for u, a request to
// canonicalHost, or "" for none. *upstreamauth.Set implements it.
type Authorizer interface {
	Authorization(canonicalHost string, u *url.URL) string
}

// authorize sets the Authorization header on req when that is allowed: the
// request is https, its host is the target's canonical host, and there is a
// value. The value is target.Authorization (a client's own header) when set;
// otherwise, unless target.NoAuthorizer, the client's Authorizer's answer
// for req.URL (the cache's own credentials). Otherwise no header is sent.
// Request construction is the only caller, so the Authorizer is asked once
// per request a fetch starts (each attempt, each probe) and never for a
// redirect hop; redirects are policed by CheckRedirect.
//
// AIDEV-NOTE: security-relevant. The sending rule is checked BEFORE the
// Authorizer is asked and applies to both sources alike: an Authorizer
// that answered for an http URL or another host would still send nothing.
// Target.Authorization winning keeps a client-only scope's header on its
// own download; NoAuthorizer keeps the cache's credentials off the
// handler's client check (otherwise every client would pass it).
func (c *Client) authorize(req *http.Request, target *Target) {
	if req.URL.Scheme != "https" {
		return
	}
	if normalizeHost(req.URL.Hostname()) != normalizeHost(target.CanonicalHost) {
		return
	}
	value := target.Authorization
	if value == "" && !target.NoAuthorizer && c.authorizer != nil {
		value = c.authorizer.Authorization(target.CanonicalHost, req.URL)
	}
	if value == "" {
		return
	}
	req.Header.Set("Authorization", value)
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

// ProbeResult is upstream's answer to Probe.
type ProbeResult struct {
	Status          int
	WWWAuthenticate []string // upstream's values, in order; nil when none
	RangeFallback   bool     // Status is the answer to the Range GET, not to a HEAD
}

// Probe asks upstream about target.URL without downloading it and without
// following redirects: one HEAD, or, when HEAD answers 405 or 501, one GET
// with "Range: bytes=0-0" whose body is not read. No retries. The caller's
// ctx is the deadline. Any upstream status is a result, not an error.
//
// AIDEV-NOTE: Probe is how the handler asks "may this client have this URL"
// before serving from cache. It uses probeClient (shared transport, so deny
// ranges, upstream.proxy, unreachable tracking and usage accounting apply)
// and must never follow a redirect: a 3xx is the answer. The response body
// is closed unread; draining it would download the object.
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

func (c *Client) probeOnce(ctx context.Context, target *Target, method string) (*ProbeResult, error) {
	req, err := http.NewRequestWithContext(ctx, method, target.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("fetch: new request: %w", err)
	}
	req.Header.Set("User-Agent", c.userAgent)
	if method == http.MethodGet {
		req.Header.Set("Range", "bytes=0-0")
	}
	c.authorize(req, target)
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
	return &ProbeResult{
		Status:          resp.StatusCode,
		WWWAuthenticate: append([]string(nil), resp.Header.Values("WWW-Authenticate")...),
	}, nil
}
