package proxy

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// parsedURI is the intermediate form produced by parseRequestURI: it
// distinguishes the proxy-mode (absolute-URI) and mirror-mode (abs_path)
// cases the apt clients can present on the request line.
type parsedURI struct {
	absolute bool   // true if the request had scheme+authority
	scheme   string // populated when absolute
	host     string // raw authority including any :port
	path     string // always starts with "/"
}

// parseRequestURI splits the wire-form request URI into its components.
// It accepts:
//   - absolute-URI form: "http://host[:port]/path"  (proxy mode)
//   - abs_path form:     "/path"                    (mirror mode)
//
// Any other shape (relative reference like "foo/bar", "*", etc.) is
// rejected. We deliberately accept only http/https schemes here; the
// HTTPS/// magic is detected later and mutates the canonical form.
//
// A query string is dropped: the request gets the cache key and the
// upstream URL of its path alone, so "/Packages?x=1" is "/Packages".
// Fragments are rejected.
//
// AIDEV-NOTE: issue #19, decided by Sean on 2026-11-28. Queries used to be
// rejected (a 400) so that "/Packages?x=1" would not alias "/Packages" in
// the cache — apt itself never sends one. But Ubuntu's release upgrader
// sends its own requests through Acquire::http::Proxy, asks for
// ".../dist-upgrader-all/current/ReleaseAnnouncement?lang=<locale>" and
// aborts the upgrade on any HTTP error. The archive ignores the query (it
// serves a file), so the alias is what upstream does anyway. An upstream
// whose answer does depend on the query gets the path's answer here; if
// one turns up, forward the query without caching it rather than widen
// the cache key. Only the request line's query goes: an encoded "%3F" is
// part of the path, and u.Path below never holds the query.
func parseRequestURI(raw string) (*parsedURI, error) {
	if strings.HasPrefix(raw, "/") {
		// Mirror mode. Validate and percent-decode the path the same way
		// url.Parse would, so callers see canonical bytes downstream.
		u, err := url.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidURI, err)
		}
		// AIDEV-NOTE: a parsed mirror-mode URI must have empty scheme and
		// authority. If url.Parse produced anything else, reject — apt
		// does not send fragments and we don't want them silently
		// affecting cache key derivation.
		if u.Scheme != "" || u.Host != "" {
			return nil, fmt.Errorf("%w: unexpected scheme/host in relative URI %q", ErrInvalidURI, raw)
		}
		if u.Fragment != "" {
			return nil, fmt.Errorf("%w: fragment not supported: %q", ErrInvalidURI, raw)
		}
		return &parsedURI{absolute: false, path: u.Path}, nil
	}

	// Absolute-URI. Must parse as an absolute URL with an authority.
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidURI, err)
	}
	if !u.IsAbs() {
		return nil, fmt.Errorf("%w: not absolute and not abs_path: %q", ErrInvalidURI, raw)
	}

	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedScheme, scheme)
	}
	// AIDEV-NOTE: userinfo in proxy-form requests is rejected here for two
	// reasons: (1) apt does not authenticate to its proxy via URL userinfo,
	// so any request that carries it is anomalous, and (2) the raw request
	// URI gets passed through structured logs and error messages where a
	// `user:pass@host` credential would otherwise leak. Reject upfront so
	// the credential never reaches a log line, a remap regex, or a fetch.
	if u.User != nil {
		return nil, fmt.Errorf("%w: userinfo not supported in absolute URI", ErrInvalidURI)
	}
	if u.Fragment != "" {
		return nil, fmt.Errorf("%w: fragment not supported", ErrInvalidURI)
	}
	path := u.Path
	if path == "" {
		path = "/"
	}
	if isHTTPSMagic(u.Host, path) && u.RawPath != "" {
		if !strings.HasPrefix(u.RawPath, "///") {
			return nil, fmt.Errorf("%w: invalid upstream authority", ErrInvalidHTTPSMagic)
		}
		rawHost := firstSegment(strings.TrimPrefix(u.RawPath, "///"))
		decodedHost := firstSegment(strings.TrimPrefix(path, "///"))
		if strings.Contains(rawHost, "@") || strings.Contains(decodedHost, "@") {
			return nil, fmt.Errorf("%w: userinfo not supported in HTTPS/// authority", ErrInvalidHTTPSMagic)
		}
		if rawHost != decodedHost {
			return nil, fmt.Errorf("%w: invalid upstream authority", ErrInvalidHTTPSMagic)
		}
	}
	return &parsedURI{
		absolute: true,
		scheme:   scheme,
		host:     u.Host,
		path:     path,
	}, nil
}

// isHTTPSMagic reports whether the request is using the
// `http://HTTPS///<real-host>/<path>` apt-cacher-ng convention for
// HTTPS-only upstreams. SPEC §2.3 / §3.4.
//
// After url.Parse:
//   - host is the literal "HTTPS"
//   - path begins with "///" (the host/path separator consumes one slash;
//     the convention's two extras stay in the path)
//
// Some clients vary the case ("HTTPS" vs "https"). We match
// case-insensitively to be liberal in what we accept.
func isHTTPSMagic(host, path string) bool {
	return strings.EqualFold(host, "HTTPS") && strings.HasPrefix(path, "///")
}

// splitHTTPSMagic extracts the real upstream host and path from a magic
// URL's path. Input path begins with "///" (verified by isHTTPSMagic).
// Returns (host, path, error) where path always begins with "/".
//
// AIDEV-NOTE: parseRequestURI already parsed the outer URL
// ("http://HTTPS///..."), which placed the real authority in u.Path
// where url.Parse does not check authority syntax or reject userinfo.
// Validate the extracted authority here — rejecting userinfo ('@') and
// malformed host/port syntax — without echoing the raw authority in
// error strings so credentials never leak into responses or logs.
func splitHTTPSMagic(path string) (string, string, error) {
	rest := strings.TrimPrefix(path, "///")
	if rest == "" {
		return "", "", fmt.Errorf("%w: missing real upstream host", ErrInvalidHTTPSMagic)
	}
	host := rest
	realPath := "/"
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		host = rest[:slash]
		realPath = rest[slash:]
	}
	if host == "" {
		return "", "", fmt.Errorf("%w: empty upstream host", ErrInvalidHTTPSMagic)
	}
	if strings.Contains(host, "@") {
		return "", "", fmt.Errorf("%w: userinfo not supported in HTTPS/// authority", ErrInvalidHTTPSMagic)
	}
	// Validate the extracted authority via Go's scheme-relative URL parser
	// (host is non-empty and slash-free, so "//"+host always parses as an
	// authority without triggering the upstream-URL concatenation guard).
	u, err := url.Parse("//" + host)
	if err != nil {
		return "", "", fmt.Errorf("%w: invalid upstream authority", ErrInvalidHTTPSMagic)
	}
	if u.User != nil {
		return "", "", fmt.Errorf("%w: userinfo not supported in HTTPS/// authority", ErrInvalidHTTPSMagic)
	}
	if u.Scheme != "" || u.Host == "" || u.Hostname() == "" || u.Opaque != "" || u.Path != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Host != host {
		return "", "", fmt.Errorf("%w: invalid upstream authority", ErrInvalidHTTPSMagic)
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", "", fmt.Errorf("%w: invalid upstream port", ErrInvalidHTTPSMagic)
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", "", fmt.Errorf("%w: invalid upstream port", ErrInvalidHTTPSMagic)
		}
	}
	return host, realPath, nil
}

func firstSegment(s string) string {
	if i := strings.IndexByte(s, '/'); i >= 0 {
		return s[:i]
	}
	return s
}

// splitHostPort separates a host[:port] string into its bare host and
// (optional) port pieces. Bracketed IPv6 hosts ("[::1]:80") are handled
// correctly. We don't reach for net.SplitHostPort because we'd rather
// not couple Parse to net's DNS semantics, and the canonical-host logic
// needs to handle malformed input gracefully (leave it alone) rather
// than erroring out.
func splitHostPort(host string) (bare, port string) {
	if host == "" {
		return "", ""
	}
	if host[0] == '[' {
		end := strings.IndexByte(host, ']')
		if end < 0 {
			return host, "" // malformed, treat whole string as host
		}
		bare = host[:end+1]
		if end+1 < len(host) && host[end+1] == ':' {
			port = host[end+2:]
		}
		return bare, port
	}
	if i := strings.LastIndexByte(host, ':'); i >= 0 {
		return host[:i], host[i+1:]
	}
	return host, ""
}

// stripPort drops a trailing :port from a host. Kept for any caller that
// wants only the bare host; new code should reach for splitHostPort.
func stripPort(host string) string {
	bare, _ := splitHostPort(host)
	return bare
}
