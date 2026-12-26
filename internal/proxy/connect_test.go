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

// TestServeCONNECT_NoBodyResponses verifies RFC 9110 §9.3.2 / RFC 9112 §6.3
// body suppression on the MITM tlsResponseWriter: HEAD responses (including
// http.Error 403/404/502, explicit 200, and implicit 200 without WriteHeader)
// as well as 1xx, 204, and 304 responses MUST emit zero body bytes on the
// encrypted TLS stream, and direct Write calls MUST return (0, http.ErrBodyNotAllowed).
func TestServeCONNECT_NoBodyResponses(t *testing.T) {
	type writeResult struct {
		checked bool
		n       int
		err     error
	}
	cases := []struct {
		name              string
		method            string
		wantStatus        int
		wantContentLength string
		dispatch          func(w http.ResponseWriter, r *http.Request) writeResult
	}{
		{
			name:       "HEAD http.Error 403",
			method:     http.MethodHead,
			wantStatus: http.StatusForbidden,
			dispatch: func(w http.ResponseWriter, r *http.Request) writeResult {
				http.Error(w, "forbidden", http.StatusForbidden)
				return writeResult{}
			},
		},
		{
			name:       "HEAD http.Error 404",
			method:     http.MethodHead,
			wantStatus: http.StatusNotFound,
			dispatch: func(w http.ResponseWriter, r *http.Request) writeResult {
				http.Error(w, "not found", http.StatusNotFound)
				return writeResult{}
			},
		},
		{
			name:       "HEAD http.Error 502",
			method:     http.MethodHead,
			wantStatus: http.StatusBadGateway,
			dispatch: func(w http.ResponseWriter, r *http.Request) writeResult {
				http.Error(w, "bad gateway", http.StatusBadGateway)
				return writeResult{}
			},
		},
		{
			name:              "HEAD 200 explicit WriteHeader",
			method:            http.MethodHead,
			wantStatus:        http.StatusOK,
			wantContentLength: "5",
			dispatch: func(w http.ResponseWriter, r *http.Request) writeResult {
				w.Header().Set("Content-Length", "5")
				w.WriteHeader(http.StatusOK)
				n, err := w.Write([]byte("hello"))
				return writeResult{checked: true, n: n, err: err}
			},
		},
		{
			name:       "HEAD 200 implicit WriteHeader on Write",
			method:     http.MethodHead,
			wantStatus: http.StatusOK,
			dispatch: func(w http.ResponseWriter, r *http.Request) writeResult {
				n, err := w.Write([]byte("hello"))
				return writeResult{checked: true, n: n, err: err}
			},
		},
		{
			name:       "GET 100 Continue",
			method:     http.MethodGet,
			wantStatus: http.StatusContinue,
			dispatch: func(w http.ResponseWriter, r *http.Request) writeResult {
				w.WriteHeader(http.StatusContinue)
				n, err := w.Write([]byte("1xx body"))
				return writeResult{checked: true, n: n, err: err}
			},
		},
		{
			name:       "GET 204 No Content",
			method:     http.MethodGet,
			wantStatus: http.StatusNoContent,
			dispatch: func(w http.ResponseWriter, r *http.Request) writeResult {
				w.WriteHeader(http.StatusNoContent)
				n, err := w.Write([]byte("204 body"))
				return writeResult{checked: true, n: n, err: err}
			},
		},
		{
			name:       "GET 304 Not Modified",
			method:     http.MethodGet,
			wantStatus: http.StatusNotModified,
			dispatch: func(w http.ResponseWriter, r *http.Request) writeResult {
				w.WriteHeader(http.StatusNotModified)
				n, err := w.Write([]byte("304 body"))
				return writeResult{checked: true, n: n, err: err}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resCh := make(chan writeResult, 1)
			srv, ca, _ := newTestConnectServer(t, testConnectOpts{
				signingGate: func(string) bool { return true },
				fetchGate:   func(string) bool { return true },
				dispatch: func(w http.ResponseWriter, r *http.Request) {
					resCh <- tc.dispatch(w, r)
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
			connectResp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("read CONNECT response: %v", err)
			}
			if connectResp.StatusCode != http.StatusOK {
				t.Fatalf("CONNECT status = %d, want 200", connectResp.StatusCode)
			}

			tlsConn := tls.Client(&prereadConn{Conn: rawConn, br: br}, &tls.Config{
				ServerName: "example.test",
				RootCAs:    clientCAPool,
				MinVersion: tls.VersionTLS12,
			})
			if err := tlsConn.Handshake(); err != nil {
				t.Fatalf("client handshake: %v", err)
			}
			defer func() { _ = tlsConn.Close() }()
			_ = tlsConn.SetDeadline(time.Now().Add(5 * time.Second))

			req, err := http.NewRequest(tc.method, "/some/path", nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			req.Host = "example.test"
			if err := req.Write(tlsConn); err != nil {
				t.Fatalf("write inner request: %v", err)
			}

			innerBR := bufio.NewReader(tlsConn)
			innerResp, err := http.ReadResponse(innerBR, req)
			if err != nil {
				t.Fatalf("read inner response: %v", err)
			}
			defer func() { _ = innerResp.Body.Close() }()

			if innerResp.StatusCode != tc.wantStatus {
				t.Errorf("status = %d, want %d", innerResp.StatusCode, tc.wantStatus)
			}
			if got := innerResp.Header.Get("X-Acu-Mitm"); got != "1" {
				t.Errorf("X-Acu-Mitm = %q, want %q", got, "1")
			}
			if !innerResp.Close {
				t.Errorf("inner response Close = false; expected Connection: close")
			}
			if tc.wantContentLength != "" {
				if got := innerResp.Header.Get("Content-Length"); got != tc.wantContentLength {
					t.Errorf("Content-Length = %q, want %q", got, tc.wantContentLength)
				}
			}

			// Verify both resp.Body and any raw trailing bytes remaining on
			// the TLS stream after the header block are completely empty.
			// http.ReadResponse sets resp.Body=http.NoBody for HEAD/1xx/204/304,
			// so draining innerBR directly is what catches illegal wire bodies.
			parsedBody, err := io.ReadAll(innerResp.Body)
			if err != nil {
				t.Fatalf("read parsed body: %v", err)
			}
			if len(parsedBody) != 0 {
				t.Errorf("parsed body = %q, want empty", parsedBody)
			}
			trailing, err := io.ReadAll(innerBR)
			if err != nil {
				t.Fatalf("read trailing TLS stream: %v", err)
			}
			if len(trailing) != 0 {
				t.Errorf("trailing bytes on TLS stream after headers = %q, want 0 bytes", trailing)
			}

			wr := <-resCh
			if wr.checked {
				if wr.n != 0 {
					t.Errorf("Write returned n=%d, want 0", wr.n)
				}
				if !errors.Is(wr.err, http.ErrBodyNotAllowed) {
					t.Errorf("Write returned err=%v, want %v", wr.err, http.ErrBodyNotAllowed)
				}
			}
		})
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
