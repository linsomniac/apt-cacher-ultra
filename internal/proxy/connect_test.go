package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/proxy/tlsmitm"
)

// TestParseConnectTarget_Accepted exercises the happy path.
// Each case must yield a populated ConnectTarget with the
// host normalized (lowercased, trailing-dot stripped, IDNA
// applied for non-ASCII).
func TestParseConnectTarget_Accepted(t *testing.T) {
	cases := []struct {
		name   string
		target string
		host   string
		port   int
	}{
		{"simple", "apt.corretto.aws:443", "apt.corretto.aws", 443},
		{"trailing dot stripped", "archive.ubuntu.com.:443", "archive.ubuntu.com", 443},
		{"uppercase lowercased", "ARCHIVE.Ubuntu.COM:443", "archive.ubuntu.com", 443},
		{"single label", "localhost:443", "localhost", 443},
		{"max-length label (63 chars)",
			"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.com:443",
			"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.com", 443},
		{"IDNA non-ASCII converts to punycode", "bücher.example:443", "xn--bcher-kva.example", 443},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseConnectTarget(tc.target)
			if err != nil {
				t.Fatalf("ParseConnectTarget(%q): %v", tc.target, err)
			}
			if got.LiteralHost != tc.host {
				t.Errorf("host = %q, want %q", got.LiteralHost, tc.host)
			}
			if got.Port != tc.port {
				t.Errorf("port = %d, want %d", got.Port, tc.port)
			}
		})
	}
}

// TestParseConnectTarget_Rejected walks every documented failure
// mode in SPEC6 §2.2 step 1 and asserts the right outcome enum
// fires. Missing a case here means the spec table moves out of
// step with the implementation; treat new failures as load-bearing.
func TestParseConnectTarget_Rejected(t *testing.T) {
	cases := []struct {
		name        string
		target      string
		wantOutcome ConnectOutcome
	}{
		// Structural / syntactic — outcome=bad_target.
		{"empty", "", OutcomeBadTarget},
		{"missing port", "apt.corretto.aws", OutcomeBadTarget},
		{"empty host", ":443", OutcomeBadTarget},
		{"empty port", "apt.corretto.aws:", OutcomeBadTarget},
		{"non-numeric port", "apt.corretto.aws:https", OutcomeBadTarget},
		{"port-only-non-numeric", "apt.corretto.aws:abc", OutcomeBadTarget},
		{"port < 1", "apt.corretto.aws:0", OutcomeBadTarget},
		{"port > 65535", "apt.corretto.aws:65536", OutcomeBadTarget},
		{"two colons unbracketed", "host:443:extra", OutcomeBadTarget},
		{"unbracketed IPv6", "::1:443", OutcomeBadTarget},
		{"single trailing dot", ".:443", OutcomeBadTarget},

		// IDNA / LDH — outcome=bad_host.
		{"label too long",
			"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.com:443",
			OutcomeBadHost},
		{"underscore in label", "foo_bar.com:443", OutcomeBadHost},
		{"label starts with hyphen", "-foo.com:443", OutcomeBadHost},
		{"label ends with hyphen", "foo-.com:443", OutcomeBadHost},
		{"empty middle label", "foo..com:443", OutcomeBadHost},

		// IP literal — outcome=ip_literal_host.
		{"IPv4 literal", "192.0.2.1:443", OutcomeIPLiteralHost},
		{"IPv6 bracketed", "[::1]:443", OutcomeIPLiteralHost},
		{"IPv6 bracketed v4-mapped", "[::ffff:192.0.2.1]:443", OutcomeIPLiteralHost},

		// Port — outcome=bad_port.
		{"port 80", "apt.corretto.aws:80", OutcomeBadPort},
		{"port 8443", "apt.corretto.aws:8443", OutcomeBadPort},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConnectTarget(tc.target)
			if err == nil {
				t.Fatalf("ParseConnectTarget(%q) succeeded; want %s", tc.target, tc.wantOutcome)
			}
			var ce *ErrConnectTarget
			if !errors.As(err, &ce) {
				t.Fatalf("ParseConnectTarget(%q) returned non-*ErrConnectTarget: %T %v", tc.target, err, err)
			}
			if ce.Outcome != tc.wantOutcome {
				t.Errorf("outcome = %s, want %s (reason=%q)", ce.Outcome, tc.wantOutcome, ce.Reason)
			}
		})
	}
}

// TestParseConnectTarget_TrailingDotMatchesNoDot proves that
// `host` and `host.` produce the SAME LiteralHost — the spec's
// requirement to canonicalize so a single host doesn't issue two
// distinct leaf certs.
func TestParseConnectTarget_TrailingDotMatchesNoDot(t *testing.T) {
	a, err := ParseConnectTarget("apt.corretto.aws:443")
	if err != nil {
		t.Fatal(err)
	}
	b, err := ParseConnectTarget("apt.corretto.aws.:443")
	if err != nil {
		t.Fatal(err)
	}
	if a.LiteralHost != b.LiteralHost {
		t.Errorf("trailing dot canonicalization failed: %q vs %q", a.LiteralHost, b.LiteralHost)
	}
}

// TestParseConnectTarget_CaseInsensitiveAlias proves that
// `HOST:443` and `host:443` produce the SAME LiteralHost.
func TestParseConnectTarget_CaseInsensitiveAlias(t *testing.T) {
	a, err := ParseConnectTarget("EXAMPLE.com:443")
	if err != nil {
		t.Fatal(err)
	}
	b, err := ParseConnectTarget("example.com:443")
	if err != nil {
		t.Fatal(err)
	}
	if a.LiteralHost != b.LiteralHost {
		t.Errorf("case-insensitive aliasing failed: %q vs %q", a.LiteralHost, b.LiteralHost)
	}
}

// TestErrConnectTarget_ErrorString asserts the formatted error
// includes the outcome and reason, so log lines remain greppable.
func TestErrConnectTarget_ErrorString(t *testing.T) {
	e := &ErrConnectTarget{Outcome: OutcomeBadTarget, Reason: "x"}
	s := e.Error()
	if !strings.Contains(s, "bad_target") || !strings.Contains(s, "x") {
		t.Errorf("Error() = %q, missing outcome or reason", s)
	}
}

// TestMITMContextRoundTrip proves the WithMITMContext / IsMITMContext
// pair works as the §6.2.1 logger integration contract: a request
// dispatched via the synthetic-request path carries the marker, and
// a normal request does not.
func TestMITMContextRoundTrip(t *testing.T) {
	plain := context.Background()
	if IsMITMContext(plain) {
		t.Error("a fresh background ctx claims to be MITM")
	}
	tagged := WithMITMContext(plain)
	if !IsMITMContext(tagged) {
		t.Error("WithMITMContext-decorated ctx not detected by IsMITMContext")
	}
	// Deliberately exercise the nil-context path to verify
	// IsMITMContext is nil-safe; staticcheck SA1012 doesn't apply
	// to a test asserting that nil-tolerance behaviour.
	//nolint:staticcheck // SA1012: nil context is the property under test
	if IsMITMContext(nil) {
		t.Error("nil ctx claims to be MITM")
	}
}

// ============================================================================
// ServeCONNECT integration tests
// ============================================================================

// TestServeCONNECT_DeniedByGate exercises the §2.2 step 2 short-
// circuit: a CONNECT to a host the signing predicate rejects must
// return 403 + denied_host outcome (denied_gate=signing) and MUST
// NOT reach hijack/cert/handshake.
func TestServeCONNECT_DeniedByGate(t *testing.T) {
	srv, _, _ := newTestConnectServer(t, testConnectOpts{
		signingGate: func(host string) bool { return host == "approved.example.com" },
		fetchGate:   func(host string) bool { return true },
	})
	defer srv.Close()

	resp, body := connectExpectStatus(t, srv.Listener.Addr().String(), "denied.example.com:443", 403)
	if resp.StatusCode != 403 {
		t.Errorf("status = %d, want 403", resp.StatusCode)
	}
	if !strings.Contains(string(body), "forbidden") {
		t.Errorf("body = %q, expected 'forbidden'", body)
	}
}

// TestServeCONNECT_BadTargetReturns400 exercises the §2.2 step 1
// short-circuit. A malformed CONNECT target must return 400
// + bad_target outcome.
func TestServeCONNECT_BadTargetReturns400(t *testing.T) {
	srv, _, _ := newTestConnectServer(t, testConnectOpts{
		signingGate: func(host string) bool { return true },
		fetchGate:   func(host string) bool { return true },
	})
	defer srv.Close()

	resp, _ := connectExpectStatus(t, srv.Listener.Addr().String(), "no-port-here", 400)
	if resp.StatusCode != 400 {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
}

// TestServeCONNECT_HappyPath performs a full §2.2 pipeline:
// CONNECT → 200 → TLS handshake (using the test CA as trust root)
// → inner GET → dispatcher invoked with synthetic *http.Request
// carrying RequestURI="https://host/path" + MITM context.
func TestServeCONNECT_HappyPath(t *testing.T) {
	var dispatchedReq *http.Request
	srv, ca, _ := newTestConnectServer(t, testConnectOpts{
		signingGate: func(host string) bool { return true },
		fetchGate:   func(host string) bool { return true },
		dispatch: func(w http.ResponseWriter, r *http.Request) {
			dispatchedReq = r
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(200)
			_, _ = w.Write([]byte("hello"))
		},
	})
	defer srv.Close()

	clientCAPool := x509.NewCertPool()
	clientCAPool.AddCert(ca.Cert)

	rawConn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = rawConn.Close() }()

	if _, err := rawConn.Write([]byte("CONNECT example.test:443 HTTP/1.1\r\nHost: example.test:443\r\n\r\n")); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}

	br := bufio.NewReader(rawConn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read CONNECT response: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("CONNECT status = %d, want 200", resp.StatusCode)
	}

	tlsConn := tls.Client(&prereadConn{Conn: rawConn, br: br}, &tls.Config{
		ServerName: "example.test",
		RootCAs:    clientCAPool,
		MinVersion: tls.VersionTLS12,
	})
	if err := tlsConn.Handshake(); err != nil {
		t.Fatalf("client handshake: %v", err)
	}

	req, _ := http.NewRequest("GET", "/some/path", nil)
	req.Host = "example.test"
	if err := req.Write(tlsConn); err != nil {
		t.Fatalf("write inner request: %v", err)
	}

	innerResp, err := http.ReadResponse(bufio.NewReader(tlsConn), req)
	if err != nil {
		t.Fatalf("read inner response: %v", err)
	}
	defer func() { _ = innerResp.Body.Close() }()
	innerBody, _ := io.ReadAll(innerResp.Body)
	if string(innerBody) != "hello" {
		t.Errorf("inner body = %q, want %q", innerBody, "hello")
	}

	// SPEC6 §6.3: inner response must advertise Connection: close so
	// HTTP/1.1 clients (apt) cannot mistakenly assume keepalive
	// within the single-shot CONNECT tunnel and pipeline a second
	// request.
	if !innerResp.Close {
		t.Errorf("§6.3 inner response Close = false; expected Connection: close")
	}
	// SPEC6 §6.3: inner response carries the X-Acu-Mitm: 1 marker.
	if got := innerResp.Header.Get("X-Acu-Mitm"); got != "1" {
		t.Errorf("inner response X-Acu-Mitm = %q, want %q", got, "1")
	}

	if dispatchedReq == nil {
		t.Fatal("dispatcher was never called")
	}
	wantURI := "https://example.test/some/path"
	if dispatchedReq.RequestURI != wantURI {
		t.Errorf("synthetic RequestURI = %q, want %q", dispatchedReq.RequestURI, wantURI)
	}
	if dispatchedReq.Host != "example.test" {
		t.Errorf("synthetic Host = %q, want example.test", dispatchedReq.Host)
	}
	if dispatchedReq.Method != "GET" {
		t.Errorf("synthetic Method = %q, want GET", dispatchedReq.Method)
	}
	if !IsMITMContext(dispatchedReq.Context()) {
		t.Error("synthetic request context lacks MITM marker")
	}
}

// TestServeCONNECT_InnerMethodRejected exercises §2.2 step 6: an
// inner request with method other than GET/HEAD must produce 405
// + inner_method_rejected outcome.
func TestServeCONNECT_InnerMethodRejected(t *testing.T) {
	dispatched := false
	srv, ca, _ := newTestConnectServer(t, testConnectOpts{
		signingGate: func(host string) bool { return true },
		fetchGate:   func(host string) bool { return true },
		dispatch: func(w http.ResponseWriter, r *http.Request) {
			dispatched = true
		},
	})
	defer srv.Close()

	clientCAPool := x509.NewCertPool()
	clientCAPool.AddCert(ca.Cert)

	rawConn, _ := net.Dial("tcp", srv.Listener.Addr().String())
	defer func() { _ = rawConn.Close() }()
	_, _ = rawConn.Write([]byte("CONNECT example.test:443 HTTP/1.1\r\nHost: example.test:443\r\n\r\n"))
	br := bufio.NewReader(rawConn)
	if _, err := http.ReadResponse(br, nil); err != nil {
		t.Fatalf("CONNECT resp: %v", err)
	}
	tlsConn := tls.Client(&prereadConn{Conn: rawConn, br: br}, &tls.Config{
		ServerName: "example.test", RootCAs: clientCAPool, MinVersion: tls.VersionTLS12,
	})
	if err := tlsConn.Handshake(); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	// Send a POST — the spec says reject with 405.
	post, _ := http.NewRequest("POST", "/x", strings.NewReader(""))
	post.Host = "example.test"
	if err := post.Write(tlsConn); err != nil {
		t.Fatalf("write inner POST: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(tlsConn), post)
	if err != nil {
		t.Fatalf("read inner resp: %v", err)
	}
	if resp.StatusCode != 405 {
		t.Errorf("inner status = %d, want 405", resp.StatusCode)
	}
	if got := resp.Header.Get("Allow"); got != "GET, HEAD" {
		t.Errorf("Allow header = %q, want 'GET, HEAD'", got)
	}
	if dispatched {
		t.Error("dispatcher should not have been called for rejected method")
	}
}

// TestServeCONNECT_NonOriginFormInnerRequestRejected verifies that
// ServeCONNECT rejects any inner request-target that is not RFC 9112
// origin-form (such as opaque URIs that graft an attacker-controlled
// host/port onto "https://" + target.LiteralHost, absolute-form URIs,
// asterisk-form, or HTTPS/// magic smuggling on target host "https")
// with 400 Bad Request and a mitm_connect warn log without dispatching.
func TestServeCONNECT_NonOriginFormInnerRequestRejected(t *testing.T) {
	cases := []struct {
		name        string
		connectHost string
		method      string
		requestURI  string
		noLeak      []string
	}{
		{
			name:        "opaque URI host and port smuggling",
			connectHost: "example.test",
			method:      http.MethodGet,
			requestURI:  "x.other.example:8443/dists/noble/InRelease",
		},
		{
			name:        "opaque URI smuggling with HEAD",
			connectHost: "example.test",
			method:      http.MethodHead,
			requestURI:  "x.other.example:8443/dists/noble/InRelease",
		},
		{
			name:        "scheme with root path omits host",
			connectHost: "example.test",
			method:      http.MethodGet,
			requestURI:  "a:/path",
		},
		{
			name:        "absolute-form same host",
			connectHost: "example.test",
			method:      http.MethodGet,
			requestURI:  "https://example.test/dists/noble/InRelease",
		},
		{
			name:        "absolute-form different host and port",
			connectHost: "example.test",
			method:      http.MethodGet,
			requestURI:  "https://evil.example:8443/dists/noble/InRelease",
		},
		{
			name:        "absolute-form with userinfo does not leak credentials",
			connectHost: "example.test",
			method:      http.MethodGet,
			requestURI:  "https://alice:s3cret-token@example.test/dists/noble/InRelease",
			noLeak:      []string{"alice", "s3cret-token"},
		},
		{
			name:        "asterisk-form",
			connectHost: "example.test",
			method:      http.MethodGet,
			requestURI:  "*",
		},
		{
			name:        "https magic prefix on host named https",
			connectHost: "https",
			method:      http.MethodGet,
			requestURI:  "///evil.example:8443/dists/noble/InRelease",
		},
		{
			name:        "percent-encoded https magic prefix on host named https",
			connectHost: "https",
			method:      http.MethodGet,
			requestURI:  "/%2f/evil.example:8443/dists/noble/InRelease",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var dispatched atomic.Bool
			logs := newLogCapture()
			srv, ca, _ := newTestConnectServer(t, testConnectOpts{
				signingGate: func(string) bool { return true },
				fetchGate:   func(string) bool { return true },
				dispatch: func(w http.ResponseWriter, r *http.Request) {
					dispatched.Store(true)
					w.WriteHeader(http.StatusOK)
				},
				logFn: logs.Append,
			})
			defer srv.Close()

			clientCAPool := x509.NewCertPool()
			clientCAPool.AddCert(ca.Cert)

			rawConn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer func() { _ = rawConn.Close() }()

			if _, err := fmt.Fprintf(rawConn, "CONNECT %s:443 HTTP/1.1\r\nHost: %s:443\r\n\r\n", tc.connectHost, tc.connectHost); err != nil {
				t.Fatalf("write CONNECT: %v", err)
			}
			br := bufio.NewReader(rawConn)
			connResp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("read CONNECT resp: %v", err)
			}
			_ = connResp.Body.Close()
			if connResp.StatusCode != http.StatusOK {
				t.Fatalf("CONNECT status = %d, want 200", connResp.StatusCode)
			}

			tlsConn := tls.Client(&prereadConn{Conn: rawConn, br: br}, &tls.Config{
				ServerName: tc.connectHost,
				RootCAs:    clientCAPool,
				MinVersion: tls.VersionTLS12,
			})
			if err := tlsConn.Handshake(); err != nil {
				t.Fatalf("handshake: %v", err)
			}
			defer func() { _ = tlsConn.Close() }()

			if _, err := fmt.Fprintf(tlsConn, "%s %s HTTP/1.1\r\nHost: %s\r\n\r\n", tc.method, tc.requestURI, tc.connectHost); err != nil {
				t.Fatalf("write inner request: %v", err)
			}
			innerResp, err := http.ReadResponse(bufio.NewReader(tlsConn), &http.Request{Method: tc.method})
			if err != nil {
				t.Fatalf("read inner resp: %v", err)
			}
			_ = innerResp.Body.Close()

			if innerResp.StatusCode != http.StatusBadRequest {
				t.Errorf("inner status = %d, want 400", innerResp.StatusCode)
			}
			if dispatched.Load() {
				t.Error("dispatcher was invoked for non-origin-form inner request")
			}

			got := logs.WaitFor(t, "mitm_connect", 2*time.Second)
			if got.level != "warn" {
				t.Errorf("log level = %q, want warn", got.level)
			}
			if outcome, _ := got.fields["outcome"].(string); outcome != string(OutcomeInnerStreamFailed) {
				t.Errorf("outcome = %q, want %q", outcome, OutcomeInnerStreamFailed)
			}
			if host, _ := got.fields["host"].(string); host != tc.connectHost {
				t.Errorf("host = %q, want %q", host, tc.connectHost)
			}
			reason, _ := got.fields["reason"].(string)
			if reason == "" {
				t.Error("mitm_connect warn log missing reason")
			}
			for _, secret := range tc.noLeak {
				if strings.Contains(reason, secret) {
					t.Errorf("mitm_connect reason %q leaked %q", reason, secret)
				}
			}
		})
	}
}

// TestServeCONNECT_ValidOriginFormInnerRequests verifies that valid
// origin-form inner requests (including queries, colons in path segments,
// percent-encoding, HEAD, and leading double-slash paths) are dispatched
// with syntheticURI pinned strictly to the CONNECT target host.
func TestServeCONNECT_ValidOriginFormInnerRequests(t *testing.T) {
	parser := newTestParser(t)
	cases := []struct {
		name         string
		method       string
		requestURI   string
		wantUpstream string
	}{
		{
			name:         "simple GET",
			method:       http.MethodGet,
			requestURI:   "/dists/noble/InRelease",
			wantUpstream: "https://example.test/dists/noble/InRelease",
		},
		{
			name:         "simple HEAD",
			method:       http.MethodHead,
			requestURI:   "/dists/noble/InRelease",
			wantUpstream: "https://example.test/dists/noble/InRelease",
		},
		{
			name:         "root path",
			method:       http.MethodGet,
			requestURI:   "/",
			wantUpstream: "https://example.test/",
		},
		{
			name:         "query string",
			method:       http.MethodGet,
			requestURI:   "/dists/noble/ReleaseAnnouncement?lang=en",
			wantUpstream: "https://example.test/dists/noble/ReleaseAnnouncement",
		},
		{
			name:         "colons in path segments",
			method:       http.MethodGet,
			requestURI:   "/core:/stable:/v1.34/deb/InRelease",
			wantUpstream: "https://example.test/core:/stable:/v1.34/deb/InRelease",
		},
		{
			name:         "percent-encoded path",
			method:       http.MethodGet,
			requestURI:   "/pool/main/g/g%2b%2b/g%2b%2b_1.0.deb",
			wantUpstream: "https://example.test/pool/main/g/g%2b%2b/g%2b%2b_1.0.deb",
		},
		{
			name:         "leading double-slash stays pinned to CONNECT host",
			method:       http.MethodGet,
			requestURI:   "//evil.example:8443/dists/noble/InRelease",
			wantUpstream: "https://example.test//evil.example:8443/dists/noble/InRelease",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var dispatchedReq atomic.Pointer[http.Request]
			srv, ca, _ := newTestConnectServer(t, testConnectOpts{
				signingGate: func(string) bool { return true },
				fetchGate:   func(string) bool { return true },
				dispatch: func(w http.ResponseWriter, r *http.Request) {
					dispatchedReq.Store(r)
					w.WriteHeader(http.StatusOK)
				},
			})
			defer srv.Close()

			clientCAPool := x509.NewCertPool()
			clientCAPool.AddCert(ca.Cert)

			rawConn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer func() { _ = rawConn.Close() }()

			if _, err := rawConn.Write([]byte("CONNECT example.test:443 HTTP/1.1\r\nHost: example.test:443\r\n\r\n")); err != nil {
				t.Fatalf("write CONNECT: %v", err)
			}
			br := bufio.NewReader(rawConn)
			connResp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("read CONNECT resp: %v", err)
			}
			_ = connResp.Body.Close()
			if connResp.StatusCode != http.StatusOK {
				t.Fatalf("CONNECT status = %d, want 200", connResp.StatusCode)
			}

			tlsConn := tls.Client(&prereadConn{Conn: rawConn, br: br}, &tls.Config{
				ServerName: "example.test",
				RootCAs:    clientCAPool,
				MinVersion: tls.VersionTLS12,
			})
			if err := tlsConn.Handshake(); err != nil {
				t.Fatalf("handshake: %v", err)
			}
			defer func() { _ = tlsConn.Close() }()

			if _, err := fmt.Fprintf(tlsConn, "%s %s HTTP/1.1\r\nHost: example.test\r\n\r\n", tc.method, tc.requestURI); err != nil {
				t.Fatalf("write inner request: %v", err)
			}
			innerResp, err := http.ReadResponse(bufio.NewReader(tlsConn), &http.Request{Method: tc.method})
			if err != nil {
				t.Fatalf("read inner resp: %v", err)
			}
			_ = innerResp.Body.Close()

			if innerResp.StatusCode != http.StatusOK {
				t.Fatalf("inner status = %d, want 200", innerResp.StatusCode)
			}
			req := dispatchedReq.Load()
			if req == nil {
				t.Fatal("dispatcher was not called")
			}
			wantURI := "https://example.test" + tc.requestURI
			if req.RequestURI != wantURI {
				t.Errorf("synthetic RequestURI = %q, want %q", req.RequestURI, wantURI)
			}
			if req.Host != "example.test" {
				t.Errorf("synthetic Host = %q, want example.test", req.Host)
			}
			if req.URL == nil || req.URL.Scheme != "" || req.URL.Host != "" || req.URL.Opaque != "" {
				t.Errorf("synthetic URL = %+v, want origin-form URL", req.URL)
			}

			parsed, err := parser.Parse(req.RequestURI, req.Host)
			if err != nil {
				t.Fatalf("Parser.Parse(%q): %v", req.RequestURI, err)
			}
			if parsed.CanonicalScheme != "https" || parsed.CanonicalHost != "example.test" {
				t.Errorf("parsed = (%q, %q), want (https, example.test)", parsed.CanonicalScheme, parsed.CanonicalHost)
			}
			if parsed.UpstreamURL != tc.wantUpstream {
				t.Errorf("UpstreamURL = %q, want %q", parsed.UpstreamURL, tc.wantUpstream)
			}
		})
	}
}

// TestServeCONNECT_OversizedInnerHeaderRejected exercises the
// codex-finding #1 hardening AND SPEC6 §11 F11b: a CONNECT client
// cannot blow up memory by sending an unbounded inner header
// block. The handler caps the byte budget for the request line +
// headers; once the cap is reached, the read returns
// unexpected-EOF and the handler emits the
// inner_header_too_large outcome (NOT the generic
// inner_stream_failed) without invoking the dispatcher.
func TestServeCONNECT_OversizedInnerHeaderRejected(t *testing.T) {
	dispatched := false
	logs := newLogCapture()
	srv, ca, _ := newTestConnectServer(t, testConnectOpts{
		signingGate: func(host string) bool { return true },
		fetchGate:   func(host string) bool { return true },
		dispatch: func(w http.ResponseWriter, r *http.Request) {
			dispatched = true
		},
		maxInnerHeaderBytes: 4 * 1024, // 4 KiB cap; we send much more.
		logFn:               logs.Append,
	})
	defer srv.Close()

	clientCAPool := x509.NewCertPool()
	clientCAPool.AddCert(ca.Cert)

	rawConn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = rawConn.Close() }()
	if _, err := rawConn.Write([]byte("CONNECT example.test:443 HTTP/1.1\r\nHost: example.test:443\r\n\r\n")); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	br := bufio.NewReader(rawConn)
	if _, err := http.ReadResponse(br, nil); err != nil {
		t.Fatalf("read CONNECT resp: %v", err)
	}
	tlsConn := tls.Client(&prereadConn{Conn: rawConn, br: br}, &tls.Config{
		ServerName: "example.test", RootCAs: clientCAPool, MinVersion: tls.VersionTLS12,
	})
	if err := tlsConn.Handshake(); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	// Send a request line + a 1 MiB X-Junk header. The cap is 4 KiB
	// so the server will fail to read the full block.
	junk := strings.Repeat("a", 1<<20)
	req := "GET /x HTTP/1.1\r\nHost: example.test\r\nX-Junk: " + junk + "\r\n\r\n"
	if _, err := tlsConn.Write([]byte(req)); err != nil {
		// EOF on write is acceptable — the server may close on it.
		t.Logf("write inner request returned %v (acceptable)", err)
	}
	// We expect the server to close without sending a response.
	_, _ = io.Copy(io.Discard, tlsConn)
	if dispatched {
		t.Error("dispatcher invoked despite oversized inner header")
	}
	got := logs.WaitFor(t, "mitm_connect", 2*time.Second)
	if outcome, _ := got.fields["outcome"].(string); outcome != string(OutcomeInnerHeaderTooLarge) {
		t.Errorf("outcome = %q, want %q", outcome, OutcomeInnerHeaderTooLarge)
	}
}

// TestServeCONNECT_TLSHandshakeTimeout pins SPEC6 §11 F10: when the
// post-CONNECT TLS handshake exceeds the configured budget, the
// conn closes with outcome=tls_handshake_timeout. The client writes
// the CONNECT request, reads the 200 Connection-Established response,
// then deliberately stalls — never sending a TLS ClientHello. The
// handler's `conn.SetDeadline(handshakeTimeout)` fires and
// `tlsConn.Handshake` surfaces a deadline error which the handler
// classifies as the timeout outcome.
func TestServeCONNECT_TLSHandshakeTimeout(t *testing.T) {
	logs := newLogCapture()
	srv, _, _ := newTestConnectServer(t, testConnectOpts{
		signingGate:      func(host string) bool { return true },
		fetchGate:        func(host string) bool { return true },
		handshakeTimeout: 100 * time.Millisecond,
		logFn:            logs.Append,
	})
	defer srv.Close()

	rawConn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = rawConn.Close() }()
	if _, err := rawConn.Write([]byte("CONNECT example.test:443 HTTP/1.1\r\nHost: example.test:443\r\n\r\n")); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	br := bufio.NewReader(rawConn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read CONNECT resp: %v", err)
	}
	_ = resp.Body.Close()

	// Stall instead of sending ClientHello. The server's handshake
	// deadline must fire and close the conn.
	deadline := time.Now().Add(2 * time.Second)
	_ = rawConn.SetReadDeadline(deadline)
	buf := make([]byte, 1)
	if _, err := rawConn.Read(buf); err == nil {
		t.Errorf("expected EOF / read error after handshake timeout, got nil")
	}

	got := logs.WaitFor(t, "mitm_connect", 2*time.Second)
	if outcome, _ := got.fields["outcome"].(string); outcome != string(OutcomeTLSHandshakeTimeout) {
		t.Errorf("outcome = %q, want %q", outcome, OutcomeTLSHandshakeTimeout)
	}
	if got.level != "warn" {
		t.Errorf("level = %q, want \"warn\"", got.level)
	}
}

// TestServeCONNECT_InnerHeaderSlowloris pins SPEC6 §11 F11a: a client
// completes the TLS handshake then trickles the inner request bytes
// without ever finishing \r\n\r\n. The §9.2.1 inner-read deadline
// fires; the handler closes with outcome=inner_header_timeout (NOT
// the generic inner_stream_failed and NOT inner_header_too_large —
// the byte cap was never reached).
func TestServeCONNECT_InnerHeaderSlowloris(t *testing.T) {
	logs := newLogCapture()
	srv, ca, _ := newTestConnectServer(t, testConnectOpts{
		signingGate:      func(host string) bool { return true },
		fetchGate:        func(host string) bool { return true },
		innerReadTimeout: 200 * time.Millisecond,
		logFn:            logs.Append,
	})
	defer srv.Close()

	clientCAPool := x509.NewCertPool()
	clientCAPool.AddCert(ca.Cert)

	rawConn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = rawConn.Close() }()
	if _, err := rawConn.Write([]byte("CONNECT example.test:443 HTTP/1.1\r\nHost: example.test:443\r\n\r\n")); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	br := bufio.NewReader(rawConn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read CONNECT resp: %v", err)
	}
	_ = resp.Body.Close()
	tlsConn := tls.Client(&prereadConn{Conn: rawConn, br: br}, &tls.Config{
		ServerName: "example.test", RootCAs: clientCAPool, MinVersion: tls.VersionTLS12,
	})
	if err := tlsConn.Handshake(); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	defer func() { _ = tlsConn.Close() }()

	// Trickle: write only the request line and the start of a
	// header, no \r\n\r\n. The cap (1 MiB default) is far away.
	if _, err := tlsConn.Write([]byte("GET /x HTTP/1.1\r\nHost: example.test\r\n")); err != nil {
		t.Logf("partial write returned %v (acceptable)", err)
	}

	got := logs.WaitFor(t, "mitm_connect", 2*time.Second)
	if outcome, _ := got.fields["outcome"].(string); outcome != string(OutcomeInnerHeaderTimeout) {
		t.Errorf("outcome = %q, want %q", outcome, OutcomeInnerHeaderTimeout)
	}
	if got.level != "warn" {
		t.Errorf("level = %q, want \"warn\"", got.level)
	}
}

// TestServeCONNECT_ClockSkewFiresOnCacheServedLeaf pins the
// codex-review §12.1 finding for F17: the clock-skew check must
// fire on every CONNECT, not just at issuance, because a system-
// clock jump backward AFTER a cert is cached leaves the cached
// entry triggering apt's "not yet valid" rejection. We construct
// a cache whose generation callback returns a leaf with
// NotBefore in the future (by passing a future `now` to
// GenerateLeaf), drive a CONNECT, and assert the mitm_clock_skew
// Warn was emitted with the spec's field set.
func TestServeCONNECT_ClockSkewFiresOnCacheServedLeaf(t *testing.T) {
	dir := t.TempDir()
	ca, err := tlsmitm.LoadOrGenerate(tlsmitm.LoadOptions{
		StorageDir:           dir,
		AllowUnconstrainedCA: true,
	})
	if err != nil {
		t.Fatalf("LoadOrGenerate: %v", err)
	}
	// Pass a `now` 10 minutes in the future to GenerateLeaf;
	// because GenerateLeaf backdates NotBefore by 5 minutes,
	// the resulting NotBefore is 5 minutes in the future
	// relative to the real wall clock — the F17 condition.
	cache, err := tlsmitm.NewCache(8, func(host string) (*tls.Certificate, error) {
		return tlsmitm.GenerateLeaf(host, ca.TLSCert, tlsmitm.LeafECDSAP256, time.Hour, time.Now().Add(10*time.Minute))
	})
	if err != nil {
		t.Fatalf("NewCache: %v", err)
	}
	logs := newLogCapture()
	h, err := NewConnectHandler(HandlerDeps{
		CA:        ca,
		LeafCache: cache,
		FetchGate: func(string) bool { return true },
		Dispatch:  func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) },
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}},
		LogFn:     logs.Append,
	})
	if err != nil {
		t.Fatalf("NewConnectHandler: %v", err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			h.ServeCONNECT(w, r)
			return
		}
	}))
	srv.Start()
	defer srv.Close()

	rawConn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = rawConn.Close() }()
	if _, err := rawConn.Write([]byte("CONNECT example.test:443 HTTP/1.1\r\nHost: example.test:443\r\n\r\n")); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	br := bufio.NewReader(rawConn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read CONNECT resp: %v", err)
	}
	_ = resp.Body.Close()

	got := logs.WaitFor(t, "mitm_clock_skew", 2*time.Second)
	if got.level != "warn" {
		t.Errorf("level = %q, want \"warn\"", got.level)
	}
	if got.fields["host"] != "example.test" {
		t.Errorf("fields[host] = %v, want example.test", got.fields["host"])
	}
	for _, k := range []string{"not_before", "now"} {
		if _, ok := got.fields[k]; !ok {
			t.Errorf("fields missing key %q", k)
		}
	}
}

// TestServeCONNECT_TLSConfigCloneDefangs proves codex-finding #3:
// even if the operator's tls.Config template carries a
// GetCertificate / GetConfigForClient callback that would override
// the leaf, the handler clears them post-Clone so the per-CONNECT
// leaf is the cert the client sees. We verify by setting
// GetCertificate on the template to a panic-on-call guard; if the
// handler used it, the test would crash.
func TestServeCONNECT_TLSConfigCloneDefangs(t *testing.T) {
	dir := t.TempDir()
	ca, err := tlsmitm.LoadOrGenerate(tlsmitm.LoadOptions{
		StorageDir:           dir,
		AllowUnconstrainedCA: true,
	})
	if err != nil {
		t.Fatalf("LoadOrGenerate: %v", err)
	}
	cache, _ := tlsmitm.NewCache(8, func(host string) (*tls.Certificate, error) {
		return tlsmitm.GenerateLeaf(host, ca.TLSCert, tlsmitm.LeafECDSAP256, time.Hour, time.Now())
	})

	template := &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"h2", "http/1.1"}, // bogus h2 — should be pinned to http/1.1 only
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			t.Error("GetCertificate was invoked despite defang")
			return nil, errors.New("should not be reached")
		},
	}
	h, err := NewConnectHandler(HandlerDeps{
		CA:        ca,
		LeafCache: cache,
		FetchGate: func(string) bool { return true },
		Dispatch:  func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) },
		TLSConfig: template,
	})
	if err != nil {
		t.Fatalf("NewConnectHandler: %v", err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			h.ServeCONNECT(w, r)
			return
		}
	}))
	srv.Start()
	defer srv.Close()

	clientCAPool := x509.NewCertPool()
	clientCAPool.AddCert(ca.Cert)
	rawConn, _ := net.Dial("tcp", srv.Listener.Addr().String())
	defer func() { _ = rawConn.Close() }()
	_, _ = rawConn.Write([]byte("CONNECT example.test:443 HTTP/1.1\r\nHost: example.test:443\r\n\r\n"))
	br := bufio.NewReader(rawConn)
	if _, err := http.ReadResponse(br, nil); err != nil {
		t.Fatalf("read CONNECT resp: %v", err)
	}
	tlsConn := tls.Client(&prereadConn{Conn: rawConn, br: br}, &tls.Config{
		ServerName: "example.test", RootCAs: clientCAPool, MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
	})
	if err := tlsConn.Handshake(); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if got := tlsConn.ConnectionState().NegotiatedProtocol; got != "" && got != "http/1.1" {
		t.Errorf("ALPN negotiated %q, expected http/1.1 (or empty)", got)
	}
}

// TestTLSResponseWriter_HeaderSanitizationViaHeaderWrite proves
// codex-finding #2 hardening: a header value containing CR/LF is
// neutralized before reaching the wire. `http.Header.Write` does
// not error on such input — it replaces CR and LF with space
// characters in-line — but the critical security property is the
// same: no fresh header-line boundary (`\r\n<header>:`) escapes
// the original value. The test asserts that property directly so
// the contract survives any future change in stdlib behavior
// (replacement vs. rejection).
func TestTLSResponseWriter_HeaderSanitizationViaHeaderWrite(t *testing.T) {
	hdr := http.Header{}
	hdr.Set("X-Bad", "value\r\nInjected: yes")
	var sb strings.Builder
	if err := hdr.Write(&sb); err != nil {
		// Either replacement or rejection is acceptable; only
		// silent CRLF passthrough is broken. If a future stdlib
		// change starts erroring out, the writer's headerErr
		// path captures it and the integration test above proves
		// the surrounding flow handles that.
		return
	}
	out := sb.String()
	// The critical property: no fresh header line. The substring
	// "\r\nInjected:" only ever appears as a fresh header
	// boundary; if it appears here, a malicious value escaped its
	// container.
	if strings.Contains(out, "\r\nInjected:") {
		t.Errorf("CRLF injection: %q", out)
	}
}

// ============================================================================
// Test helpers
// ============================================================================

type testConnectOpts struct {
	signingGate         func(string) bool
	fetchGate           func(string) bool
	dispatch            func(http.ResponseWriter, *http.Request)
	maxInnerHeaderBytes int64
	handshakeTimeout    time.Duration
	innerReadTimeout    time.Duration
	logFn               func(level, event string, fields map[string]any)
}

type testConnectServer struct {
	*httptest.Server
}

func newTestConnectServer(t *testing.T, opts testConnectOpts) (*testConnectServer, *tlsmitm.CA, *tlsmitm.Cache) {
	t.Helper()
	dir := t.TempDir()
	ca, err := tlsmitm.LoadOrGenerate(tlsmitm.LoadOptions{
		StorageDir:           dir,
		AllowUnconstrainedCA: true,
	})
	if err != nil {
		t.Fatalf("LoadOrGenerate: %v", err)
	}
	cache, err := tlsmitm.NewCache(8, func(host string) (*tls.Certificate, error) {
		return tlsmitm.GenerateLeaf(host, ca.TLSCert, tlsmitm.LeafECDSAP256, time.Hour, time.Now())
	})
	if err != nil {
		t.Fatalf("NewCache: %v", err)
	}
	if opts.dispatch == nil {
		opts.dispatch = func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(200)
		}
	}
	handshake := opts.handshakeTimeout
	if handshake == 0 {
		handshake = 5 * time.Second
	}
	innerRead := opts.innerReadTimeout
	if innerRead == 0 {
		innerRead = 5 * time.Second
	}
	h, err := NewConnectHandler(HandlerDeps{
		CA:                  ca,
		LeafCache:           cache,
		SigningGate:         opts.signingGate,
		FetchGate:           opts.fetchGate,
		Dispatch:            opts.dispatch,
		TLSConfig:           &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}},
		HandshakeTimeout:    handshake,
		InnerReadTimeout:    innerRead,
		MaxInnerHeaderBytes: opts.maxInnerHeaderBytes,
		LogFn:               opts.logFn,
	})
	if err != nil {
		t.Fatalf("NewConnectHandler: %v", err)
	}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			h.ServeCONNECT(w, r)
			return
		}
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}))
	srv.Start()
	return &testConnectServer{Server: srv}, ca, cache
}

func connectExpectStatus(t *testing.T, addr, target string, _ int) (*http.Response, []byte) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	if _, err := fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read CONNECT response: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp, body
}

// prereadConn presents a (conn, bufio.Reader) pair as a single
// net.Conn. Used by the test client to feed any bytes it already
// pulled past the CONNECT response (typical for HTTP/1.1 keepalive
// chains) back into the TLS handshake.
type prereadConn struct {
	net.Conn
	br *bufio.Reader
}

func (c *prereadConn) Read(p []byte) (int, error) {
	if c.br != nil && c.br.Buffered() > 0 {
		return c.br.Read(p)
	}
	return c.Conn.Read(p)
}

// capturedLog is one entry recorded by logCapture. Mirrors the
// HandlerDeps.LogFn signature.
type capturedLog struct {
	level  string
	event  string
	fields map[string]any
}

// logCapture is a thread-safe sink for HandlerDeps.LogFn. Tests use
// it to assert the outcome enum on emitted mitm_connect log lines
// without depending on stderr scraping.
type logCapture struct {
	mu     sync.Mutex
	events []capturedLog
	cond   *sync.Cond
}

func newLogCapture() *logCapture {
	c := &logCapture{}
	c.cond = sync.NewCond(&c.mu)
	return c
}

// Append is wired as HandlerDeps.LogFn.
func (c *logCapture) Append(level, event string, fields map[string]any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	clone := make(map[string]any, len(fields))
	for k, v := range fields {
		clone[k] = v
	}
	c.events = append(c.events, capturedLog{level: level, event: event, fields: clone})
	c.cond.Broadcast()
}

// WaitFor blocks until at least one event named `event` has been
// captured, or the deadline elapses. Returns the first matching
// event. Failing the test on timeout keeps the slowloris/handshake
// tests from hanging on a code regression that swallowed the log.
func (c *logCapture) WaitFor(t *testing.T, event string, timeout time.Duration) capturedLog {
	t.Helper()
	deadline := time.Now().Add(timeout)
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		for _, e := range c.events {
			if e.event == event {
				return e
			}
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("WaitFor(%q): timeout after %v; captured events = %+v", event, timeout, c.events)
		}
		// sync.Cond has no timed wait; poll on a short timer instead.
		c.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		c.mu.Lock()
	}
}
