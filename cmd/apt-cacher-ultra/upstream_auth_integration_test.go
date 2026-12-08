package main

// The whole daemon with an [[upstream_auth]] client_auth scope, through the
// TLS MITM proxy (spec 2026-12-07 upstream-auth, phase 1). The upstream is an
// https server that serves dists/ to anyone and wants Basic credentials for
// pool/, as esm.ubuntu.com does. The scope and the sending rule are
// https-only, so only a CONNECT tunnel reaches them.
//
// The test also proves two wiring lines of serveListeners that no unit test
// reaches: the rule set handed to the freshness Checker (ccfg.UpstreamAuth)
// and to the Adopter (buildAdopter's argument). Without the first, the
// daemon's own 401 on a suite file inside the scope never marks the rule
// (status last_rejected_at stays unset); without the second, the adoption's
// fetch of an index inside the scope treats a 401 as "absent".
//
// Mutates package-level shutdownTimeout and the fetch root CAs, so NOT
// t.Parallel.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/config"
	"github.com/linsomniac/apt-cacher-ultra/internal/fetch"
	"github.com/linsomniac/apt-cacher-ultra/internal/metrics"
)

const (
	authTestUser = "esmuser"
	authTestPass = "esmpass"
)

// authUpstream is the https test upstream: dists/ for anyone (unless
// lockDists is set, then for a request that carries an Authorization header),
// pool/ for good Basic credentials only. It publishes generations of one
// suite; generation n declares hello_n.0_amd64.deb, so a new generation has a
// changed package, which is what a hot prefetch warms.
type authUpstream struct {
	srv       *httptest.Server
	lockDists atomic.Bool
	debGets   atomic.Int32 // GETs of a .deb that were answered 200
	gen       atomic.Pointer[authGeneration]
	// anonPoolGets counts GETs of pool/ that carried no Authorization
	// header: only the daemon's own fetches (a hot prefetch) make them, a
	// client's check is a HEAD.
	anonPoolGets atomic.Int32
	// protectAll makes dists/ want the good Basic credentials too, as
	// pool/ does (a repository that protects everything).
	protectAll atomic.Bool
	// refused counts the requests answered 401.
	refused atomic.Int32
}

type authGeneration struct {
	release  []byte // the clearsigned InRelease
	packages []byte
}

func authDebPath(n int) string { return fmt.Sprintf("/pool/main/h/hello/hello_%d.0_amd64.deb", n) }

func authDebBody(n int) []byte { return bytes.Repeat([]byte(fmt.Sprintf("deb v%d ", n)), 100) }

// publish makes generation n of the suite current.
func (u *authUpstream) publish(t *testing.T, n int) {
	t.Helper()
	body := authDebBody(n)
	packages := []byte(fmt.Sprintf("Package: hello\nVersion: %d.0\nArchitecture: amd64\nFilename: %s\nSize: %d\nSHA256: %s\n\n",
		n, strings.TrimPrefix(authDebPath(n), "/"), len(body), hexSHA256(body)))
	release := clearsignRelease(t, fmt.Sprintf("Origin: Test\nSuite: noble\nCodename: noble\nDate: generation %d\nArchitectures: amd64\nComponents: main\n", n)+
		"SHA256:\n "+hexSHA256(packages)+fmt.Sprintf(" %d main/binary-amd64/Packages\n", len(packages)))
	u.gen.Store(&authGeneration{release: release, packages: packages})
}

func newAuthUpstream(t *testing.T) *authUpstream {
	t.Helper()
	u := &authUpstream{}
	u.publish(t, 1)
	u.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		goodCreds := ok && user == authTestUser && pass == authTestPass
		switch {
		case strings.HasPrefix(r.URL.Path, "/dists/"):
			if (u.lockDists.Load() && r.Header.Get("Authorization") == "") || (u.protectAll.Load() && !goodCreds) {
				u.refused.Add(1)
				w.Header().Set("WWW-Authenticate", `Basic realm="APT mirror"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			switch {
			case strings.HasSuffix(r.URL.Path, "/InRelease"):
				http.ServeContent(w, r, "InRelease", time.Time{}, bytes.NewReader(u.gen.Load().release))
			case strings.HasSuffix(r.URL.Path, "/main/binary-amd64/Packages"):
				http.ServeContent(w, r, "Packages", time.Time{}, bytes.NewReader(u.gen.Load().packages))
			default:
				http.NotFound(w, r)
			}
		case strings.HasPrefix(r.URL.Path, "/pool/"):
			if r.Method == http.MethodGet && r.Header.Get("Authorization") == "" {
				u.anonPoolGets.Add(1)
			}
			if !goodCreds {
				u.refused.Add(1)
				w.Header().Set("WWW-Authenticate", `Basic realm="APT mirror"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			for n := 1; n <= 2; n++ {
				if r.URL.Path == authDebPath(n) {
					if r.Method == http.MethodGet {
						u.debGets.Add(1)
					}
					http.ServeContent(w, r, "hello.deb", time.Time{}, bytes.NewReader(authDebBody(n)))
					return
				}
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(u.srv.Close)
	return u
}

// newTunnelProxy starts an HTTP CONNECT proxy that connects every tunnel to
// dest, whatever the CONNECT names, and returns its host:port.
func newTunnelProxy(t *testing.T, dest string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
			return
		}
		out, err := net.Dial("tcp", dest)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		in, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			_ = out.Close()
			return
		}
		_, _ = io.WriteString(in, "HTTP/1.1 200 Connection established\r\n\r\n")
		go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
		_, _ = io.Copy(in, out)
		_ = in.Close()
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

// clearsignRelease signs text as an InRelease with a throw-away key. The
// daemon runs with accept_any_signer, so the key is never looked up; the
// envelope must still be a well-formed clearsigned message.
func clearsignRelease(t *testing.T, text string) []byte {
	t.Helper()
	ent, err := openpgp.NewEntity("acu-test", "", "acu-test@example.invalid", &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	w, err := clearsign.Encode(&buf, ent.PrivateKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(text)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func hexSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// tunnelGet makes one GET through a CONNECT tunnel to target (host:port),
// the way apt does for an https source behind the MITM proxy, and returns
// the inner response and its body. authz, when set, is the Authorization
// header value.
func tunnelGet(t *testing.T, cacheAddr, target, path, authz string, tlsCfg *tls.Config) (*http.Response, []byte) {
	t.Helper()
	raw := openCONNECT(t, cacheAddr, target)
	defer func() { _ = raw.Close() }()
	_ = raw.SetDeadline(time.Now().Add(30 * time.Second))
	tc := tls.Client(raw, tlsCfg)
	if err := tc.Handshake(); err != nil {
		t.Fatalf("inner TLS handshake: %v", err)
	}
	req := "GET " + path + " HTTP/1.1\r\nHost: " + target + "\r\nConnection: close\r\n"
	if authz != "" {
		req += "Authorization: " + authz + "\r\n"
	}
	if _, err := tc.Write([]byte(req + "\r\n")); err != nil {
		t.Fatalf("write inner GET: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(tc), nil)
	if err != nil {
		t.Fatalf("read inner response for %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read inner body for %s: %v", path, err)
	}
	return resp, body
}

// sumSeries totals the series of family whose line contains every want.
func sumSeries(out, family string, wants ...string) float64 {
	var total float64
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, family+"{") {
			continue
		}
		ok := true
		for _, w := range wants {
			ok = ok && strings.Contains(line, w)
		}
		if !ok {
			continue
		}
		var v float64
		if i := strings.LastIndex(line, "} "); i >= 0 {
			if _, err := fmt.Sscanf(line[i+2:], "%f", &v); err == nil {
				total += v
			}
		}
	}
	return total
}

type authStatus struct {
	UpstreamAuth []struct {
		Host                string  `json:"host"`
		PathPrefix          string  `json:"path_prefix"`
		ClientAuth          bool    `json:"client_auth"`
		Credentials         bool    `json:"credentials"`
		CredentialsLoadedAt *string `json:"credentials_loaded_at"`
		LastRejectedAt      *string `json:"last_rejected_at"`
	} `json:"upstream_auth"`
	Suites []struct {
		Host              string `json:"host"`
		SuitePath         string `json:"suite_path"`
		CurrentSnapshotID *int64 `json:"current_snapshot_id"`
	} `json:"suites"`
}

func getAuthStatus(t *testing.T, adminAddr string) authStatus {
	t.Helper()
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get("http://" + adminAddr + "/?format=json")
	if err != nil {
		t.Fatalf("GET admin status: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read admin status: %v", err)
	}
	var st authStatus
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatalf("decode status: %v\n%s", err, body)
	}
	return st
}

func TestServe_MITM_ClientAuthCheck(t *testing.T) {
	up := newAuthUpstream(t)
	const host = "example.com"
	const hostPort = host + ":443"
	d := startAuthDaemon(t, up, []config.UpstreamAuthRule{{Host: host, PathPrefix: "/", ClientAuth: "upstream"}},
		slog.New(slog.NewJSONHandler(io.Discard, nil)))
	cacheAddr, adminAddr, tlsCfg := d.cacheAddr, d.adminAddr, d.tlsCfg
	basic := func(user, pass string) string {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	}
	good := basic(authTestUser, authTestPass)
	before := scrapeMetrics(t)

	const (
		inrelease = "/dists/noble/InRelease"
		deb       = "/pool/main/h/hello/hello_1.0_amd64.deb" // authDebPath(1)
	)
	get := func(path, authz string) (*http.Response, []byte) {
		return tunnelGet(t, cacheAddr, hostPort, path, authz, tlsCfg)
	}

	// (a) dists/ is open: InRelease without credentials is 200 (the check
	// asks upstream, which allows it).
	if resp, body := get(inrelease, ""); resp.StatusCode != http.StatusOK || !bytes.Equal(body, up.gen.Load().release) {
		t.Fatalf("InRelease without credentials: status %d, %d bytes; want 200 and the release", resp.StatusCode, len(body))
	}

	// The daemon adopts the suite now (its own requests carry no
	// credentials: dists/ is open). The .deb below is requested after the
	// adoption so a later one counts it among the hot packages.
	suiteSnapshot := func() int64 {
		for _, s := range getAuthStatus(t, adminAddr).Suites {
			if s.SuitePath == "/dists/noble" && s.CurrentSnapshotID != nil {
				return *s.CurrentSnapshotID
			}
		}
		return 0
	}
	waitFor(t, 30*time.Second, "the suite to be adopted", func() bool { return suiteSnapshot() != 0 })

	// (b) a .deb with good credentials: 200, then again as a cache HIT with
	// no second upstream GET.
	resp, body := get(deb, good)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, authDebBody(1)) {
		t.Fatalf(".deb with credentials: status %d, %d bytes; want 200 and the body", resp.StatusCode, len(body))
	}
	if n := up.debGets.Load(); n != 1 {
		t.Fatalf("upstream .deb GETs after first fetch = %d, want 1", n)
	}
	resp, body = get(deb, good)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, authDebBody(1)) {
		t.Fatalf("second .deb with credentials: status %d, %d bytes; want 200 and the body", resp.StatusCode, len(body))
	}
	if got := resp.Header.Get("X-Cache"); got != "HIT" {
		t.Errorf("second .deb X-Cache = %q, want HIT", got)
	}
	if n := up.debGets.Load(); n != 1 {
		t.Errorf("upstream .deb GETs after the hit = %d, want still 1", n)
	}

	// (c) the cached .deb without credentials: 401 with upstream's challenge.
	resp, _ = get(deb, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf(".deb without credentials: status %d, want 401 (a cached copy must not be served unvouched)", resp.StatusCode)
	}
	if got := resp.Header.Get("WWW-Authenticate"); got != `Basic realm="APT mirror"` {
		t.Errorf("WWW-Authenticate = %q, want upstream's challenge", got)
	}

	// (d) wrong credentials: 401.
	if resp, _ = get(deb, basic(authTestUser, "wrong")); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf(".deb with wrong credentials: status %d, want 401", resp.StatusCode)
	}
	if n := up.debGets.Load(); n != 1 {
		t.Errorf("upstream .deb GETs after the denied requests = %d, want still 1", n)
	}

	// (e) the check metrics.
	after := scrapeMetrics(t)
	for _, result := range []string{"allowed", "denied"} {
		d := sumSeries(after, "acu_upstream_auth_check_total", `result="`+result+`"`, `host="`+host+`"`) -
			sumSeries(before, "acu_upstream_auth_check_total", `result="`+result+`"`, `host="`+host+`"`)
		if d < 1 {
			t.Errorf("acu_upstream_auth_check_total{result=%q,host=%q} delta = %v, want >= 1", result, host, d)
		}
	}

	// Wiring proof. The daemon adopts the suite (its own requests carry no
	// credentials: dists/ is open). Then upstream starts answering 401 to
	// requests without an Authorization header. The daemon's background
	// check of the suite inside the scope then means "needs credentials":
	// the status shows the rule's last_rejected_at, and the suite is still
	// served from its snapshot (nothing was deleted or marked absent).
	// Wiring proof for the adopter: the .deb a client fetched is hot, so a
	// second adoption would warm it, but it lies in a client-only scope: the
	// daemon has no credential of its own for it and must not ask. Without
	// the rule set in the adopter it asks anonymously (a 401 at upstream).
	first := suiteSnapshot()
	up.publish(t, 2)
	waitFor(t, 30*time.Second, "the second release to be adopted", func() bool {
		n := suiteSnapshot()
		return n != 0 && n != first
	})
	if n := up.anonPoolGets.Load(); n != 0 {
		t.Errorf("the daemon made %d anonymous GETs of pool/ during the second adoption; a client-only scope is not warmed", n)
	}
	if st := getAuthStatus(t, adminAddr); len(st.UpstreamAuth) != 1 || st.UpstreamAuth[0].LastRejectedAt != nil {
		t.Fatalf("before the lock-down upstream_auth = %+v, want one rule never rejected", st.UpstreamAuth)
	}
	up.lockDists.Store(true)
	waitFor(t, 30*time.Second, "upstream_auth[0].last_rejected_at", func() bool {
		st := getAuthStatus(t, adminAddr)
		return len(st.UpstreamAuth) == 1 && st.UpstreamAuth[0].LastRejectedAt != nil
	})
	st := getAuthStatus(t, adminAddr)
	if r := st.UpstreamAuth[0]; r.Host != host || r.PathPrefix != "/" || !r.ClientAuth || r.Credentials {
		t.Errorf("upstream_auth[0] = %+v, want host %s path_prefix / client_auth true credentials false", r, host)
	}
	for _, s := range st.Suites {
		if s.SuitePath == "/dists/noble" && s.CurrentSnapshotID == nil {
			t.Errorf("suite lost its snapshot after upstream answered 401: %+v", s)
		}
	}
	resp, body = get(inrelease, good)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, up.gen.Load().release) {
		t.Errorf("InRelease after the lock-down: status %d, %d bytes; want 200 and the release from the snapshot", resp.StatusCode, len(body))
	}
}

// TestServe_MITM_CredentialsOnly: a rule with credentials_file and no
// client check, against a repository that protects everything. A client
// without credentials installs through MITM (InRelease, Packages, the .deb,
// then the .deb again as a hit); upstream never refused a request, so every
// request the daemon made — its checks and adoption included — carried the
// configured credentials. The status shows the rule with credentials: true
// and credentials_loaded_at, and neither the status, the responses nor the
// daemon's log carry the credential or the file's path; the start line
// lists the rule.
func TestServe_MITM_CredentialsOnly(t *testing.T) {
	up := newAuthUpstream(t)
	up.protectAll.Store(true)
	const host = "example.com"
	const hostPort = host + ":443"
	credsFile := filepath.Join(t.TempDir(), "esm-auth.conf")
	if err := os.WriteFile(credsFile, []byte("machine "+host+" login "+authTestUser+" password "+authTestPass+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := &syncLogBuffer{}
	d := startAuthDaemon(t, up, []config.UpstreamAuthRule{{Host: host, PathPrefix: "/", ClientAuth: "none", CredentialsFile: credsFile}},
		slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	token := base64.StdEncoding.EncodeToString([]byte(authTestUser + ":" + authTestPass))
	secrets := []string{token, authTestPass, credsFile}

	var responses bytes.Buffer
	get := func(path string) (*http.Response, []byte) {
		resp, body := tunnelGet(t, d.cacheAddr, hostPort, path, "", d.tlsCfg)
		_ = resp.Header.Write(&responses)
		responses.Write(body)
		return resp, body
	}
	const (
		inrelease = "/dists/noble/InRelease"
		packages  = "/dists/noble/main/binary-amd64/Packages"
		deb       = "/pool/main/h/hello/hello_1.0_amd64.deb" // authDebPath(1)
	)
	if resp, body := get(inrelease); resp.StatusCode != http.StatusOK || !bytes.Equal(body, up.gen.Load().release) {
		t.Fatalf("InRelease without credentials: status %d, %d bytes; want 200 and the release", resp.StatusCode, len(body))
	}
	waitFor(t, 30*time.Second, "the suite to be adopted", func() bool {
		for _, s := range getAuthStatus(t, d.adminAddr).Suites {
			if s.SuitePath == "/dists/noble" && s.CurrentSnapshotID != nil {
				return true
			}
		}
		return false
	})
	if resp, body := get(packages); resp.StatusCode != http.StatusOK || !bytes.Equal(body, up.gen.Load().packages) {
		t.Fatalf("Packages without credentials: status %d, %d bytes; want 200 and the index", resp.StatusCode, len(body))
	}
	if resp, body := get(deb); resp.StatusCode != http.StatusOK || !bytes.Equal(body, authDebBody(1)) {
		t.Fatalf(".deb without credentials: status %d, %d bytes; want 200 and the package", resp.StatusCode, len(body))
	}
	resp, body := get(deb)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, authDebBody(1)) || resp.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("second .deb: status %d X-Cache %q, want a 200 HIT", resp.StatusCode, resp.Header.Get("X-Cache"))
	}
	if n := up.debGets.Load(); n != 1 {
		t.Errorf("upstream .deb GETs = %d, want 1", n)
	}
	if n := up.refused.Load(); n != 0 {
		t.Errorf("upstream refused %d requests; every request of the daemon must carry the credentials", n)
	}

	// The status: the rule, with credentials and when they were loaded, and
	// nothing of them.
	st := getAuthStatus(t, d.adminAddr)
	if len(st.UpstreamAuth) != 1 {
		t.Fatalf("upstream_auth = %+v, want one rule", st.UpstreamAuth)
	}
	if r := st.UpstreamAuth[0]; r.Host != host || r.ClientAuth || !r.Credentials || r.CredentialsLoadedAt == nil || r.LastRejectedAt != nil {
		t.Errorf("upstream_auth[0] = %+v, want credentials true with credentials_loaded_at, client_auth false, never rejected", r)
	}
	statusResp, err := (&http.Client{Timeout: 10 * time.Second}).Get("http://" + d.adminAddr + "/?format=json")
	if err != nil {
		t.Fatal(err)
	}
	statusBody, _ := io.ReadAll(statusResp.Body)
	_ = statusResp.Body.Close()
	for _, s := range secrets {
		if strings.Contains(string(statusBody), s) {
			t.Errorf("the status carries %q", s)
		}
		if strings.Contains(responses.String(), s) {
			t.Errorf("a response to the client carries %q", s)
		}
		if strings.Contains(logs.String(), s) {
			t.Errorf("the daemon's log carries %q", s)
		}
	}

	// The start line lists the rule: host, prefix, client_auth and whether
	// it has a credentials file.
	var found bool
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var rec struct {
			Msg          string           `json:"msg"`
			UpstreamAuth []map[string]any `json:"upstream_auth"`
		}
		if json.Unmarshal([]byte(line), &rec) != nil || rec.Msg != "apt-cacher-ultra starting" {
			continue
		}
		found = true
		want := []map[string]any{{"host": host, "path_prefix": "/", "client_auth": "none", "credentials": true}}
		if g, w := fmt.Sprint(rec.UpstreamAuth), fmt.Sprint(want); g != w {
			t.Errorf("start line upstream_auth = %s, want %s", g, w)
		}
	}
	if !found {
		t.Error("no start line logged")
	}
}

// authDaemon is a daemon serveListeners runs for these tests: the cache's
// and the admin's address, and the TLS config a client uses inside a
// CONNECT tunnel to example.com:443 (the daemon's MITM CA).
type authDaemon struct {
	cacheAddr, adminAddr string
	tlsCfg               *tls.Config
}

// startAuthDaemon starts the whole daemon with TLS MITM, adoption
// (accept_any_signer), the admin status and the [[upstream_auth]] rules,
// against up as example.com, and stops it when the test ends.
func startAuthDaemon(t *testing.T, up *authUpstream, rules []config.UpstreamAuthRule, logger *slog.Logger) authDaemon {
	t.Helper()
	oldTimeout := shutdownTimeout
	shutdownTimeout = 500 * time.Millisecond
	t.Cleanup(func() { shutdownTimeout = oldTimeout })
	preMetrics := metrics.Default.SnapshotNamesForTest()

	// A CONNECT target is a DNS name on port 443, and the test upstream is
	// an IP on a random port with a certificate for example.com: the daemon
	// reaches it through an upstream proxy that tunnels everything there.
	const host = "example.com"
	proxy := newTunnelProxy(t, strings.TrimPrefix(up.srv.URL, "https://"))
	pool := x509.NewCertPool()
	pool.AddCert(up.srv.Certificate())
	t.Cleanup(fetch.SetRootCAsForTest(pool))

	// An adoption that needs no key: accept_any_signer hands trust to the
	// clients; the fixture's InRelease is structurally a clearsigned
	// message only.
	withKeyringDirs(t, []string{t.TempDir()})
	withoutEmbeddedKeys(t)

	cacheDir := t.TempDir()
	cfg := minimalCfg(cacheDir, nil)
	cfg.TlsMitm.Enabled = true
	cfg.TlsMitm.AllowUnconstrainedCA = true
	cfg.TlsMitm.CertCacheSize = 16
	cfg.TlsMitm.LeafCertLifetime.Duration = time.Hour
	cfg.TlsMitm.CACertLifetime.Duration = 30 * 24 * time.Hour
	cfg.TlsMitm.LeafAlgorithm = "ecdsa-p256"
	cfg.Upstream.AllowedHostRegex = append(cfg.Upstream.AllowedHostRegex, `^example\.com$`)
	cfg.Upstream.Proxy = "http://" + proxy
	cfg.UpstreamAuth = rules
	cfg.Upstream.ConnectTimeout.Duration = 5 * time.Second
	cfg.Upstream.TotalTimeout.Duration = 10 * time.Second
	cfg.Adoption.Enabled = true
	cfg.Adoption.RequireSignature = false
	cfg.Adoption.AcceptAnySigner = true
	cfg.HotPackages.Window.Duration = 24 * time.Hour // Load sets it; minimalCfg does not
	cfg.Freshness.Cooldown.Duration = 100 * time.Millisecond
	cfg.Freshness.PeriodicRefresh.Duration = 500 * time.Millisecond
	cfg.Admin = config.AdminConfig{
		Enabled:         true,
		GaugeRefresh:    config.Duration{Duration: 50 * time.Millisecond},
		ReadTimeout:     config.Duration{Duration: 5 * time.Second},
		IdleTimeout:     config.Duration{Duration: 30 * time.Second},
		MetricSeriesCap: 1024,
	}

	cacheLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cacheAddr := cacheLn.Addr().String()
	adminLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	adminAddr := adminLn.Addr().String()
	cfg.Admin.Listen = adminAddr

	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- serveListeners(ctx, cfg, logger, cacheLn, nil, adminLn, nil)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-serveDone:
		case <-time.After(15 * time.Second):
			t.Errorf("serveListeners did not return on cleanup")
		}
		metrics.Default.UnregisterAddedSinceForTest(preMetrics)
	})
	if err := waitForDaemonReady(t, cacheAddr, 10*time.Second); err != nil {
		t.Fatalf("daemon never became ready: %v", err)
	}

	return authDaemon{
		cacheAddr: cacheAddr,
		adminAddr: adminAddr,
		tlsCfg:    &tls.Config{ServerName: host, RootCAs: loadAutoCAPool(t, cacheDir), MinVersion: tls.VersionTLS12},
	}
}

func waitFor(t *testing.T, limit time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", limit, what)
}
