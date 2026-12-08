package fetch

import (
	"net/http"
	"net/url"
	"strings"
)

// AIDEV-NOTE: this file and the redirect rule in New's CheckRedirect are the
// one place that decides when a credential may leave the process. Two rules:
//
//  1. Sending (authorize): the header is set only for an https URL whose host
//     is the target's canonical host.
//  2. Redirects (CheckRedirect, using sameOrigin): once any hop of a fetch
//     left the original scheme, host or port the header is stripped, and it
//     is never put back (the A -> B -> A case) because every hop is compared
//     with the first request and with every hop in between.
//
// Both rules have table tests in auth_test.go; change them together.

// authorize sets the Authorization header on req from target.Authorization
// when that is allowed: the value is non-empty, the request is https, and its
// host is the target's canonical host. Otherwise no header is sent. Request
// construction is the only caller; redirects are policed by CheckRedirect.
func (c *Client) authorize(req *http.Request, target *Target) {
	if target.Authorization == "" || req.URL.Scheme != "https" {
		return
	}
	if normalizeHost(req.URL.Hostname()) != normalizeHost(target.CanonicalHost) {
		return
	}
	req.Header.Set("Authorization", target.Authorization)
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
