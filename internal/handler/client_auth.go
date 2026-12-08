package handler

// The client check of [[upstream_auth]] client_auth = "upstream" scopes: for
// every client request in such a scope the cache asks upstream — one HEAD
// carrying that client's own Authorization header, never stored — whether
// this client may have this URL, before anything is served, cache hits
// included.
//
// AIDEV-NOTE: security-relevant. The header goes to the probe and, for a
// client-only rule, to the request's own download (suiteReq.auth); never to a
// log line, an error string, a metric label or the cache. In a rule with
// credentials_file the downloads carry the cache's own credentials instead
// (the fetch client's Authorizer fills in an empty Target.Authorization),
// and the check never does (probeClient's NoAuthorizer). A check that
// cannot be made fails closed (502) and never serves a stale copy: a stale
// serve would hand cached bytes to a client nobody vouched for.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/fetch"
	"github.com/linsomniac/apt-cacher-ultra/internal/proxy"
	"github.com/linsomniac/apt-cacher-ultra/internal/upstreamauth"
)

// maxAuthorizationLen is the longest client Authorization value, in bytes,
// the check passes on; a longer one is a bad request.
const maxAuthorizationLen = 8192

// The request line's auth_check values and the check metrics' result label.
const (
	authCheckAllowed = "allowed"
	authCheckDenied  = "denied"
	authCheckFailed  = "failed"
)

// authCheckKey carries the check's result in the request's context to its
// request line (authCheckLogAttrs), as anchorTraceKey carries an anchor's.
type authCheckKey struct{}

// withAuthCheck returns r carrying the check's result for its request line.
func withAuthCheck(r *http.Request, result string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), authCheckKey{}, result))
}

// authCheckSlotTimeoutKey marks, in the request's context, a check whose
// budget ran out while it waited for a check slot (errCheckSlotTimeout).
type authCheckSlotTimeoutKey struct{}

// authCheckLogAttrs returns the request line's auth_check field: present
// only for a request that was checked; and auth_check_slot_timeout=true,
// only for a check whose budget ran out while it waited for a slot.
func authCheckLogAttrs(ctx context.Context) []any {
	v, _ := ctx.Value(authCheckKey{}).(string)
	if v == "" {
		return nil
	}
	attrs := []any{"auth_check", v}
	if st, _ := ctx.Value(authCheckSlotTimeoutKey{}).(bool); st {
		attrs = append(attrs, "auth_check_slot_timeout", true)
	}
	return attrs
}

// hasClientAuth reports whether set has a client_auth = "upstream" rule.
func hasClientAuth(set *upstreamauth.Set) bool {
	for _, st := range set.Status() {
		if st.ClientAuth {
			return true
		}
	}
	return false
}

// checkClient runs the client check for req. It returns the request's rule
// (nil out of every scope), the client's header for the request's own
// download — set only for a client-only rule — and whether to go on. When
// proceed is false it has answered the request and logged it.
//
// Out of scope, or in a scope without client_auth, it does nothing else: no
// upstream request, no log field.
//
// AIDEV-NOTE: the answer table (spec, Task 5). The answer judged is the last
// one: the probe follows redirects that stay on the URL's origin
// (fetch.Probe), so a server that redirects before it authenticates is
// judged by the redirect's target. 2xx, 304, a redirect to another host
// and — after the Range GET fallback only — 416 allow; 401/403 are passed
// on with upstream's WWW-Authenticate (auth_denied); any other 4xx is passed
// on (upstream_status); 5xx and every failure to ask (a redirect that cannot
// be followed or goes to another scheme or port of the same host,
// fetch.ErrProbeRedirect, included) are 502 + Retry-After
// (auth_check_failed) without a stale serve; a deny-range dial is 403
// (forbidden); a client that left is client_canceled. The check's own
// deadline (CheckTimeout, which covers the wait for a check slot and every
// redirect hop) expiring is a failure, not a cancellation.
func (h *Handler) checkClient(w http.ResponseWriter, r *http.Request, req *proxy.Request, start time.Time) (rule *upstreamauth.Rule, header string, proceed bool) {
	rule = h.upstreamAuth.Match(req.CanonicalScheme, req.CanonicalHost, req.Path)
	if rule == nil || !rule.ClientAuth {
		return rule, "", true
	}
	vals := r.Header.Values("Authorization")
	if len(vals) > 1 || (len(vals) == 1 && len(vals[0]) > maxAuthorizationLen) {
		http.Error(w, "bad request: one Authorization header of at most 8192 bytes", http.StatusBadRequest)
		h.logRequest(r, req.CanonicalHost, req.Path, "bad_request", http.StatusBadRequest, 0, false, 0, start)
		return rule, "", false
	}
	if len(vals) == 1 {
		header = vals[0]
	}

	checkStart := time.Now()
	res, err := h.probeClient(r.Context(), req, header)
	result := authCheckFailed
	switch {
	case err == nil && checkAllows(res):
		result = authCheckAllowed
	case err == nil && res.Status >= 400 && res.Status < 500:
		result = authCheckDenied
	}
	authCheckTotal.Inc(result, req.CanonicalHost)
	authCheckDurationSeconds.Observe(time.Since(checkStart).Seconds(), result, req.CanonicalHost)
	if result == authCheckAllowed {
		if !rule.ClientOnly() {
			header = ""
		}
		return rule, header, true
	}

	lr := withAuthCheck(r, result)
	switch {
	case err != nil && r.Context().Err() != nil:
		// The client left (while waiting for a check slot or for upstream).
		// Nothing reaches it; clientLeft writes the 503 every client_canceled
		// line records, so a synthetic (MITM) dispatch never ends in an
		// empty 200.
		clientLeft(w, r)
		h.logRequest(lr, req.CanonicalHost, req.Path, "client_canceled", http.StatusServiceUnavailable, 0, true, 0, start)
	case errors.Is(err, fetch.ErrTargetDenied):
		http.Error(w, "forbidden", http.StatusForbidden)
		h.logRequest(lr, req.CanonicalHost, req.Path, "forbidden", http.StatusForbidden, 0, true, 0, start)
	case errors.Is(err, fetch.ErrHostNotAllowed):
		// Startup refuses a rule for a host the allowlist forbids, so this
		// is defensive; answered as respondError answers it.
		http.Error(w, "forbidden", http.StatusForbidden)
		h.logRequest(lr, req.CanonicalHost, req.Path, "forbidden", http.StatusForbidden, 0, false, 0, start)
	case err != nil:
		// Transport error, the check's deadline (in the probe, or while it
		// waited for a check slot), a 407 from upstream.proxy.
		if errors.Is(err, errCheckSlotTimeout) {
			lr = lr.WithContext(context.WithValue(lr.Context(), authCheckSlotTimeoutKey{}, true))
		}
		h.writeBadGateway(w, lr, req, "auth_check_failed", 0, start)
	case res.Status == http.StatusUnauthorized || res.Status == http.StatusForbidden:
		for _, v := range res.WWWAuthenticate {
			w.Header().Add("WWW-Authenticate", v)
		}
		w.Header().Set(hdrXUpstreamStat, strconv.Itoa(res.Status))
		http.Error(w, fmt.Sprintf("upstream status %d", res.Status), res.Status)
		h.logRequest(lr, req.CanonicalHost, req.Path, "auth_denied", res.Status, 0, true, res.Status, start)
	case result == authCheckDenied:
		w.Header().Set(hdrXUpstreamStat, strconv.Itoa(res.Status))
		http.Error(w, fmt.Sprintf("upstream status %d", res.Status), res.Status)
		h.logRequest(lr, req.CanonicalHost, req.Path, "upstream_status", res.Status, 0, true, res.Status, start)
	default:
		// 5xx (or a status no table row names).
		w.Header().Set(hdrXUpstreamStat, strconv.Itoa(res.Status))
		h.writeBadGateway(w, lr, req, "auth_check_failed", res.Status, start)
	}
	return rule, "", false
}

// siblingAuth returns the header for a download, made for req, of p: another
// path on req's own origin, not the URL the client named (a snapshot
// recovery's compressed sibling, an inline snapshot's InRelease). auth is
// req's header (suiteReq.auth). It is returned only when p is in the scope
// of the very rule req's own path is in; otherwise "" — the download goes
// out without a header.
//
// AIDEV-NOTE: security-relevant; the one rule for every download whose URL
// is not the request's own (Task 6 review, ruling 1). fetch.authorize
// checks only the origin, so without this a narrow path_prefix (say
// …/binary-amd64/by-hash/) would send the client's credential to a path the
// operator never put in scope (…/binary-amd64/Packages.gz). The reference
// rule is Match on req.Path: that is sr.rule, since checkClient computed it
// the same way and auth is non-empty only for that rule (client-only).
func (h *Handler) siblingAuth(req *proxy.Request, auth, p string) string {
	if auth == "" {
		return ""
	}
	own := h.upstreamAuth.Match(req.CanonicalScheme, req.CanonicalHost, req.Path)
	if own == nil || h.upstreamAuth.Match(req.CanonicalScheme, req.CanonicalHost, p) != own {
		return ""
	}
	return auth
}

// upstreamURLOnPort reports whether raw, a request's UpstreamURL, reaches
// port: parsed as the check and the download parse it (net/http's
// url.Parse), with upstreamauth.EffectivePort (443 for an https URL
// without a port). A URL that does not parse reaches no port.
func upstreamURLOnPort(raw string, port int) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	p, ok := upstreamauth.EffectivePort(u)
	return ok && p == port
}

// checkAllows reports whether a probe's answer lets the client have the URL:
// 2xx, 3xx, and 416 only as the answer to the Range GET fallback. The only
// 3xx a probe returns are 304 and a redirect to another host: it follows
// same-origin redirects and fails on every other 3xx (fetch.Probe).
func checkAllows(res *fetch.ProbeResult) bool {
	switch {
	case res.Status >= 200 && res.Status < 400:
		return true
	case res.Status == http.StatusRequestedRangeNotSatisfiable:
		return res.RangeFallback
	}
	return false
}

// errCheckSlotTimeout wraps the error of a check whose CheckTimeout ran out
// while it waited for a check slot (its own context still alive).
var errCheckSlotTimeout = errors.New("client check: timed out waiting for a check slot")

// probeClient asks upstream about req's URL with the client's header: a
// check slot for the host (CheckLimiter), then the probe (its same-origin
// redirect hops included, on the one slot), all under one budget,
// CheckTimeout, that starts before the slot is asked for.
//
// AIDEV-NOTE: security-relevant. NoAuthorizer keeps the cache's own
// credentials (a rule with both switches) off the check: a client without
// a header must be asked about with no header. Were the fetch client's
// Authorizer to fill it in, upstream would accept every client.
//
// AIDEV-NOTE: the budget covers the slot wait on purpose (final review F2).
// Through MITM, ctx is the tunnel manager's, not the client connection's,
// so a request whose apt gave up (30 s) would otherwise stay queued behind
// a slow or black-holed upstream and later spend a slot and a HEAD for
// nobody. Running out while waiting is errCheckSlotTimeout (502
// auth_check_failed, auth_check_slot_timeout on the request line); ctx
// ending first is still the client leaving.
func (h *Handler) probeClient(ctx context.Context, req *proxy.Request, header string) (*fetch.ProbeResult, error) {
	pctx, cancel := context.WithTimeout(ctx, h.checkTimeout)
	defer cancel()
	release, err := h.checkLimiter.Acquire(pctx, req.CanonicalHost)
	defer release()
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w: %w", errCheckSlotTimeout, err)
		}
		return nil, err
	}
	return h.prober.Probe(pctx, &fetch.Target{
		CanonicalHost: req.CanonicalHost,
		URL:           req.UpstreamURL,
		Authorization: header,
		NoAuthorizer:  true,
	})
}
